// Package registry 负责加载包仓库快照，校验配方、源码和预编译包，
// 并按内容摘要缓存和分发对象。
// Package registry loads registry snapshots, verifies recipes, sources, and prebuilt artifacts,
// and caches and distributes objects by content digest.
package registry

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// Store 保存一次调用使用的缓存根、可选离线输入、拉取策略和信任配置。稀疏快照延迟加载，
// metadataMu 保护共享的元数据状态。
// Store holds the cache root, optional offline input, fetch policy, and trust configuration for a single invocation.
// Sparse snapshots are loaded lazily, with metadataMu guarding shared metadata state.
type Store struct {
	cache           string                 // 缓存根目录（位于调用方 cacheDir 下的 registry 子目录） / Cache root directory (registry subdirectory under cacheDir).
	local           string                 // 可选的本地离线目录或已导入 ZIP 解包目录的绝对路径 / Optional absolute path to a local offline directory or extracted mirror ZIP.
	ctx             context.Context        // 用于取消拉取、导入和发布的上下文 / Context used to cancel fetches, imports, and publications.
	config          Config                 // 用户仓库配置、镜像改写与信任策略 / User registry configuration, mirror rewrites, and trust policies.
	revocations     model.Revocations      // 已加载的包版本撤销列表 / Loaded package revision revocation policy.
	policy          FetchPolicy            // 当前调用允许的元数据刷新与对象下载权限 / Permitted metadata refresh and object download policy for this call.
	transport       ObjectTransport        // 启用在线拉取时的传输实例，离线为 nil / Active transport when online fetching is enabled; nil offline.
	metadataMu      sync.Mutex             // 保护 sparseSnapshots 的懒加载初始化与读取 / Guards lazy initialization and reads of sparseSnapshots.
	sparseSnapshots map[string]*Snapshot   // 仓库名到当前稀疏快照的单例缓存 / Singleton cache mapping registry name to its current sparse snapshot.
	seed            func() (*Store, error) // 内嵌官方仓库镜像的按需一次性导入函数 / One-shot lazy loader for the bundled official registry mirror.
}

// Snapshot 表示一份固定的仓库视图。完整索引一次提供所有版本，
// 稀疏索引按需填充版本和摘要信息，访问共享版本表时使用 versionsMu。
// Snapshot represents a pinned view of a registry. Full indexes populate all versions up front,
// while sparse indexes populate versions and summaries on demand under versionsMu.
type Snapshot struct {
	Name   string // 仓库逻辑名称 / Logical registry name.
	SHA256 string // 完整索引原文摘要，或稀疏仓库 config.json（含签名信封）的摘要 / Digest of the full index or sparse config.json (including signed envelope).
	Kind   string // 空串表示传统完整索引，SparseKind 表示稀疏仓库 / Empty for legacy full index; SparseKind for sparse registries.
	Signed bool   // 当前快照是否已通过签名认证 / Whether this snapshot passed signature authentication.

	store       *Store                               // 所属仓库存储实例 / Owning registry store instance.
	versions    map[string][]Version                 // 按包名索引的版本记录表（稀疏模式按需填充） / Version records indexed by package name (lazily populated in sparse mode).
	summaries   map[string]map[string]CatalogSummary // 按包名与版本键索引的可选目录摘要 / Optional catalog summaries keyed by package name and version key.
	versionsMu  sync.Mutex                           // 保护 versions 与 summaries 的并发读写 / Protects concurrent access to versions and summaries.
	sparse      *sparseConfigDocument                // 稀疏根配置文档（非稀疏或锁重放快照为 nil） / Sparse root config document (nil for legacy or lock-replayed snapshots).
	sparseLocal bool                                 // 稀疏配置是否来自 s.local 本地镜像 / Whether sparse configuration came from the s.local mirror.
	signatures  SignaturePolicy                      // 验证该快照下索引、配方与回执证明的策略 / Signature policy used to verify indexes, recipes, and receipts.
}

