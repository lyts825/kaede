// sparse.go 实现稀疏仓库（sparse registry）的配置与单包索引加载、签名委派验签、锁文件证明重放、条件刷新与不可变版本历史校验。
// sparse.go implements sparse registry config and per-package index loading, delegated signature verification, locked proof replay, conditional refresh, and immutable version history checks.

package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	"kaede/internal/platform"
)

// 分开限制仓库配置、单包索引和历史记录的字节数，避免一个大型索引耗尽全部元数据预算。
// Separately bound config, per-package index, and history record sizes so one large index cannot exhaust the entire metadata budget.
const (
	SparseKind              = "sparse" // 稀疏仓库在锁文件与快照中的类型标识 / Kind identifier for sparse registries in lockfiles and snapshots.
	maxSparseConfig         = 2 << 20  // 稀疏根配置 config.json 原文上限（2 MiB） / Maximum raw sparse root config.json size (2 MiB).
	maxSparseIndex          = 8 << 20  // 单包索引 JSON 原文上限（8 MiB） / Maximum raw per-package index JSON size (8 MiB).
	maxSparseVersionHistory = 32 << 20 // 元数据缓存中单包历史不可变版本表的附加预算（32 MiB） / Additional cache budget for immutable version history per package (32 MiB).
)

// FetchPolicy 将刷新可变元数据与获取已知摘要对象的权限分开，零值表示离线使用。
// FetchPolicy separates permission to refresh mutable metadata from permission to fetch digest-pinned objects; zero value means offline use.
type FetchPolicy struct {
	Refresh bool // 是否允许对可变元数据（config.json、单包索引）发起网络刷新或条件请求 / Allow network refreshes or conditional requests for mutable metadata (config.json, package indexes).
	Fetch   bool // 是否允许从网络拉取已知内容摘要的对象（归档、配方包、证明等） / Allow downloading digest-addressed objects (archives, recipe bundles, proofs, etc.).
}

// OpenWithConfig 结合用户配置和本次命令的策略打开仓库。离线设置优先，
// 只有配置了网络入口且策略允许请求时才初始化传输层。
// OpenWithConfig opens a store using user config and the command's fetch policy. Offline mode takes precedence,
// and the transport layer is initialized only when registries are configured and policy permits requests.
func OpenWithConfig(ctx context.Context, cacheDir, registryDir string, config Config, policy FetchPolicy, progress func(FetchProgress)) (*Store, error) {
	store, err := Open(cacheDir, config.RegistryDir(registryDir))
	if err != nil {
		return nil, err
	}
	if config.offline {
		policy = FetchPolicy{}
	}
	store.ctx, store.config, store.policy = ctx, config, policy
	store.enableBundledRegistry()
	if len(config.Registries) > 0 && (policy.Fetch || policy.Refresh) {
		options := config.TransportOptions()
		options.Progress = progress
		transport, err := NewTransport(options)
		if err != nil {
			return nil, err
		}
		store.transport = transport
	}
	return store, nil
}

// OnlineEnabled 报告仓库是否已启用网络传输，不代表当前策略允许任意种类的请求。
// OnlineEnabled reports whether a network transport is initialized; it does not imply all request types are permitted.
func (s *Store) OnlineEnabled() bool {
	return s.transport != nil
}

// FetchAllowed 返回下载外部输入所需的有效授权，即使依赖来自内嵌镜像也要单独判断。
// FetchAllowed returns whether downloading external inputs is effectively permitted, checked independently even for bundled mirrors.
func (s *Store) FetchAllowed() bool { return s.policy.Fetch }

