// pack_publish.go 实现稀疏格式仓库的发布流程，包括镜像目录租约锁定、新建镜像原子切换、
// 配置签名策略核验、单包索引增量更新及失败回滚逻辑。
// pack_publish.go implements sparse-format registry publishing, including mirror directory lease locking,
// atomic new-mirror switching, config signing policy verification, incremental per-package index updates,
// and rollback on failure.

package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"kaede/internal/platform"
)

// sparseConfigName 从普通配置或签名信封负载提取仓库名，
// 供格式冲突检查和后续选择验签主体使用。此步骤本身不验证签名。
// sparseConfigName extracts the registry name from a plain config or a signed envelope payload
// for format-conflict checks and subsequent verification-subject selection; it does not verify signatures itself.
func sparseConfigName(body []byte) (string, error) {
	// 复用结构体先解析外层字段；若存在 payload，则说明是签名信封，需清零外层 Name 后再解析内层负载。
	// Reuse the struct to parse outer fields first; if payload is present it is a signed envelope,
	// so clear the outer Name before decoding the inner payload.
	var identity struct {
		// 仓库逻辑名称。 / Logical registry name.
		Name string `json:"name"`
		// 签名信封中的原始配置负载字节（未签名配置为空）。 / Raw config payload bytes in a signed envelope (nil when unsigned).
		Payload []byte `json:"payload"`
	}
	if err := json.Unmarshal(body, &identity); err != nil {
		return "", err
	}
	if identity.Payload != nil {
		payload := identity.Payload
		identity.Name = ""
		if err := json.Unmarshal(payload, &identity); err != nil {
			return "", err
		}
	}
	if !isRegistryName(identity.Name) {
		return "", fmt.Errorf("invalid registry identity")
	}
	return identity.Name, nil
}

// rejectConflictingSparsePublication 防止给已采用稀疏索引的同名仓库再写传统完整索引，
// 避免两种格式对当前版本给出不同结果。
// rejectConflictingSparsePublication prevents writing a legacy full index into a directory that already hosts
// a sparse-format registry with the same name, avoiding divergent views of current versions.
func rejectConflictingSparsePublication(mirror, name string) error {
	body, err := readMetadataFile(mirror, "config.json", signedSize(maxSparseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	registry, err := sparseConfigName(body)
	if err != nil {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	if registry == name {
		return fmt.Errorf("USAGE: registry %q already uses the sparse format; use kaede registry pack", name)
	}
	return nil
}

// publish 为已有镜像锁定目录本身，为新镜像锁定其父目录。
// 核对实际路径后再决定原地追加还是整体发布。
// publish locks the mirror directory itself when it already exists, or its parent directory for a new mirror.
// After verifying the canonical path, it chooses between in-place append and full atomic publication.
func (p *sparsePack) publish(ctx context.Context, mirror, work string) (_ PackPublication, resultErr error) {
	parent := filepath.Dir(mirror)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return PackPublication{}, err
	}
	if current, err := platform.CanonicalPath(parent); err != nil || !sameOfflinePath(parent, current) {
		return PackPublication{}, fmt.Errorf("ARTIFACT_UNTRUSTED: registry output parent changed")
	}
	info, err := os.Lstat(mirror)
	newMirror := errors.Is(err, fs.ErrNotExist)
	if err != nil && !newMirror {
		return PackPublication{}, err
	}
	// 若仓库本身尚不存在则锁定父目录以序列化首次发布，否则直接锁定目标镜像目录。
	// If the registry directory does not exist yet, lock its parent to serialize the initial publish;
	// otherwise lock the target mirror directory directly.
	lockDir := mirror
	if newMirror {
		lockDir = parent
	} else if !info.IsDir() {
		return PackPublication{}, fmt.Errorf("ARTIFACT_UNTRUSTED: sparse registry output must be a regular directory")
	}
	release, acquired, err := platform.TryDirectoryLease(lockDir)
	if err != nil {
		return PackPublication{}, err
	}
	if !acquired {
		return PackPublication{}, fmt.Errorf("WORKSPACE_BUSY: another publisher is using %s", lockDir)
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	if newMirror {
		return p.publishNewMirror(ctx, parent, mirror, work)
	}
	root, err := openPublicationRoot(mirror, info)
	if err != nil {
		return PackPublication{}, err
	}
	defer root.Close()
	return p.publishInto(ctx, root, mirror, mirror, work)
}

// openPublicationRoot 取得受限目录根并与先前检查的目录身份比对，
// 避免等待租约时输出目录已经被替换。
// openPublicationRoot opens a confined directory root and compares its identity against the earlier Lstat info,
// ensuring the output directory was not replaced while waiting for the lease.
func openPublicationRoot(mirror string, info fs.FileInfo) (*os.Root, error) {
	root, err := os.OpenRoot(mirror)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: sparse registry output changed")
	}
	return root, nil
}

// publishNewMirror 在同一父目录下建立完整镜像，
// 确认写入成功且请求仍有效后一次性切换到目标路径。
// publishNewMirror builds a complete mirror inside a temporary sibling directory under the same parent
// and atomically switches it into the target path once all writes succeed and the context is still active.
func (p *sparsePack) publishNewMirror(ctx context.Context, parent, mirror, work string) (_ PackPublication, resultErr error) {
	if _, err := os.Lstat(mirror); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return PackPublication{}, err
		}
		return PackPublication{}, fmt.Errorf("WORKSPACE_BUSY: registry output appeared while opening %s", mirror)
	}
	staging, err := os.MkdirTemp(parent, ".kaede-pack-")
	if err != nil {
		return PackPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, platform.RemoveAll(staging)) }()
	if err := os.Chmod(staging, 0o755); err != nil {
		return PackPublication{}, err
	}
	root, err := os.OpenRoot(staging)
	if err != nil {
		return PackPublication{}, err
	}
	result, err := p.publishInto(ctx, root, staging, mirror, work)
	if err := errors.Join(err, root.Close()); err != nil {
		return PackPublication{}, err
	}
	if err := ctx.Err(); err != nil {
		return PackPublication{}, err
	}
	return result, platform.PublishNewDirectory(staging, mirror)
}