// Version 用包名、版本和修订号定位条目，分别记录源码、配方树、传输归档与证明的摘要。
// IndexProofSHA256 由加载流程补充，不写入版本 JSON。
// Yanked 标记已撤回的版本。求解器会跳过它，除非要沿用旧锁中选定的同一修订。
// Version identifies a registry entry by name, version, and revision and records source, recipe tree, archive, and proof digests.
// IndexProofSHA256 is populated during loading and omitted from version JSON.
// Yanked marks a withdrawn revision skipped by the solver unless preserving the same revision from an existing lockfile.
type Version struct {
	Name              string `json:"name"`                          // 包名 / Package name.
	Version           string `json:"version"`                       // 语义化版本号 / Semantic version string.
	Revision          int    `json:"revision"`                      // 配方修订号（从 1 开始） / Recipe revision number (starting at 1).
	ArchiveSHA256     string `json:"archive-sha256,omitempty"`      // 源码归档传输摘要（files/prebuilt 为空） / Source archive transfer digest (empty for files/prebuilt).
	SourceKind        string `json:"source-kind,omitempty"`         // 源码来源类型（空为归档，或 files / prebuilt） / Source kind (empty for archive, or "files"/"prebuilt").
	SourceTreeSHA256  string `json:"source-tree-sha256,omitempty"`  // 解包后的逻辑源码树摘要 / Logical source tree digest after extraction.
	PortTreeSHA256    string `json:"port-tree-sha256"`              // 配方目录逻辑树摘要 / Logical recipe directory tree digest.
	PortArchiveSHA256 string `json:"port-archive-sha256,omitempty"` // 稀疏配方压缩归档传输摘要 / Transfer digest of the sparse compressed recipe archive.
	PortProofSHA256   string `json:"port-proof-sha256,omitempty"`   // 配方签名证明对象摘要 / Digest of the recipe signature proof object.
	IndexProofSHA256  string `json:"-"`                             // 加载时填入的索引签名证明摘要（不序列化） / Index signature proof digest populated at load time (not serialized).
	Yanked            bool   `json:"yanked,omitempty"`              // 是否已撤回（不再参与新解析） / Whether the revision is yanked from new resolution.
}

// Recipe 将已解析的配方与来源快照绑定。保留私有版本副本、源码选择规则、补丁和覆盖层，
// 后续物化时可核对身份并复用本次解析结果。
// Recipe binds a parsed recipe manifest to its originating snapshot, retaining private copies of version metadata,
// source selection rules, patches, and overlays so materialization can re-verify identity and reuse verified inputs.
type Recipe struct {
	Port    *model.Manifest // 解析后的 port.toml 配方清单 / Parsed port.toml recipe manifest.
	Version Version         // 对外暴露的版本记录副本 / Public copy of the version record.

	snapshot       *Snapshot                // 生成本配方的快照指针（用于归属校验） / Originating snapshot pointer for ownership checks.
	version        Version                  // 私有版本记录副本（防调用方篡改） / Private version copy guarding against caller mutation.
	strip          int                      // 解包源码归档时剥离的前导路径层级 / Leading path components stripped when extracting source archives.
	plainTar       bool                     // 是否为未压缩普通 TAR 归档 / Whether the source archive is an uncompressed plain TAR.
	includeFiles   []string                 // 源码白名单文件列表 / Optional allowlist of files to include from source.
	sourceFiles    []SourceFileReference    // 逐文件来源（source.files）引用清单 / Per-file source references for source-kind "files".
	sourceURLs     []string                 // 源码归档上游候选 URL 独立副本 / Private copy of upstream candidate URLs for the source archive.
	sourceFileURLs map[string][]string      // 逐文件摘要到上游候选 URL 列表的映射 / Map of source file SHA-256 to upstream candidate URLs.
	artifacts      []model.PrebuiltArtifact // 预编译产物条目独立副本 / Private copy of prebuilt artifact definitions.
	patches        []string                 // 配方自带补丁文件路径列表 / Ordered list of recipe patch file paths.
	patchedTree    string                   // 应用配方补丁后的预期源码树摘要 / Expected source tree digest after applying recipe patches.
	overlay        tree                     // 配方自带覆盖层逻辑目录树 / Logical directory tree of recipe overlay files.
	overlaySHA256  string                   // 配方覆盖层目录树摘要 / Logical digest of the recipe overlay tree.
}

// Open 初始化缓存并加载撤销规则，可选的本地输入支持目录或离线 ZIP。与回收器共享缓存时，
// 调用方须在使用这些对象的整个期间持有平台缓存租约。
// Open initializes the cache directory and revocation list, optionally accepting a local mirror directory or offline ZIP.
// When sharing cache with the garbage collector, callers must hold the platform cache lease while objects are in use.
func Open(cacheDir, registryDir string) (*Store, error) {
	if cacheDir == "" {
		return nil, fmt.Errorf("registry cache directory is required")
	}
	cache, err := filepath.Abs(cacheDir)
	if err != nil {
		return nil, err
	}
	policy, err := model.LoadRevocations()
	if err != nil {
		return nil, err
	}
	store := &Store{cache: filepath.Join(cache, "registry"), ctx: context.Background(), revocations: policy}
	if err := store.initializeLegacy(); err != nil {
		return nil, fmt.Errorf("CACHE_FAILED: initialize registry inventory: %w", err)
	}
	if registryDir != "" {
		store.local, err = filepath.Abs(registryDir)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(store.local)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("OFFLINE_OBJECT_MISSING: offline registry input %s: %w", store.local, err)
		}
		if err != nil {
			return nil, fmt.Errorf("offline registry input %s: %w", store.local, err)
		}
		// 若离线输入是常规 .zip 文件，则校验并导入到缓存 mirrors 目录后再按目录访问。
		// If the offline input is a regular .zip file, verify and import it into the mirrors cache before accessing it as a directory.
		if !info.IsDir() && strings.EqualFold(filepath.Ext(store.local), ".zip") {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: offline registry ZIP %s is not a regular file", store.local)
			}
			store.local, err = openMirrorZIP(store.cache, store.local)
			if err != nil {
				return nil, err
			}
		}
		root, err := os.OpenRoot(store.local)
		if err != nil {
			return nil, fmt.Errorf("offline registry directory %s: %w", store.local, err)
		}
		root.Close()
	}
	return store, nil
}