// sparseConfigDocument 描述稀疏仓库的根元数据。signed 与 signatures 由本地验证过程填入，
// 无法直接从远端文档反序列化。
// sparseConfigDocument describes sparse registry root metadata. signed and signatures are populated only by local verification
// and cannot be deserialized directly from remote JSON.
type sparseConfigDocument struct {
	Format             int               `json:"format"`                        // 配置格式版本，当前固定为 1 / Config format version, currently fixed at 1.
	Name               string            `json:"name"`                          // 仓库逻辑名称 / Logical registry name.
	Packages           []string          `json:"packages,omitempty"`            // 仓库公开的包名清单（大小写不敏感去重） / Published package names (case-insensitively unique).
	TrustedKeys        map[string]string `json:"trusted-keys,omitempty"`        // 签名配置向包索引与配方委派的可信公钥集合 / Trusted public keys delegated by a signed config for indexes and recipes.
	RequireSignature   bool              `json:"require-signature,omitempty"`   // 是否强制验证元数据签名（未签名配置禁止置真） / Require metadata signatures (forbidden on unsigned configs).
	SignatureThreshold int               `json:"signature-threshold,omitempty"` // 委派验签所需的最少不同有效签名数 / Minimum distinct valid signatures required for delegated verification.

	signed     bool            // 根配置本身是否已通过可信根策略验签 / Whether the root config itself passed trusted-root signature verification.
	signatures SignaturePolicy // 后续验证单包索引与配方证明所采用的生效策略 / Effective signature policy used to verify package indexes and recipe proofs.
}

// sparseIndexDocument 以单个包为单位提供版本、修订记录和可选的目录摘要，便于按需加载。
// sparseIndexDocument provides versions, revisions, and optional catalog summaries per package for on-demand loading.
type sparseIndexDocument struct {
	Format    int                       `json:"format"`              // 索引格式版本，当前固定为 1 / Index format version, currently fixed at 1.
	Name      string                    `json:"name"`                // 所属包名 / Owning package name.
	Versions  []Version                 `json:"versions"`            // 该包的全部已发布修订记录 / All published revision records for this package.
	Summaries map[string]CatalogSummary `json:"summaries,omitempty"` // 可选的目录摘要，用于搜索时免读取配方 / Optional catalog summaries enabling search without reading recipes.
}

// sparseMetadataCache 缓存正文、摘要、实际请求地址的标识和条件请求所用的 ETag。
// Versions 额外保存已见过的不可变版本内容。
// sparseMetadataCache caches metadata body, digest, actual request URL identifier, and ETag for conditional requests.
// Versions additionally retains previously observed immutable version records.
type sparseMetadataCache struct {
	Resource string    `json:"resource"`           // 改写后实际请求 URL 的 SHA-256，用于判断 ETag 归属站点 / SHA-256 of the rewritten request URL to scope the ETag to its origin.
	ETag     string    `json:"etag,omitempty"`     // 与 Resource 站点对应的 HTTP 验证器 / HTTP validator paired with Resource.
	SHA256   string    `json:"sha256"`             // Body 原始字节的 SHA-256 / SHA-256 of the raw Body bytes.
	Body     []byte    `json:"body"`               // 最近一次通过校验的元数据原文（可能为签名信封） / Most recently verified raw metadata bytes (possibly a signed envelope).
	Versions []Version `json:"versions,omitempty"` // 历史见过的不可变版本集合，用于检测同修订号内容篡改 / Previously seen immutable versions used to detect tampering under the same revision.
}

// LockedSparseSnapshot 从已验证的锁定记录还原指定版本候选，不请求仓库的当前元数据。
// 签名仓库需通过带证明的入口重放。
// LockedSparseSnapshot reconstructs version candidates from verified lock records without querying current mutable registry metadata.
// Signed registries must be replayed through LockedSparseSnapshotWithProofs.
func (s *Store) LockedSparseSnapshot(name, expected string, locked []Version) (*Snapshot, error) {
	return s.LockedSparseSnapshotWithProofs(LockRegistryReference{Name: name, SHA256: expected, Kind: SparseKind}, locked)
}