// readConfig 新建仓库时按发布者设置生成初始配置。向已有仓库追加时，
// 先核对名称、签名与当前密钥是否符合既有策略。
// readConfig generates the initial config from publisher settings when creating a new registry.
// When appending to an existing registry, it first verifies the name, signature, and current key against existing policy.
func (p *sparsePack) readConfig(path string) (sparseConfigDocument, []byte, error) {
	body, err := readMetadataFile(path, "config.json", signedSize(maxSparseConfig))
	if errors.Is(err, fs.ErrNotExist) {
		if p.name == "" {
			p.name = "local"
		}
		return sparseConfigDocument{Format: 1, Name: p.name, TrustedKeys: p.trusted, RequireSignature: p.key != nil}, nil, nil
	}
	if err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	name, err := sparseConfigName(body)
	if err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	if p.name != "" && p.name != name {
		return sparseConfigDocument{}, nil, fmt.Errorf("USAGE: output registry is named %q", name)
	}
	p.name = name
	subject := SignatureSubject{Kind: "config", Registry: name, Identity: "config.json"}
	payload, signed, err := VerifyEnvelope(subject, body, p.policy, maxSparseConfig)
	if err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	var config sparseConfigDocument
	if err := parseSparseConfig(payload, name, &config); err != nil {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse config: %w", err)
	}
	// 这里一次只使用一把发布密钥。既有签名配置必须认可该密钥且单把即可满足阈值，
	// 未签名配置不能自行声明受信密钥。
	// Only one signing key is used per publish here: an existing signed config must trust that key with a
	// threshold satisfied by a single signature, and an unsigned config must not declare trusted keys or a threshold.
	if signed && (config.TrustedKeys[p.keyID] != p.trusted[p.keyID] || config.SignatureThreshold > 1) ||
		!signed && (config.RequireSignature || config.TrustedKeys != nil || config.SignatureThreshold != 0) {
		return sparseConfigDocument{}, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing registry signing policy does not allow this publisher")
	}
	return config, body, nil
}