// isRegistryName 同时检查仓库名的模型约束和作为单个本地路径分量的安全性。
// isRegistryName checks both model naming constraints and safety as a single local path component.
func isRegistryName(name string) bool {
	return model.ValidName(name) && safeComponent(name)
}

// Names 合并内置来源、配置、缓存中的当前引用和本地镜像，去重后按名称排序。
// 枚举名称不会触发对象下载。
// Names merges bundled, configured, cached current-ref, and local mirror registry names, deduplicated and sorted.
// Enumerating names never triggers object downloads.
func (s *Store) Names() ([]string, error) {
	names := make(map[string]bool)
	if s.seed != nil {
		names[officialRegistryName] = true
	}
	for name := range s.config.Registries {
		names[name] = true
	}
	current := filepath.Join(s.cache, "current")
	entries, err := os.ReadDir(current)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		name, reference := strings.CutSuffix(entry.Name(), ".ref")
		if reference && entry.Type().IsRegular() && isRegistryName(name) {
			names[name] = true
		}
	}
	local, err := s.localRegistryNames()
	if err != nil {
		return nil, err
	}
	for name := range local {
		names[name] = true
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, nil
}

// PreferredRegistry 为未限定来源的包名选择仓库。显式提供的镜像若只包含一个仓库，
// 则优先于用户配置和内置默认值。
// PreferredRegistry selects a registry for unqualified package names. An explicit single-registry mirror
// takes precedence over user configuration and the built-in default.
func (s *Store) PreferredRegistry() (string, error) {
	local, err := s.localRegistryNames()
	if err != nil {
		return "", err
	}
	if len(local) == 1 {
		for name := range local {
			return name, nil
		}
	}
	return cmp.Or(s.config.defaultRegistry, s.config.builtInRegistry), nil
}

// DefaultSource 解析未限定来源的依赖。没有首选仓库时兼容旧版单仓库或名为 default 的布局，
// 仍有歧义时要求显式选择。
// DefaultSource resolves unqualified dependency sources, falling back to a lone registry or one named "default"
// and requiring an explicit choice if ambiguous.
func (s *Store) DefaultSource() (string, error) {
	if name, err := s.PreferredRegistry(); name != "" || err != nil {
		return name, err
	}
	names, err := s.Names()
	if err != nil {
		return "", err
	}
	if len(names) == 1 {
		return names[0], nil
	}
	if slices.Contains(names, "default") {
		return "default", nil
	}
	if len(names) == 0 {
		return "", fmt.Errorf("OFFLINE_OBJECT_MISSING: no local registry is available; set --registry-dir")
	}
	return "", fmt.Errorf("SOURCE_CONFLICT: choose an explicit registry from %s", strings.Join(names, ", "))
}