// LockedSparseSnapshotWithProofs 仅用锁文件指定的精确元数据与证明重建快照。
// 缺失证明时不会向可变的当前索引请求替代内容。
// LockedSparseSnapshotWithProofs rebuilds a snapshot solely from exact metadata and proofs pinned by the lockfile,
// never substituting mutable current indexes when proofs are missing.
func (s *Store) LockedSparseSnapshotWithProofs(pin LockRegistryReference, locked []Version) (*Snapshot, error) {
	if pin.Name == officialRegistryName && s.seed != nil {
		seed, err := s.seed()
		if err != nil {
			return nil, err
		}
		return seed.LockedSparseSnapshotWithProofs(pin, locked)
	}
	if !isRegistryName(pin.Name) || !validDigest(pin.SHA256) {
		return nil, fmt.Errorf("LOCK_INVALID: invalid sparse registry identity %q SHA-256 %q", pin.Name, pin.SHA256)
	}
	versions, err := parseIndexVersions(pin.Name, "", locked, true)
	if err != nil {
		return nil, fmt.Errorf("LOCK_INVALID: %w", err)
	}
	snapshot := &Snapshot{Name: pin.Name, SHA256: pin.SHA256, Kind: SparseKind, Signed: pin.Signed, store: s, versions: versions}
	// 未签名的记录既不能绕过本地强制验签策略，也不能混入只对签名仓库有效的证明字段。
	// Unsigned records cannot bypass a local required-signature policy or carry proof fields valid only for signed registries.
	if !pin.Signed {
		if s.config.TrustFor(pin.Name).Required {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s requires signatures; the lock has no signature proofs", pin.Name)
		}
		for _, record := range locked {
			if record.IndexProofSHA256 != "" || record.PortProofSHA256 != "" {
				return nil, fmt.Errorf("LOCK_INVALID: signature proofs require a signed registry")
			}
		}
		return snapshot, nil
	}
	// 先验证锁定的根配置，取得受信任的委派密钥，再逐包核对签名索引中的锁定版本。
	// Verify the locked root config first to obtain delegated trusted keys, then verify locked versions per package index.
	config := new(sparseConfigDocument)
	_, err = s.signatureProof(pin.Name, pin.SHA256, signedSize(maxSparseConfig), func(body []byte) error {
		if err := s.parseAuthenticatedSparseConfig(body, pin.Name, config); err != nil {
			return err
		}
		if !config.signed {
			return fmt.Errorf("required registry configuration signature is missing")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	snapshot.signatures = config.signatures
	for _, name := range slices.Sorted(maps.Keys(versions)) {
		if err := snapshot.verifyLockedIndex(name, versions[name]); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

// sparseSnapshot 为同一仓库只建立一次当前稀疏视图。优先匹配本地配置，
// 必要时依据策略读取缓存或刷新配置，单包索引留到首次查询时加载。
// sparseSnapshot builds the current sparse view at most once per registry. It prefers local config,
// falls back to cache or refresh according to policy, and defers per-package index loading until first lookup.
func (s *Store) sparseSnapshot(name string) (*Snapshot, error) {
	s.metadataMu.Lock()
	defer s.metadataMu.Unlock()
	if snapshot := s.sparseSnapshots[name]; snapshot != nil {
		return snapshot, nil
	}
	config, body, err := s.readLocalSparseConfig()
	if err != nil {
		return nil, err
	}
	local := config != nil && config.Name == name
	if !local {
		if s.config.Registries[name].URL == "" {
			return nil, nil
		}
		config = new(sparseConfigDocument)
		body, err = s.fetchMetadata(name, "config.json", "", signedSize(maxSparseConfig), func(body []byte) ([]Version, error) {
			return nil, s.parseAuthenticatedSparseConfig(body, name, config)
		})
		if errors.Is(err, fs.ErrNotExist) {
			return nil, s.missing("registry "+name, "sparse configuration", "")
		}
		if err != nil {
			return nil, err
		}
	}
	if config.signed {
		if err := s.rememberSignatureProof(body); err != nil {
			return nil, err
		}
	}
	snapshot := &Snapshot{Name: name, SHA256: digestBytes(body), Kind: SparseKind, Signed: config.signed,
		store: s, versions: make(map[string][]Version), sparse: config, sparseLocal: local, signatures: config.signatures}
	if s.sparseSnapshots == nil {
		s.sparseSnapshots = make(map[string]*Snapshot)
	}
	s.sparseSnapshots[name] = snapshot
	return snapshot, nil
}

// readLocalSparseConfig 读取离线镜像根部的 config.json，缺失表示没有稀疏配置。
// 文件存在但格式或认证无效时不能回退到其他来源。
// readLocalSparseConfig reads config.json at the offline mirror root; absence means no sparse config exists.
// If present but invalid or untrusted, callers must not fall back to another source.
func (s *Store) readLocalSparseConfig() (*sparseConfigDocument, []byte, error) {
	if s.local == "" {
		return nil, nil, nil
	}
	body, err := readMetadataFile(s.local, "config.json", signedSize(maxSparseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	var config sparseConfigDocument
	if err == nil {
		var identity struct {
			Name    string `json:"name"`
			Payload []byte `json:"payload"`
		}
		err = json.Unmarshal(body, &identity)
		if err == nil && identity.Payload != nil {
			// 此时签名信封中的名称还未认证，只能用来选择本地信任的公钥，随后必须验证整个签名文档。
			// The name inside the envelope is unauthenticated at this point and is used only to pick local trust keys before verifying the full signature.
			identity.Name = ""
			err = json.Unmarshal(identity.Payload, &identity)
		}
		if err == nil && isRegistryName(identity.Name) {
			err = s.parseAuthenticatedSparseConfig(body, identity.Name, &config)
		} else if err == nil {
			err = fmt.Errorf("invalid sparse registry identity")
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: local sparse config.json: %w", err)
	}
	return &config, body, nil
}

// parseAuthenticatedSparseConfig 以本地根策略验证配置，再决定包索引与配方采用的密钥。
// 只有经过签名的配置可以委派密钥或声明签名阈值。
// parseAuthenticatedSparseConfig verifies config against the local root trust policy and derives the policy for indexes and recipes.
// Only signed configs may delegate keys or declare signature thresholds.
func (s *Store) parseAuthenticatedSparseConfig(body []byte, name string, config *sparseConfigDocument) error {
	root := s.config.TrustFor(name)
	subject := SignatureSubject{Kind: "config", Registry: name, Identity: "config.json"}
	payload, signed, err := VerifyEnvelope(subject, body, root, maxSparseConfig)
	if err != nil {
		return fmt.Errorf("%w: %v", errMetadataSignature, err)
	}
	if err := parseSparseConfig(payload, name, config); err != nil {
		return err
	}
	// 未签名配置不得携带任何签名策略或密钥委派字段，防止未授权篡改验签规则。
	// Reject signing policy or key delegation fields on unsigned configs to prevent unauthorized policy tampering.
	if !signed && (config.RequireSignature || config.TrustedKeys != nil || config.SignatureThreshold != 0) {
		return fmt.Errorf("registry signing policy lacks a signature from a trusted root")
	}
	config.signed = signed
	config.signatures = root
	// 已签名配置后续一律强制验签；只有显式给出 TrustedKeys 时才切换到委派策略。
	// Signed configs always require downstream signatures; switch to delegated keys only when TrustedKeys is explicitly specified.
	if signed {
		config.signatures.Required = true
		if config.TrustedKeys != nil {
			config.signatures, err = NewSignaturePolicy(true, config.SignatureThreshold, config.TrustedKeys)
		} else if config.SignatureThreshold != 0 {
			err = fmt.Errorf("signature-threshold requires explicitly delegated trusted-keys")
		}
	}
	return err
}

// parseSparseConfig 严格验证稀疏配置格式和仓库名称，对包名做大小写折叠后去重，
// 避免同名索引产生歧义。
// parseSparseConfig strictly validates config format and registry name and enforces case-insensitive uniqueness of package names.
func parseSparseConfig(body []byte, expected string, config *sparseConfigDocument) error {
	*config = sparseConfigDocument{}
	if err := decodeRegistryJSON(body, config); err != nil {
		return err
	}
	if config.Format != 1 || !isRegistryName(config.Name) || expected != "" && config.Name != expected {
		return fmt.Errorf("unexpected sparse registry format or name for %q", expected)
	}
	seen := make(map[string]bool, len(config.Packages))
	for _, name := range config.Packages {
		key := strings.ToLower(name)
		if !isRegistryName(name) || seen[key] {
			return fmt.Errorf("invalid or duplicate sparse package name %q", name)
		}
		seen[key] = true
	}
	return nil
}

// PackageVersions 首次查询某包时加载对应的稀疏索引。
// 完整索引和从锁文件重放的快照已包含候选记录，直接返回副本。
// PackageVersions lazily loads the sparse index on first query for a package.
// Full-index and lock-replayed snapshots already hold all candidates and return a clone directly.
func (s *Snapshot) PackageVersions(name string) ([]Version, error) {
	if !isRegistryName(name) {
		return nil, fmt.Errorf("invalid registry package name %q", name)
	}
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	if versions, found := s.versions[name]; found || s.sparse == nil {
		return slices.Clone(versions), nil
	}
	var versions []Version
	var summaries map[string]CatalogSummary
	parse := func(body []byte) ([]Version, error) {
		var err error
		versions, err = s.authenticatedIndex(name, body, &summaries)
		return versions, err
	}
	indexPath := sparseIndexPath(name)
	var body []byte
	err := fs.ErrNotExist
	if s.sparseLocal {
		body, err = readMetadataFile(s.store.local, indexPath, signedSize(maxSparseIndex))
		if err == nil {
			_, err = parse(body)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: local sparse index %s/%s: %w", s.Name, name, err)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		body, err = s.store.fetchMetadata(s.Name, indexPath, name, signedSize(maxSparseIndex), parse)
	}
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		versions = nil
	} else if s.Signed {
		if err := s.store.rememberSignatureProof(body); err != nil {
			return nil, err
		}
	}
	// 缺失的包也登记为空结果，使同一快照内的后续查询有一致的结果且无需重复访问。
	// Cache missing packages as nil slices so repeated queries within the same snapshot stay consistent without re-fetching.
	s.versions[name] = versions
	if err == nil && len(summaries) != 0 {
		if s.summaries == nil {
			s.summaries = make(map[string]map[string]CatalogSummary)
		}
		s.summaries[name] = summaries
	}
	return slices.Clone(versions), nil
}

// authenticatedIndex 按仓库与包名验证索引签名，检查索引和根配置的签名状态一致，
// 再校验版本、目录摘要与每份配方的证明引用。
// authenticatedIndex verifies the index envelope against the registry/package subject, ensures signature status matches the root config,
// and validates versions, catalog summaries, and recipe proof references.
func (s *Snapshot) authenticatedIndex(name string, body []byte, summaries *map[string]CatalogSummary) ([]Version, error) {
	subject := SignatureSubject{Kind: "index", Registry: s.Name, Identity: name}
	payload, signed, err := VerifyEnvelope(subject, body, s.signatures, maxSparseIndex)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errMetadataSignature, err)
	}
	if signed != s.Signed {
		return nil, fmt.Errorf("%w: a signed index requires an authenticated registry configuration", errMetadataSignature)
	}
	var index sparseIndexDocument
	if err := decodeRegistryJSON(payload, &index); err != nil {
		return nil, err
	}
	if index.Format != 1 || index.Name != name || index.Versions == nil {
		return nil, fmt.Errorf("unexpected sparse index format or package name for %q", name)
	}
	parsed, err := parseIndexVersions(s.Name, name, index.Versions, true)
	if err != nil {
		return nil, err
	}
	versions := parsed[name]
	if err := validateCatalogSummaries(versions, index.Summaries); err != nil {
		return nil, err
	}
	if summaries != nil {
		*summaries = index.Summaries
	}
	for i := range versions {
		if signed {
			if !validDigest(versions[i].PortProofSHA256) {
				return nil, fmt.Errorf("signed index lacks a valid recipe signature proof")
			}
			versions[i].IndexProofSHA256 = digestBytes(body)
		} else if versions[i].PortProofSHA256 != "" {
			return nil, fmt.Errorf("unsigned index contains a recipe signature proof")
		}
	}
	return versions, nil
}

// verifyLockedIndex 按锁中固定的索引证明恢复经过认证的记录并逐项比对。
// 撤回状态不参与内容身份比较，最终以签名索引中的值为准。
// verifyLockedIndex restores authenticated records from the pinned index proof and compares every locked record.
// Yanked status is excluded from identity comparison and taken from the authenticated index.
func (s *Snapshot) verifyLockedIndex(name string, versions []Version) error {
	// 同一包的锁定版本共用同一个索引证明；逐项核对时忽略 Yanked 差异并采信索引中的最新状态。
	// Locked versions of a package share one index proof; ignore Yanked differences during comparison and adopt the index's value.
	digest := versions[0].IndexProofSHA256
	if !validDigest(digest) {
		return fmt.Errorf("LOCK_INVALID: missing index signature proof for %s/%s", s.Name, name)
	}
	_, err := s.store.signatureProof(s.Name, digest, signedSize(maxSparseIndex), func(body []byte) error {
		authenticated, err := s.authenticatedIndex(name, body, nil)
		if err != nil {
			return err
		}
		records := make(map[string]Version, len(authenticated))
		for _, record := range authenticated {
			records[record.id(s.Name)] = record
		}
		for i, record := range versions {
			record.Yanked = false
			expected := records[record.id(s.Name)]
			yanked := expected.Yanked
			expected.Yanked = false
			if expected != record {
				return fmt.Errorf("signed index does not authenticate lock record %s", record.id(s.Name))
			}
			versions[i].Yanked = yanked
		}
		return nil
	})
	return err
}

// parseIndexVersions 按包名归组并拒绝重复修订。
// 归档、逐文件和纯预编译来源各有不同的摘要组合，稀疏仓库还必须固定配方归档摘要。
// parseIndexVersions groups records by package name and rejects duplicate revisions.
// Archive, file-list, and prebuilt-only sources require distinct digest combinations, and sparse registries must pin PortArchiveSHA256.
func parseIndexVersions(registry, pkg string, records []Version, sparse bool) (map[string][]Version, error) {
	versions := make(map[string][]Version)
	seen := make(map[string]bool)
	for _, version := range records {
		id := version.id(registry)
		_, versionErr := semver.StrictNewVersion(version.Version)
		// 校验各 SourceKind 对应的摘要字段组合：
		// 空（归档）需同时有归档与源码树摘要；files 需有源码树摘要且无归档摘要；prebuilt 两项均须为空。
		// Validate digest field combinations per SourceKind: empty (archive) needs both archive and tree digests;
		// files needs tree digest only; prebuilt requires both empty.
		validSource := validDigest(version.SourceTreeSHA256) &&
			(version.SourceKind == "" && validDigest(version.ArchiveSHA256) || version.SourceKind == "files" && version.ArchiveSHA256 == "") ||
			version.SourceKind == PrebuiltSourceKind && version.ArchiveSHA256 == "" && version.SourceTreeSHA256 == ""
		// 稀疏仓库要求同时固定配方树摘要与配方压缩包摘要，传统完整索引允许省略压缩包摘要。
		// Sparse registries require both PortTreeSHA256 and PortArchiveSHA256; legacy full indexes may omit PortArchiveSHA256.
		validPort := validDigest(version.PortTreeSHA256) &&
			(validDigest(version.PortArchiveSHA256) || !sparse && version.PortArchiveSHA256 == "")
		if !isRegistryName(version.Name) || pkg != "" && version.Name != pkg || versionErr != nil || version.Revision <= 0 ||
			!validSource || !validPort ||
			version.PortProofSHA256 != "" && !validDigest(version.PortProofSHA256) ||
			version.IndexProofSHA256 != "" && !validDigest(version.IndexProofSHA256) {
			return nil, fmt.Errorf("invalid version record %s", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate version record %s", id)
		}
		seen[id] = true
		versions[version.Name] = append(versions[version.Name], version)
	}
	return versions, nil
}

// sparseIndexPath 用包名前两个字符的小写形式分片，单字符包名直接使用该字符，
// 文件名保留原名。
// sparseIndexPath shards package indexes by the lowercased first two characters (or single character) while preserving the original filename.
func sparseIndexPath(name string) string {
	return "index/" + strings.ToLower(name[:min(2, len(name))]) + "/" + name + ".json"
}

// sparseArchivePath 由已验证的源码摘要生成对象路径，用前两个十六进制字符分散目录条目。
// sparseArchivePath derives a content-addressed archive path sharded by the first two hex characters of the digest.
func sparseArchivePath(digest string) string {
	return "archives/sha256/" + digest[:2] + "/" + digest
}

// sparsePortPath 按配方树摘要定位压缩包，传输字节还需与版本记录中的归档摘要单独比对。
// sparsePortPath locates a recipe bundle by tree digest; transferred bytes are separately verified against PortArchiveSHA256.
func sparsePortPath(treeDigest string) string {
	return "ports/sha256/" + treeDigest[:2] + "/" + treeDigest + ".tar.zst"
}

// decodeRegistryJSON 只接受一个完整 JSON 文档，拒绝未知字段及尾随值，
// 避免静默忽略不支持的元数据。
// decodeRegistryJSON accepts exactly one complete JSON document and rejects unknown fields or trailing data.
func decodeRegistryJSON(body []byte, document any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(document); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return fmt.Errorf("unexpected data after registry JSON document")
	}
	return nil
}

// readMetadataFile 从仓库根内读取常规元数据文件，以多读一个字节的方式识别超出上限的输入。
// readMetadataFile reads a regular metadata file inside root using limit+1 bytes to detect oversized input.
func readMetadataFile(root, path string, limit int64) ([]byte, error) {
	file, err := openRegular(root, path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = fmt.Errorf("registry metadata exceeds %d bytes", limit)
	}
	return body, err
}

// endpoint 构造仓库对象地址，再按用户镜像规则改写。没有配置网络入口时保留空地址。
// endpoint builds the registry object URL and applies user mirror rewrite rules, returning empty when unconfigured.
func (s *Store) endpoint(registry, path string) (string, error) {
	endpoint, err := s.canonicalEndpoint(registry, path)
	if err != nil || endpoint == "" {
		return endpoint, err
	}
	return s.config.RewriteURL(endpoint), nil
}

// canonicalEndpoint 在仓库配置的原始基址上拼接对象路径，供镜像改写前确定稳定的缓存身份。
// canonicalEndpoint joins path onto the configured base URL before mirror rewriting to provide a stable cache key.
func (s *Store) canonicalEndpoint(registry, path string) (string, error) {
	root := s.config.Registries[registry].URL
	if root == "" {
		return "", nil
	}
	endpoint, err := url.JoinPath(root, path)
	if err != nil {
		return "", fmt.Errorf("invalid endpoint for registry %s", registry)
	}
	return endpoint, nil
}

// fetchMetadata 读取并按当前策略验证稀疏元数据。允许刷新时在对象锁内进行条件请求，
// 只有新正文和历史版本约束都通过校验后才原子更新缓存。
// fetchMetadata reads and verifies sparse metadata under current policy. When refresh is allowed it acquires an exclusive lease,
// performs conditional HTTP fetches, and atomically updates cache only after content and immutable history checks succeed.
func (s *Store) fetchMetadata(registry, path, pkg string, limit int64, verify func([]byte) ([]Version, error)) ([]byte, error) {
	canonical, err := s.canonicalEndpoint(registry, path)
	if err != nil {
		return nil, err
	}
	if canonical == "" {
		return nil, fs.ErrNotExist
	}
	endpoint := s.config.RewriteURL(canonical)
	// 缓存文件名绑定规范地址，ETag 则绑定实际镜像地址。切换镜像时可以复核旧正文，
	// 但不能把旧站点的验证器发往新站点。
	// Key the cache file by canonical URL and scope ETag to the rewritten mirror URL so switching mirrors never sends an old origin's validator.
	resource := digestBytes([]byte(endpoint))
	label := "registry " + registry + " " + path
	root, name := filepath.Join(s.cache, "metadata"), digestBytes([]byte(canonical))+".json"
	// 预留 Base64/JSON 编码开销（2*limit+4096）；单包索引还需额外容纳历史不可变版本记录。
	// Reserve Base64/JSON overhead (2*limit+4096); package indexes also budget for retained immutable version history.
	cacheLimit := 2*limit + 4096
	if pkg != "" {
		cacheLimit += maxSparseVersionHistory
	}
	// 仅在允许刷新且已启用传输时对缓存文件加独占租约，避免并发刷新互相覆盖验证器或历史表。
	// Acquire an exclusive lease only when refreshing over transport so concurrent refreshes do not clobber validators or history.
	refresh := s.policy.Refresh && s.transport != nil
	if refresh {
		if err := os.MkdirAll(root, 0o755); err != nil {
			return nil, err
		}
		unlock, err := platform.LeaseFile(s.ctx, filepath.Join(root, name+".lock"), platform.ExclusiveLease)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	var cache sparseMetadataCache
	old, err := readMetadataFile(root, name, cacheLimit)
	if err == nil {
		err = decodeRegistryJSON(old, &cache)
		if err == nil && (int64(len(cache.Body)) > limit || digestBytes(cache.Body) != cache.SHA256 ||
			!validDigest(cache.Resource) || cache.ETag != "" && !validFetchETag(cache.ETag)) {
			err = fmt.Errorf("cached metadata digest, length, or validator is invalid")
		}
		if err == nil {
			_, err = parseIndexVersions(registry, pkg, cache.Versions, true)
		}
		if err == nil {
			var versions []Version
			versions, err = verify(cache.Body)
			if err == nil {
				cache.Versions, err = rememberSparseVersions(registry, cache.Versions, versions)
			}
		}
	}
	// 本地策略或委派密钥变化可能使旧签名失效。允许刷新时丢弃旧验证器并取得完整文档，
	// 按当前信任策略重新验证。
	// Trust policy or delegated key rotation may invalidate cached signatures; when refresh is enabled, drop the validator and re-fetch in full.
	if refresh && errors.Is(err, errMetadataSignature) {
		cache.Resource, cache.ETag, cache.Body = "", "", nil
		err = fs.ErrNotExist
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: cached %s: %w", label, err)
	}
	if !refresh {
		return cache.Body, err
	}
	var etag string
	if cache.Resource == resource {
		etag = cache.ETag
	}
	stage, err := os.MkdirTemp(root, ".metadata-")
	if err != nil {
		return nil, err
	}
	defer platform.RemoveAll(stage)
	const bodyName = "body"
	result, err := s.transport.Fetch(s.ctx, FetchRequest{URLs: []string{endpoint}, MaxBytes: limit, IfNoneMatch: etag, Label: label}, filepath.Join(stage, bodyName))
	if errors.Is(err, ErrDownloadNotFound) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	// 只有确实发送过匹配的 ETag 才能接受 304，此时返回的是前面已重新验证的缓存正文。
	// Accept 304 only when a matching ETag was sent, returning the already re-verified cached body.
	if result.NotModified {
		if etag == "" {
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s returned an unrequested 304 response", label)
		}
		return cache.Body, nil
	}
	body, err := readMetadataFile(stage, bodyName, limit)
	if err == nil {
		var versions []Version
		versions, err = verify(body)
		if err == nil {
			cache.Versions, err = rememberSparseVersions(registry, cache.Versions, versions)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", label, err)
	}
	cache.Resource, cache.ETag, cache.SHA256, cache.Body = resource, result.ETag, digestBytes(body), body
	encoded, err := json.Marshal(cache)
	if err != nil {
		return nil, err
	}
	if int64(len(encoded)) > cacheLimit {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s exceeds the cached metadata limit", label)
	}
	if err := platform.WriteFile(filepath.Join(root, name), encoded, 0o600); err != nil {
		return nil, err
	}
	return body, nil
}

// rememberSparseVersions 合并历次见过的版本身份，忽略可变的撤回状态和可轮换的签名证明。
// 相同包、版本与修订号若指向不同内容，必须另发新修订。
// rememberSparseVersions merges observed version identities while ignoring mutable yanked flags and rotatable proof digests.
// Any content change under the same package, version, and revision requires publishing a new revision.
func rememberSparseVersions(registry string, history, current []Version) ([]Version, error) {
	known := make(map[string]Version, len(history)+len(current))
	for _, versions := range [][]Version{history, current} {
		for _, version := range versions {
			id := version.id(registry)
			version.Yanked, version.IndexProofSHA256, version.PortProofSHA256 = false, "", ""
			if prior, exists := known[id]; exists && prior != version {
				return nil, fmt.Errorf("%s changed immutable content; publish a new recipe revision", id)
			}
			known[id] = version
		}
	}
	result := make([]Version, 0, len(known))
	for _, version := range known {
		result = append(result, version)
	}
	slices.SortFunc(result, compareVersions)
	return result, nil
}