// publishInto 组装配方归档、版本索引和可选签名。先发布所有按摘要寻址的不可变对象及证明，
// 最后才切换可变索引与仓库配置。
// publishInto assembles the recipe archive, version index, and optional signatures.
// It publishes all immutable content-addressed objects and proofs first, then switches the mutable index and registry config.
func (p *sparsePack) publishInto(ctx context.Context, root *os.Root, destination, mirror, work string) (_ PackPublication, resultErr error) {
	config, existingConfig, err := p.readConfig(destination)
	if err != nil {
		return PackPublication{}, err
	}
	if _, err := root.Lstat(filepath.Join("registries", p.name, "index.json")); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return PackPublication{}, err
		}
		return PackPublication{}, fmt.Errorf("USAGE: registry %q already uses the legacy format; use kaede registry publish or choose a new sparse registry directory", p.name)
	}
	port, err := prepareAuthorPort(ctx, work, p.options.Directory, p.options.Source, p)
	if err != nil {
		return PackPublication{}, err
	}
	wire := filepath.Join(work, "sparse-port.tar.zst")
	if err := platform.AtomicWrite(wire, 0o644, func(output io.Writer) error {
		digest, err := packSparsePort(ctx, output, port.recipe, port.PortTreeSHA256)
		port.PortArchiveSHA256 = digest
		return err
	}); err != nil {
		return PackPublication{}, err
	}
	var proof []byte
	if p.key != nil {
		proof, err = SignPortMetadata(p.name, port.Version, p.key)
		if err != nil {
			return PackPublication{}, err
		}
		port.PortProofSHA256 = digestBytes(proof)
	}
	indexPath := sparseIndexPath(port.Name)
	previous, index, err := p.updateIndex(destination, indexPath, port.Version, port.summary)
	if err != nil {
		return PackPublication{}, err
	}
	// 只有新增包名时才改写根配置。已有包新增修订时沿用原配置字节及其证明摘要。
	// Only rewrite the root config when introducing a new package name; new revisions of existing packages
	// reuse the original config bytes and their signature proof digest.
	configBytes := existingConfig
	if !slices.Contains(config.Packages, port.Name) {
		config.Packages = append(config.Packages, port.Name)
		slices.Sort(config.Packages)
		configBytes, err = p.encodeMetadata("config", "config.json", config, maxSparseConfig)
		if err != nil {
			return PackPublication{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return PackPublication{}, err
	}
	// 先写入全部按摘要寻址的不可变对象（源码/预编译归档、配方包和签名证明），
	// 最后再切换可变单包索引与根配置，保证读者不会看到悬挂引用。
	// Write all immutable content-addressed objects (source/prebuilt archives, recipe archive, and signature proofs)
	// before switching the mutable per-package index and root config so readers never observe dangling references.
	stage := ".kaede-pack-" + rand.Text()
	if err := root.Mkdir(stage, 0o700); err != nil {
		return PackPublication{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.RemoveAll(stage)) }()
	for _, object := range port.objects {
		path := filepath.FromSlash(sparseArchivePath(object.digest))
		if err := publishSparseObject(ctx, root, destination, stage, object, path); err != nil {
			return PackPublication{}, err
		}
	}
	object := preparedSourceObject{path: wire, digest: port.PortArchiveSHA256}
	if err := publishSparseObject(ctx, root, destination, stage, object, filepath.FromSlash(sparsePortPath(port.PortTreeSHA256))); err != nil {
		return PackPublication{}, err
	}
	if p.key != nil {
		for _, data := range append([][]byte{configBytes, index, proof}, p.receiptProofs...) {
			path := filepath.FromSlash(SignatureProofPath(digestBytes(data)))
			if err := publishSparseProof(root, destination, stage, path, data); err != nil {
				return PackPublication{}, err
			}
		}
	}
	if err := publishSparseIndex(ctx, root, destination, stage, indexPath, previous, index, existingConfig, configBytes); err != nil {
		return PackPublication{}, err
	}
	return PackPublication{Publication: Publication{Registry: p.name, SnapshotSHA256: digestBytes(configBytes),
		Version: port.Version, PatchedTreeSHA256: port.patchedTree}, Path: mirror, IndexSHA256: digestBytes(index),
		SigningKey: p.keyID, Artifacts: port.artifacts}, nil
}

// publishSparseObject 为已核实的稀疏对象建立必要父目录，
// 再通过统一的镜像对象发布流程核验并落盘。
// publishSparseObject ensures required parent directories exist for a verified sparse object,
// then verifies and persists it via the shared mirror object publication flow.
func publishSparseObject(ctx context.Context, root *os.Root, destination, stage string, object preparedSourceObject, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureSparseParents(root, path); err != nil {
		return err
	}
	return publishMirrorObjectAt(root, destination, stage, object, path)
}

// ensureSparseParents 自顶向下逐级创建或验证目标父目录，
// 不能通过现有的非常规目录条目发布对象。
// ensureSparseParents recursively creates or validates target parent directories from top to bottom,
// refusing to publish through existing non-directory entries.
func ensureSparseParents(root *os.Root, path string) error {
	dir := filepath.Dir(path)
	if dir == "." {
		return nil
	}
	if err := ensureSparseParents(root, dir); err != nil {
		return err
	}
	return ensureMirrorDirectory(root, dir)
}

// publishSparseProof 内容完全一致的已有证明可以复用，冲突时拒绝覆盖。
// 缺失时先写暂存文件再移动到摘要路径。
// publishSparseProof reuses an existing proof whose bytes match exactly and refuses to overwrite conflicts.
// When missing, it stages the proof to a temporary file before renaming it to its digest path.
func publishSparseProof(root *os.Root, destination, stage, path string, body []byte) error {
	if err := ensureSparseParents(root, path); err != nil {
		return err
	}
	previous, err := readMetadataFile(destination, filepath.ToSlash(path), int64(len(body)))
	if err == nil {
		if !bytes.Equal(previous, body) {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: existing signature proof SHA-256 mismatch")
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: existing signature proof: %w", err)
	}
	pending := filepath.Join(stage, "proof")
	if err := stageMirrorFile(root, pending, bytes.NewReader(body), 0o644); err != nil {
		return err
	}
	return renameMirrorPath(root, pending, path)
}

// encodeMetadata 以统一缩进和结尾换行编码文档，限制签名前的原文大小。
// 配置了私钥时用指定业务身份封装签名。
// encodeMetadata encodes a document with consistent indentation and trailing newline while enforcing the pre-signing size limit.
// When a private key is configured, it wraps the payload in a signature envelope bound to the given subject.
func (p *sparsePack) encodeMetadata(kind, identity string, doc any, maxBytes int64) ([]byte, error) {
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	body = append(body, '\n')
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("sparse %s exceeds %d bytes", kind, maxBytes)
	}
	if p.key != nil {
		return SignEnvelope(SignatureSubject{Kind: kind, Registry: p.name, Identity: identity}, body, p.key)
	}
	return body, nil
}

// readIndex 验证已有单包索引的签名、格式、包名、版本集合和摘要信息，
// 同时保留原始字节供后续比较或回滚。
// readIndex verifies the signature, format, package name, version set, and summaries of an existing per-package index,
// while retaining the raw bytes for later comparison or rollback.
func (p *sparsePack) readIndex(destination, path, name string) (sparseIndexDocument, []byte, error) {
	index := sparseIndexDocument{Format: 1, Name: name}
	previous, err := readMetadataFile(destination, path, signedSize(maxSparseIndex))
	if err != nil {
		return index, nil, err
	}
	subject := SignatureSubject{Kind: "index", Registry: p.name, Identity: name}
	payload, _, err := VerifyEnvelope(subject, previous, p.policy, maxSparseIndex)
	if err == nil {
		err = decodeRegistryJSON(payload, &index)
	}
	if err == nil && (index.Format != 1 || index.Name != name || index.Versions == nil) {
		err = errors.New("invalid package name, format or versions")
	}
	if err == nil {
		_, err = parseIndexVersions(p.name, name, index.Versions, true)
	}
	if err == nil {
		err = validateCatalogSummaries(index.Versions, index.Summaries)
	}
	if err != nil {
		return index, nil, fmt.Errorf("ARTIFACT_UNTRUSTED: existing sparse index %q: %w", name, err)
	}
	return index, previous, nil
}

// updateIndex 相同修订重复发布时要求内容一致，并保留已有的撤回状态。
// 新修订追加后重新检查、排序和编码索引。
// updateIndex requires identical content when republishing an existing revision and preserves its yanked state.
// After appending a new revision, it revalidates, sorts, and re-encodes the index.
func (p *sparsePack) updateIndex(destination, path string, version Version, summary CatalogSummary) ([]byte, []byte, error) {
	index, previous, err := p.readIndex(destination, path, version.Name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	for _, prior := range index.Versions {
		if prior.Version != version.Version || prior.Revision != version.Revision {
			continue
		}
		// 忽略 Yanked 状态比对内容身份：既防止覆盖已撤回修订的内容，也在重复发布同一修订时保留既有撤回标记。
		// Ignore Yanked when comparing content identity: this prevents overwriting a yanked revision's content
		// while preserving the existing yanked flag on idempotent republishes.
		prior.Yanked = false
		if prior != version {
			return nil, nil, fmt.Errorf("VERSION_CONFLICT: %s has other content; choose a new revision", version.id(p.name))
		}
		return previous, previous, nil
	}
	index.Versions = append(index.Versions, version)
	if index.Summaries == nil {
		index.Summaries = make(map[string]CatalogSummary)
	}
	index.Summaries[summaryVersionKey(version)] = summary
	if _, err := parseIndexVersions(p.name, version.Name, index.Versions, true); err != nil {
		return nil, nil, err
	}
	if err := validateCatalogSummaries(index.Versions, index.Summaries); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(index.Versions, compareVersions)
	body, err := p.encodeMetadata("index", version.Name, index, maxSparseIndex)
	return previous, body, err
}

// publishSparseIndex 只暂存发生变化的元数据，先发布包索引再发布引用它的根配置。
// 切换失败时结合磁盘实际可见内容决定是否恢复旧索引。
// publishSparseIndex stages only metadata that changed, publishing the package index before the root config that references it.
// On failure, it inspects what is actually visible on disk to decide whether to restore the previous index.
func publishSparseIndex(ctx context.Context, root *os.Root, destination, stage, indexPath string, previous, index, oldConfig, config []byte) error {
	indexPath = filepath.FromSlash(indexPath)
	updateIndex, updateConfig := !bytes.Equal(previous, index), !bytes.Equal(oldConfig, config)
	indexPending, configPending := filepath.Join(stage, "index.json"), filepath.Join(stage, "config.json")
	if updateIndex {
		if err := ensureSparseParents(root, indexPath); err != nil {
			return err
		}
		if err := stageMirrorFile(root, indexPending, bytes.NewReader(index), 0o644); err != nil {
			return err
		}
	}
	if updateConfig {
		if err := stageMirrorFile(root, configPending, bytes.NewReader(config), 0o644); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if updateIndex {
		if err := renameMirrorPath(root, indexPending, indexPath); err != nil {
			// 若配置也需要更新且新索引实际上已可见（例如目录 sync 失败），回滚索引以免留下未被配置引用的孤立更新。
			// If the config also needs updating and the new index is already visible (e.g. after a directory sync error),
			// roll back the index so no orphaned update is left unreferenced by the config.
			if updateConfig {
				if visible, readErr := readMetadataFile(destination, filepath.ToSlash(indexPath), signedSize(maxSparseIndex)); readErr == nil && bytes.Equal(visible, index) {
					err = errors.Join(err, restoreSparseIndex(root, indexPending, indexPath, previous))
				}
			}
			return err
		}
	}
	if !updateConfig {
		return nil
	}
	err := renameMirrorPath(root, configPending, "config.json")
	if err == nil || !updateIndex {
		return err
	}
	// 同步错误可能发生在新配置已可见之后。若它已经引用新索引，就要保留这份索引，
	// 否则恢复旧版本。
	// A sync error may happen after the new config is already visible; keep the new index if the config
	// already references it, otherwise restore the previous index.
	if visible, readErr := readMetadataFile(destination, "config.json", signedSize(maxSparseConfig)); readErr == nil && bytes.Equal(visible, config) {
		return err
	}
	return errors.Join(err, restoreSparseIndex(root, indexPending, indexPath, previous))
}

// restoreSparseIndex 回滚本次单包索引切换。原先不存在时移除新增文件，
// 否则重新暂存并发布旧字节。
// restoreSparseIndex rolls back a per-package index swap: removes the newly added file when none existed before,
// or re-stages and renames the previous bytes back into place.
func restoreSparseIndex(root *os.Root, pending, path string, previous []byte) error {
	if previous == nil {
		return errors.Join(root.Remove(path), syncMirrorDirectory(root, filepath.Dir(path)))
	}
	if err := stageMirrorFile(root, pending, bytes.NewReader(previous), 0o644); err != nil {
		return err
	}
	return renameMirrorPath(root, pending, path)
}