// localRegistryNames 同时识别稀疏配置与传统 registries 目录，
// 仅将包含可读常规索引的传统仓库加入结果。
// localRegistryNames detects both sparse root configs and legacy registries directories,
// including legacy registries only when they contain a readable regular index.json.
func (s *Store) localRegistryNames() (map[string]bool, error) {
	if s.local == "" {
		return nil, nil
	}
	names := make(map[string]bool)
	config, _, err := s.readLocalSparseConfig()
	if err != nil {
		return nil, err
	}
	if config != nil {
		names[config.Name] = true
	}
	entries, err := os.ReadDir(filepath.Join(s.local, "registries"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !isRegistryName(entry.Name()) {
			continue
		}
		index, err := openRegular(s.local, filepath.Join("registries", entry.Name(), "index.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		index.Close()
		names[entry.Name()] = true
	}
	return names, nil
}

// Snapshot 加载当前仓库快照或按摘要查找历史离线索引。
// 重放稀疏锁定记录应使用 LockedSparseSnapshot。
// Snapshot loads the current registry snapshot or looks up a historical offline index by digest.
// Replay locked sparse records via LockedSparseSnapshot.
func (s *Store) Snapshot(name, expected string) (*Snapshot, error) {
	if name == officialRegistryName && s.seed != nil && expected == "" {
		seed, err := s.seed()
		if err != nil {
			return nil, err
		}
		return seed.Snapshot(name, expected)
	}
	if !isRegistryName(name) || expected != "" && !validDigest(expected) {
		return nil, fmt.Errorf("invalid registry snapshot identity %q SHA-256 %q", name, expected)
	}
	// 固定摘要时先尝试已验证缓存。若对象存在却损坏，保留校验错误，不用其他来源掩盖异常。
	// For digest-pinned lookups check the verified cache first; if present but corrupted, surface the error rather than masking it.
	if expected != "" {
		cached, err := s.cachedSnapshot(name, expected)
		if cached != nil || err != nil {
			return cached, err
		}
	}
	if s.local != "" {
		current := filepath.Join("registries", name, "index.json")
		if expected == "" {
			if snapshot, err := s.signedMirrorSnapshot(name); snapshot != nil || err != nil {
				return snapshot, err
			}
		}
		// 历史快照按摘要查找，导入时保留当前引用。若历史文件缺失，也可使用摘要完全相同的当前索引。
		// Historical snapshots are looked up by digest without advancing current.ref; an exact-digest current index may also satisfy it.
		if expected != "" {
			history := filepath.Join("registries", name, "snapshots", expected+".json")
			data, err := readRegular(s.local, history)
			switch {
			case err == nil:
				return s.importSnapshot(name, expected, data, false)
			case !errors.Is(err, fs.ErrNotExist):
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s snapshot %s: %w", name, expected, err)
			}
		}
		data, err := readRegular(s.local, current)
		switch {
		case err == nil && (expected == "" || digestBytes(data) == expected):
			return s.importSnapshot(name, expected, data, true)
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s current snapshot: %w", name, err)
		}
	}
	// 只有未固定历史摘要的请求才可按稀疏索引或缓存的当前引用继续解析。
	// Only unpinned requests may fall through to sparse snapshots or cached current references.
	if expected == "" {
		if snapshot, err := s.sparseSnapshot(name); snapshot != nil || err != nil {
			return snapshot, err
		}
		return s.currentSnapshot(name)
	}
	return nil, s.missing("registry "+name, "index snapshot", expected)
}

// snapshotPath 以仓库名和索引摘要隔离缓存目录，允许同一仓库保留多个历史快照。
// snapshotPath isolates cached snapshots by registry name and index digest so multiple historical snapshots can coexist.
func (s *Store) snapshotPath(name, digest string) string {
	return filepath.Join(s.cache, "snapshots", name, digest)
}

// cachedSnapshot 重新读取并验证缓存索引。返回空快照且无错误代表未命中，
// 校验失败则向上报告。
// cachedSnapshot re-reads and verifies a cached index. A nil snapshot with nil error indicates a miss; verification errors propagate.
func (s *Store) cachedSnapshot(name, expected string) (*Snapshot, error) {
	var snapshot *Snapshot
	_, err := verifyObject(s.snapshotPath(name, expected), func(dir string) error {
		data, err := readRegular(dir, "index.json")
		if err != nil {
			return err
		}
		snapshot, err = s.parseSnapshot(name, expected, data)
		return err
	})
	return snapshot, err
}

// currentSnapshot 从可变的当前引用取出摘要，再按固定摘要读取对象。
// 分别报告缺失引用和引用指向的快照缺失。
// currentSnapshot reads the digest from the mutable current reference file and loads the pinned snapshot object,
// reporting missing references separately from missing target snapshots.
func (s *Store) currentSnapshot(name string) (*Snapshot, error) {
	data, err := readRegular(filepath.Join(s.cache, "current"), name+".ref")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, s.missing("registry "+name, "current index snapshot", "")
	}
	if err != nil {
		return nil, err
	}
	digest := strings.TrimSpace(string(data))
	if !validDigest(digest) {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: invalid cached reference for registry %s", name)
	}
	snapshot, err := s.cachedSnapshot(name, digest)
	if snapshot == nil && err == nil {
		return nil, s.missing("registry "+name, "index snapshot", digest)
	}
	return snapshot, err
}

// importSnapshot 校验原始索引后将其作为不可变对象发布。
// 只有导入当前版本时才在发布成功后更新可变引用。
// importSnapshot validates raw index bytes and publishes them as an immutable snapshot object,
// updating the mutable current reference only when importing the current snapshot.
func (s *Store) importSnapshot(name, expected string, data []byte, current bool) (*Snapshot, error) {
	if expected == "" {
		expected = digestBytes(data)
	}
	verify := func(dir string) error {
		cached, err := readRegular(dir, "index.json")
		if err != nil {
			return err
		}
		_, err = s.parseSnapshot(name, expected, cached)
		return err
	}
	snapshot, err := s.parseSnapshot(name, expected, data)
	if err != nil {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: registry %s index %s: %w", name, expected, err)
	}
	if err := publishObject(s.snapshotPath(name, expected), verify, func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "index.json"), data, 0o644)
	}); err != nil {
		return nil, err
	}
	if current {
		if err := writeReference(filepath.Join(s.cache, "current", name+".ref"), []byte(expected+"\n")); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}

// parseSnapshot 解析传统完整索引，严格核对摘要、格式、仓库名和版本集合。
// 要求 Ed25519 签名的仓库不接受这种无签名格式。
// parseSnapshot parses a legacy full index and strictly verifies its digest, format, registry name, and versions.
// Registries requiring Ed25519 signatures reject this unsigned format.
func (s *Store) parseSnapshot(name, expected string, data []byte) (*Snapshot, error) {
	if s.config.TrustFor(name).Required {
		return nil, fmt.Errorf("required Ed25519 signatures are unavailable in the legacy index for %q", name)
	}
	if digest := digestBytes(data); digest != expected {
		return nil, fmt.Errorf("index SHA-256 mismatch for %s: expected %s, got %s", name, expected, digest)
	}
	var raw indexDocument
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF || raw.Format != 1 || raw.Name != name || raw.Versions == nil {
		return nil, fmt.Errorf("unexpected index format or registry name for %q", name)
	}
	versions, err := parseIndexVersions(name, "", raw.Versions, false)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Name: name, SHA256: expected, store: s, versions: versions}, nil
}

// id 将仓库、包名、版本和修订号组合成撤销检查与错误消息共用的标识。
// id formats registry, package name, version, and revision into the canonical identifier used by revocation checks and errors.
func (v Version) id(registry string) string {
	return fmt.Sprintf("%s/%s@%s#%d", registry, v.Name, v.Version, v.Revision)
}

// missing 在离线对象缺失的诊断中列明需要该对象的调用方、可选摘要和已检查的位置。
// missing builds an offline-object-missing error listing the owner, optional digest, and locations checked.
func (s *Store) missing(owner, kind, digest string) error {
	if digest != "" {
		kind += " SHA-256 " + digest
	}
	if s.local == "" {
		return fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires %s; checked %s", owner, kind, s.cache)
	}
	return fmt.Errorf("OFFLINE_OBJECT_MISSING: %s requires %s; checked %s and %s", owner, kind, s.local, s.cache)
}

// Versions 在锁内复制已加载的版本切片，避免调用方排序或修改结果时影响共享快照。
// Versions returns a copy of loaded versions under versionsMu so caller sorting or mutation cannot affect the shared snapshot.
func (s *Snapshot) Versions(name string) []Version {
	s.versionsMu.Lock()
	defer s.versionsMu.Unlock()
	return append([]Version(nil), s.versions[name]...)
}

// Recipe 核对撤销策略、快照成员身份和签名要求，再读取或导入配方树。
// 只有内容与索引一致时才返回可用于构建的配方。
// Recipe checks revocation policy, snapshot membership, and signatures before loading or importing the recipe tree,
// returning a build-ready Recipe only when contents match the index.
func (s *Snapshot) Recipe(version Version) (*Recipe, error) {
	id := version.id(s.Name)
	if s.store != nil {
		if err := s.store.revocations.Check(id); err != nil {
			return nil, err
		}
	}
	found := false
	// 比较完整版本记录，防止调用方保留包名和版本号却换掉摘要、修订号或证明。
	// Compare the entire Version struct so callers cannot swap digests, revision, or proofs while keeping name and version.
	for _, candidate := range s.Versions(version.Name) {
		if candidate == version {
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: %s does not match snapshot %s", id, s.SHA256)
	}
	if err := s.verifyPortSignature(version); err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	var port *model.Manifest
	var overlay tree
	var overlaySHA256 string
	verify := func(dir string) error {
		var err error
		port, overlay, overlaySHA256, err = readPortTree(dir, version)
		return err
	}
	dest := filepath.Join(s.store.cache, "ports", version.PortTreeSHA256)
	exists, err := verifyObject(dest, verify)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", id, err)
	}
	if !exists {
		err := publishWithCleanupContext(s.store.ctx, dest, verify, func(stage string) error {
			return s.importPort(version, stage)
		}, platform.RemoveAll)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
	}
	// 保留源码地址和预编译条件的独立副本，避免公开清单后续被修改时影响已核实的取件参数。
	// Clone source URLs and prebuilt artifact conditions so mutating the exposed manifest cannot alter verified fetch inputs.
	fileURLs := make(map[string][]string, len(port.Source.Files))
	for _, file := range port.Source.Files {
		fileURLs[file.SHA256] = append(fileURLs[file.SHA256], file.URLs...)
	}
	artifacts := slices.Clone(port.Artifacts)
	for i := range artifacts {
		artifacts[i].When = maps.Clone(artifacts[i].When)
		artifacts[i].URLs = slices.Clone(artifacts[i].URLs)
	}
	return &Recipe{Port: port, Version: version, snapshot: s, version: version,
		strip: port.Source.StripComponents, includeFiles: slices.Clone(port.Source.IncludeFiles), sourceFiles: sourceFileReferences(port.Source),
		sourceURLs: slices.Clone(port.Source.URLs), sourceFileURLs: fileURLs, artifacts: artifacts,
		patches: slices.Clone(port.Source.Patches), patchedTree: port.Source.PatchedTreeSHA256,
		overlay: overlay, overlaySHA256: overlaySHA256}, nil
}

// readPort 在完整配方树检查通过后只返回清单，供无需覆盖层数据的流程使用。
// readPort returns only the manifest after full recipe tree verification for callers that do not need overlay data.
func readPort(dir string, version Version) (*model.Manifest, error) {
	port, _, _, err := readPortTree(dir, version)
	return port, err
}

// readPortTree 扫描配方树的同时保留 port.toml 原始内容，先验证整树摘要再解析清单，
// 最后核对包身份、源信息和覆盖层。
// readPortTree scans the recipe tree while capturing raw port.toml bytes, verifies the tree digest before parsing,
// and validates package identity, source metadata, and overlay contents.
func readPortTree(dir string, version Version) (*model.Manifest, tree, string, error) {
	const manifestName = "port.toml"
	var data []byte
	entries, err := scanTreeReading(dir, false, false, manifestName, &data)
	if err != nil {
		return nil, nil, "", err
	}
	if actual := treeDigest(entries); actual != version.PortTreeSHA256 {
		return nil, nil, "", fmt.Errorf("recipe tree SHA-256 mismatch: expected %s, got %s", version.PortTreeSHA256, actual)
	}
	if entries[manifestName].Kind != fileEntry {
		return nil, nil, "", fmt.Errorf("recipe has no regular %s", manifestName)
	}
	port, err := model.ParsePort(data)
	if err != nil {
		return nil, nil, "", err
	}
	// 历史索引缺省为归档来源。只含预编译产物的配方则可省略源码段，需要按其驱动归一化后再比较。
	// Legacy indexes default empty SourceKind to "archive"; prebuilt-only recipes may omit [source] and are normalized before comparison.
	kind := version.SourceKind
	if kind == "" {
		kind = "archive"
	}
	if kind == PrebuiltSourceKind && port.Build.Driver == "prebuilt" && port.Source.Kind == "" {
		kind = ""
	}
	if port.Port.Name != version.Name || port.Port.Version != version.Version || port.Port.Revision != version.Revision ||
		port.Source.Kind != kind || port.Source.SHA256 != version.ArchiveSHA256 || port.Source.TreeSHA256 != version.SourceTreeSHA256 {
		return nil, nil, "", fmt.Errorf("recipe identity or source digests differ from the index")
	}
	if kind == "files" {
		if actual := sourceFileTreeDigest(port.Source.Files); actual != version.SourceTreeSHA256 {
			return nil, nil, "", fmt.Errorf("source.files tree SHA-256 mismatch: expected %s, got %s", version.SourceTreeSHA256, actual)
		}
	}
	overlay, overlaySHA256, err := recipeOverlay(entries, port.Source.PatchedTreeSHA256, len(port.Source.Patches))
	return port, overlay, overlaySHA256, err
}

// Materialize 重新确认配方所属快照并取得可用源码路径。
// 需要维持 Windows 句柄到构建结束时应使用 MaterializeForBuild。
// Materialize re-verifies snapshot ownership and returns a usable source path.
// Use MaterializeForBuild when Windows handles must remain pinned until build completion.
func (s *Snapshot) Materialize(recipe *Recipe) (string, error) {
	return s.MaterializeForBuild(recipe, nil)
}

// MaterializeForBuild 检查配方和快照绑定并重新读取已验证配方。
// hold 可登记 Windows 句柄释放函数，避免源码在构建使用期间被删除。
// MaterializeForBuild checks recipe-to-snapshot binding and reloads the verified recipe.
// hold registers a Windows handle closer to keep source files pinned against deletion during the build.
func (s *Snapshot) MaterializeForBuild(recipe *Recipe, hold func(func() error)) (string, error) {
	if recipe == nil || recipe.snapshot != s || recipe.version != recipe.Version {
		return "", fmt.Errorf("recipe does not belong to registry snapshot %s", s.SHA256)
	}
	verified, err := s.Recipe(recipe.version)
	if err != nil {
		return "", err
	}
	return s.MaterializeResolved(verified, hold)
}

// MaterializeResolved 复用本次解析中已认证的配方，不附加项目级补丁。
// 每次新命令都应重新打开仓库并读取配方。
// MaterializeResolved reuses a recipe verified during the current invocation without applying project-level patches.
// Each new command should reopen the store and reload recipes.
func (s *Snapshot) MaterializeResolved(recipe *Recipe, hold func(func() error)) (string, error) {
	dir, _, err := s.MaterializePatched(recipe, "", nil, "", hold)
	return dir, err
}

// materializeBase 取得未应用补丁或覆盖层的基础源码，按预期源码树摘要复用缓存，
// 缺失时才在暂存区展开。
// materializeBase fetches and caches unpatched base sources by SourceTreeSHA256, extracting into staging only on cache miss.
func (s *Snapshot) materializeBase(recipe *Recipe, hold func(func() error)) (string, error) {
	version := recipe.version
	id := version.id(s.Name)
	inputs, err := s.sourceInputs(recipe)
	if err != nil {
		return "", fmt.Errorf("%s: %w", id, err)
	}
	return s.store.cacheSource(id, version.SourceTreeSHA256, hold, func(stage string) error {
		return inputs.materialize(context.Background(), stage, recipe.strip, recipe.includeFiles, version.ArchiveSHA256, version.SourceTreeSHA256)
	})
}

// sourceInputs 根据配方选择单个归档或逐文件来源。同一摘要只获取一次，
// 多个路径仍保留各自的文件引用。
// sourceInputs selects either a single archive or per-file inputs for a recipe, fetching each unique digest once
// while keeping separate references for distinct destination paths.
func (s *Snapshot) sourceInputs(recipe *Recipe) (sourceInputs, error) {
	id := recipe.version.id(s.Name)
	if recipe.version.SourceKind != "files" {
		archive, err := s.store.sourceObjectFrom(s.Name, id, recipe.version.ArchiveSHA256, false, recipe.sourceURLs)
		return sourceInputs{archive: archive, plainTar: recipe.plainTar}, err
	}
	var inputs sourceInputs
	objects := make(map[string]string)
	for _, file := range recipe.sourceFiles {
		blob, exists := objects[file.SHA256]
		if !exists {
			var err error
			blob, err = s.store.sourceObjectFrom(s.Name, id+" source file "+file.Path, file.SHA256, true, recipe.sourceFileURLs[file.SHA256])
			if err != nil {
				return sourceInputs{}, err
			}
			objects[file.SHA256] = blob
		}
		inputs.files = append(inputs.files, sourceFileInput{SourceFileReference: file, root: filepath.Dir(blob), name: filepath.Base(blob)})
	}
	return inputs, nil
}

// cacheSource 将验证过的源码放入按只读布局版本划分的缓存。
// cacheSource stores verified source trees under read-only layout-versioned cache directories.
func (s *Store) cacheSource(id, digest string, hold func(func() error), populate func(string) error) (string, error) {
	// 早期缓存可能仍包含可写条目。根据已核实的源对象另建只读副本，不直接修改旧对象。
	// Older caches may contain writable entries; populate a new sealed read-only copy instead of mutating legacy objects in place.
	return s.cacheVerifiedTree(id, digest, s.sourcePaths(digest), hold, populate)
}

// cacheVerifiedTree 依次检查兼容的缓存位置。均未命中时在首选位置暂存、封存并发布，
// 只将验证通过的目录及其保护句柄交给调用方。
// cacheVerifiedTree checks compatible cache paths in priority order; on miss it stages, seals, and publishes at the preferred path,
// handing only verified directories and optional pinning handles to the caller.
func (s *Store) cacheVerifiedTree(id, digest string, paths []string, hold func(func() error), populate func(string) error) (string, error) {
	dest := paths[0]
	var pins *sourcePins
	if hold != nil && runtime.GOOS == "windows" {
		pins = new(sourcePins)
	}
	retained := false
	defer func() {
		if !retained {
			_ = pins.close()
		}
	}()
	// 只有成功返回源码路径时才把关闭责任交给构建流程，失败路径由上面的延迟清理处理。
	// Transfer pin-closing responsibility to the build only on success; error paths clean up via the defer above.
	verifiedPath := func(dir string) string {
		if pins != nil {
			hold(pins.close)
			retained = true
		}
		return filepath.Join(dir, "tree")
	}
	// 按优先级检查各兼容封存目录；命中后仍完整校验树摘要（并在 Windows 上同时固定句柄）。
	// Check compatible sealed paths in order; hits are still fully verified (and pinned on Windows).
	verify := func(dir string) error { return verifyPinnedSource(dir, digest, pins) }
	for _, cached := range paths {
		if exists, err := verifyObject(cached, verify); exists || err != nil {
			if err != nil {
				return "", fmt.Errorf("%s: %w", id, err)
			}
			return verifiedPath(cached), nil
		}
	}
	// 发布前暂存目录仍需重命名，不能提前持有禁止共享删除的固定句柄，因此非 dest 路径只做无句柄核验。
	// Staging directories must remain renameable before publication, so verify non-dest paths without pinning handles.
	verifyPublication := func(dir string) error {
		if dir == dest {
			return verify(dir)
		}
		return verifySource(dir, digest)
	}
	if err := publishWithCleanupContext(s.ctx, dest, verifyPublication, func(stage string) error {
		if err := populate(stage); err != nil {
			return err
		}
		return sealSource(stage)
	}, removeSourceObject); err != nil {
		return "", fmt.Errorf("%s: %w", id, err)
	}
	if pins != nil && len(pins.files) == 0 {
		// 暂存目录在发布前必须允许重命名。发布后重新打开并禁止共享删除，再把最终路径交给编译器。
		// Reopen and pin with delete-sharing disabled after rename before handing the final path to the compiler.
		if err := verify(dest); err != nil {
			return "", fmt.Errorf("ARTIFACT_UNTRUSTED: %s: %w", id, err)
		}
	}
	return verifiedPath(dest), nil
}

// sourcePath 按宿主和封存布局版本选择新源码对象的写入路径，避免混用不同平台的权限约定。
// sourcePath picks the write path for new source objects keyed by host OS and sealing layout version.
func (s *Store) sourcePath(digest string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(s.cache, "sources", "windows-readonly-v2", digest)
	}
	return filepath.Join(s.cache, "sources", runtime.GOOS+"-readonly-v1", digest)
}

// sourcePaths 按优先级列出可读的封存布局。Windows 还可检查旧版只读目录，
// 新增对象始终写入首项。
// sourcePaths lists readable sealed layout paths in priority order; Windows also checks v1 while always writing new objects to v2.
func (s *Store) sourcePaths(digest string) []string {
	paths := []string{s.sourcePath(digest)}
	if runtime.GOOS == "windows" {
		paths = append(paths, filepath.Join(s.cache, "sources", "windows-readonly-v1", digest))
	}
	return paths
}

// RemoveSource 按摘要移除当前宿主兼容的封存源码对象。调用方应先独占缓存并确认已没有引用。
// RemoveSource removes sealed source objects compatible with the current host by digest; callers must hold an exclusive cache lock and verify zero references.
func (s *Store) RemoveSource(digest string) error {
	if !validDigest(digest) {
		return fmt.Errorf("invalid source tree SHA-256 %q", digest)
	}
	if err := requireSourceDirectory(filepath.Join(s.cache, "sources")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, dir := range s.sourcePaths(digest) {
		if err := requireSourceDirectory(filepath.Dir(dir)); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := removeSourceObject(dir); err != nil {
			return err
		}
	}
	return nil
}

// archive 以归档模式查找源码对象，允许离线镜像中的常见压缩格式后缀。
// archive looks up a source object in archive mode, permitting known compression suffixes in offline mirrors.
func (s *Store) archive(owner, digest string) (string, error) {
	return s.sourceObject(owner, digest, false)
}

// sourceObject 在没有指定仓库或上游候选地址时，按摘要取得归档或原始文件对象。
// sourceObject fetches an archive or raw file object by digest when no registry or upstream URLs are specified.
func (s *Store) sourceObject(owner, digest string, raw bool) (string, error) {
	return s.sourceObjectFrom("", owner, digest, raw, nil)
}

// sourceObjectFrom 按摘要复核缓存字节，缺失时再尝试本地镜像或策略允许的上游来源。
// 原始文件和源码归档共享存储布局，但使用不同的大小上限与候选名称。
// sourceObjectFrom verifies cached bytes by digest and falls back to local mirror or policy-permitted remote sources on miss.
// Raw files and archives share the storage layout with different size limits and candidate names.
func (s *Store) sourceObjectFrom(registry, owner, digest string, raw bool, upstream []string) (string, error) {
	if !validDigest(digest) {
		return "", fmt.Errorf("ARTIFACT_UNTRUSTED: invalid source SHA-256 %q", digest)
	}
	// raw=true 表示逐文件来源，只接受无后缀路径并套用单文件上限；归档模式同时探测已知压缩后缀。
	// raw=true indicates a per-file source (no suffixes, file size cap); archive mode also probes known compression suffixes.
	kind := "source archive"
	suffixes := append([]string{""}, sourceArchiveSuffixes...)
	if raw {
		kind = "source file"
		suffixes = []string{""}
	}
	dest := filepath.Join(s.cache, "archives", digest)
	verify := func(dir string) error {
		file, err := openRegular(dir, "archive")
		if err != nil {
			return err
		}
		defer file.Close()
		actual, _, err := hashSourceObject(file, raw)
		if err != nil {
			return err
		}
		if actual != digest {
			return fmt.Errorf("%s SHA-256 mismatch: expected %s, got %s", kind, digest, actual)
		}
		return nil
	}
	if exists, err := verifyObject(dest, verify); exists || err != nil {
		return filepath.Join(dest, "archive"), err
	}
	maxBytes := int64(maxSourceArchiveInput)
	if raw {
		maxBytes = maxSourceArchiveFile
	}
	localPaths := make([]string, 0, len(suffixes)+1)
	for _, ext := range suffixes {
		localPaths = append(localPaths, filepath.Join("archives", digest+ext))
	}
	remotePath := sparseArchivePath(digest)
	localPaths = append(localPaths, remotePath)
	err := publishWithCleanupContext(s.ctx, dest, verify, func(stage string) error {
		return s.fetchBlob(registry, "archives", owner, kind, digest, remotePath, localPaths, upstream, maxBytes, raw, filepath.Join(stage, "archive"))
	}, platform.RemoveAll)
	return filepath.Join(dest, "archive"), err
}
