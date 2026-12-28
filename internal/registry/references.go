// references.go 实现锁文件缓存对象引用的轻量解析、校验与工作区引用登记，
// 供缓存垃圾回收阶段识别仍在使用的快照、归档、配方、证明和 SDK 前缀。
// references.go implements lightweight lockfile reference parsing, validation, and workspace reference registration
// so cache garbage collection can identify snapshots, archives, recipes, proofs, and SDK prefixes still in use.

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/platform"
	"github.com/pelletier/go-toml/v2"
)

// workspaceRecords 保存按工作区绝对路径摘要命名的引用记录，
// 供缓存回收时定位需要复查的锁文件。
// workspaceRecords is the cache subdirectory storing reference records named by workspace absolute-path digest,
// used by cache garbage collection to locate lockfiles that must be rechecked.
const workspaceRecords = "workspace-refs"

// workspaceRecord 按工作区登记已验证的锁引用、待发布的候选引用和导入镜像所含的快照。
// 回收时再与磁盘上的锁核对。
// workspaceRecord records a workspace's verified lock references, pending candidate references, and snapshots
// associated with imported mirrors; garbage collection reconciles these against the lockfile on disk.
type workspaceRecord struct {
	// 工作区规范绝对路径，用于与文件名摘要核对。 / Canonical absolute workspace path verified against the record filename digest.
	Workspace string `json:"workspace"`
	// 上次已核实的磁盘锁所引用的缓存对象键。 / Cache object keys referenced by the last verified on-disk lockfile.
	Lock []string `json:"lock,omitempty"`
	// 尚未落盘发布的候选锁引用，防止写入期间被回收。 / Candidate lock references not yet published to disk, pinned during write.
	Pending []string `json:"pending,omitempty"`
	// 导入镜像摘要 -> 该镜像关联的快照/稀疏仓库引用键。 / Imported mirror digest mapped to associated snapshot or sparse registry keys.
	Mirrors map[string][]string `json:"mirrors,omitempty"`
}

// LockReferences 只解码锁文件中定位缓存对象所需的字段，
// 使仓库层无需依赖完整的依赖解析模型。
// LockReferences decodes only the lockfile fields needed to locate cache objects,
// keeping the registry layer decoupled from the full resolution model.
type LockReferences struct {
	// 锁文件格式版本号。 / Lockfile format version number.
	Format int `toml:"format"`
	// 参与解析的清单输入摘要。 / Digest of the manifest inputs used for resolution.
	ManifestSHA256 string `toml:"manifest-sha256"`
	// 锁定的仓库快照或稀疏仓库引用列表。 / Locked registry snapshot or sparse registry references.
	Registries []LockRegistryReference `toml:"registry"`
	// 锁定的包输入、配方、产物与证据引用列表。 / Locked package input, recipe, artifact, and proof references.
	Packages []LockPackageReference `toml:"package"`
	// 锁定的依赖解列表，用于提取内联 SDK 前缀边。 / Locked dependency solutions scanned for inline SDK prefix edges.
	Solutions []LockSolutionReference `toml:"solution"`
}

// LockSolutionReference 提取一个解中的内联依赖边，用于查找没有单独包记录的 SDK 前缀。
// LockSolutionReference extracts inline dependency edges from a solution to find SDK prefixes without standalone package entries.
type LockSolutionReference struct {
	// 解中存储的依赖边列表。 / List of dependency edges stored in the solution.
	Edges []LockEdgeReference `toml:"edge"`
}

// LockEdgeReference 保留边的目标身份，其中可能带有宿主标记和 SDK 内容摘要。
// LockEdgeReference retains an edge's target identity, which may carry a host prefix and an SDK content digest.
type LockEdgeReference struct {
	// 目标节点标识字符串。 / Target node identifier string.
	To string `toml:"to"`
}

// LockRegistryReference 记录仓库快照的身份与签名状态，
// 决定保留历史快照、稀疏镜像关联及签名证据的范围。
// LockRegistryReference records a registry snapshot's identity and signing state,
// determining which historical snapshots, sparse mirror links, and signature proofs to retain.
type LockRegistryReference struct {
	// 仓库逻辑名称。 / Logical registry name.
	Name string `toml:"name"`
	// 快照或稀疏根配置的 SHA-256 摘要。 / SHA-256 digest of the snapshot or sparse root config.
	SHA256 string `toml:"snapshot-sha256"`
	// 仓库布局类型，空值表示传统历史快照，"sparse" 表示稀疏仓库。 / Registry layout kind: empty for legacy snapshot, "sparse" for sparse registry.
	Kind string `toml:"kind,omitempty"`
	// 是否携带需要保留的签名证据。 / Whether signature proof objects must be retained.
	Signed bool `toml:"signed,omitempty"`
}

// LockPackageReference 汇集单个锁定包的输入、配方、产物与证据摘要。
// 原始源码树和打过补丁的有效源码树可以同时存在。
// LockPackageReference collects input, recipe, artifact, and proof digests for a single locked package.
// Both the raw source tree and the patched effective source tree may be present simultaneously.
type LockPackageReference struct {
	// 包来源种类（如 "direct" 表示直接依赖）。 / Package kind (e.g., "direct" for direct dependencies).
	Kind string `toml:"kind,omitempty"`
	// 源码形态（例如纯预编译 PrebuiltSourceKind）。 / Source kind (e.g., PrebuiltSourceKind for prebuilt-only packages).
	SourceKind string `toml:"source-kind,omitempty"`
	// 锁定的预编译 SDK 产物指纹列表。 / Locked prebuilt SDK artifact pins.
	Artifacts []ArtifactReference `toml:"artifacts,omitempty"`
	// 单归档源码的 SHA-256 摘要。 / SHA-256 digest of a single-archive source input.
	Archive string `toml:"archive-sha256,omitempty"`
	// 逐文件源码输入清单（与 Archive 互斥）。 / Per-file source input list (mutually exclusive with Archive).
	SourceFiles []SourceFileReference `toml:"source-files,omitempty"`
	// 配方目录树 SHA-256 摘要。 / Recipe directory tree SHA-256 digest.
	Port string `toml:"port-tree-sha256"`
	// 稀疏格式配方归档 SHA-256 摘要。 / Sparse recipe archive SHA-256 digest.
	PortArchiveSHA256 string `toml:"port-archive-sha256,omitempty"`
	// 直接依赖内嵌清单的 SHA-256 摘要。 / SHA-256 digest of an embedded manifest for direct dependencies.
	EmbeddedManifestSHA256 string `toml:"embedded-manifest-sha256,omitempty"`
	// 包索引签名证明 SHA-256 摘要。 / Index signature proof SHA-256 digest.
	IndexProofSHA256 string `toml:"index-proof-sha256,omitempty"`
	// 配方元数据签名证明 SHA-256 摘要。 / Port metadata signature proof SHA-256 digest.
	PortProofSHA256 string `toml:"port-proof-sha256,omitempty"`
	// 未打补丁的基础源码树 SHA-256 摘要。 / Unpatched base source tree SHA-256 digest.
	Source string `toml:"source-tree-sha256"`
	// 应用配方覆盖与补丁后的有效源码树 SHA-256 摘要。 / Effective source tree SHA-256 digest after overlays and patches.
	EffectiveSourceTreeSHA256 string `toml:"effective-source-tree-sha256,omitempty"`
	// 按应用顺序排列的补丁 SHA-256 摘要列表。 / Patch SHA-256 digests in application order.
	PatchSHA256 []string `toml:"patch-sha256,omitempty"`
	// 配方覆盖层 SHA-256 摘要。 / Recipe overlay SHA-256 digest.
	OverlaySHA256 string `toml:"overlay-sha256,omitempty"`
}

// ValidateSourceObjects 在下载或登记保留对象之前校验输入摘要。
// 源码配方只能引用一个归档或按路径严格升序排列的一组文件，
// 纯预编译配方必须提供产物且不得混入源码。
// ValidateSourceObjects checks input digests before downloading or pinning objects.
// Source recipes must reference either one archive or strictly ascending per-file entries,
// while prebuilt-only recipes must provide artifact pins and no source inputs.
func (p LockPackageReference) ValidateSourceObjects() error {
	if p.SourceKind == PrebuiltSourceKind {
		if p.Archive != "" || p.SourceFiles != nil || p.Source != "" || len(p.Artifacts) == 0 {
			return fmt.Errorf("a prebuilt-only lock requires artifact pins and cannot contain source inputs")
		}
		return nil
	}
	if p.SourceFiles == nil {
		if !validDigest(p.Archive) {
			return fmt.Errorf("invalid locked archive digest")
		}
		return nil
	}
	if p.Archive != "" || len(p.SourceFiles) == 0 {
		return fmt.Errorf("expected either a locked archive or a nonempty source-files list")
	}
	for i, file := range p.SourceFiles {
		if !portablePath(file.Path) || !validDigest(file.SHA256) || i > 0 && p.SourceFiles[i-1].Path >= file.Path {
			return fmt.Errorf("invalid, duplicate or out-of-order locked source file %q", file.Path)
		}
	}
	return nil
}

// lockObjects 将锁文件字节解码为仓库引用，再统一执行格式和摘要校验，
// 防止部分解析的结果进入回收决策。
// lockObjects decodes lockfile bytes into LockReferences and runs full format and digest validation
// so partially parsed data never enters garbage-collection decisions.
func lockObjects(data []byte) ([]string, error) {
	var lock LockReferences
	if err := toml.Unmarshal(data, &lock); err != nil {
		return nil, err
	}
	return lock.objects()
}

// objects 将锁中的各类内容身份转换成排序、去重的缓存键。nil 表示调用方未提供这份锁，
// 区别于已验证但没有对象的锁。
// objects converts all content identities in the lock into sorted, deduplicated cache keys.
// A nil receiver indicates the caller did not supply this lock, distinct from a verified lock with zero objects.
func (lock *LockReferences) objects() ([]string, error) {
	if lock == nil {
		return nil, nil
	}
	if (lock.Format != 1 && lock.Format != 2) || !validDigest(lock.ManifestSHA256) {
		return nil, fmt.Errorf("unsupported lock format or invalid resolution input digest")
	}
	objects := make([]string, 0, len(lock.Registries)+3*len(lock.Packages))
	for _, registry := range lock.Registries {
		if !isRegistryName(registry.Name) || !validDigest(registry.SHA256) {
			return nil, fmt.Errorf("invalid locked snapshot for registry %q", registry.Name)
		}
		switch registry.Kind {
		case "":
			if registry.Signed {
				return nil, fmt.Errorf("invalid signature flag for historical snapshot %q", registry.Name)
			}
			objects = append(objects, snapshotObject(registry.Name, registry.SHA256))
		case "sparse":
			// 稀疏候选已写入锁文件。这里保留可关联导入 ZIP 的身份，
			// 无需把会变化的元数据头当成锁定对象。
			// Retain the identity linking back to an imported ZIP without pinning mutable metadata headers as lock objects.
			objects = append(objects, "sparse/"+registry.Name+"/"+registry.SHA256)
			if registry.Signed {
				objects = append(objects, "proofs/"+registry.SHA256)
			}
		default:
			return nil, fmt.Errorf("unknown registry kind %q", registry.Kind)
		}
	}
	for _, p := range lock.Packages {
		// 直接依赖可以使用源码内嵌清单代替独立配方树，此时仍须有有效的内嵌清单摘要。
		// Direct dependencies may substitute an embedded source manifest for a standalone port tree, requiring a valid embedded digest.
		embedded := p.Kind == "direct" && p.Port == "" && validDigest(p.EmbeddedManifestSHA256)
		if (!embedded && !validDigest(p.Port)) || (p.SourceKind != PrebuiltSourceKind && !validDigest(p.Source)) {
			return nil, fmt.Errorf("invalid locked package object digest")
		}
		if err := p.ValidateSourceObjects(); err != nil {
			return nil, err
		}
		if p.Source != "" {
			objects = append(objects, "sources/"+p.Source)
		}
		// 同时保留下载归档、解包后的产物树和可选的收据证据，以支持离线重新校验。
		// Retain the downloaded archive, unpacked prebuilt tree, and optional receipt proof to support offline re-verification.
		for _, artifact := range p.Artifacts {
			if err := artifact.Validate(); err != nil {
				return nil, err
			}
			objects = append(objects, "archives/"+artifact.SHA256, "prebuilt/"+artifact.TreeSHA256)
			if artifact.ReceiptProofSHA256 != "" {
				objects = append(objects, "proofs/"+artifact.ReceiptProofSHA256)
			}
		}
		if p.Port != "" {
			objects = append(objects, "ports/"+p.Port)
		}
		for _, proof := range []string{p.IndexProofSHA256, p.PortProofSHA256} {
			if proof != "" {
				if !validDigest(proof) {
					return nil, fmt.Errorf("invalid locked signature evidence digest")
				}
				objects = append(objects, "proofs/"+proof)
			}
		}
		if p.PortArchiveSHA256 != "" {
			if !validDigest(p.PortArchiveSHA256) {
				return nil, fmt.Errorf("invalid locked port archive digest")
			}
			objects = append(objects, "port-archives/"+p.PortArchiveSHA256)
		}
		if p.Archive != "" {
			objects = append(objects, "archives/"+p.Archive)
		}
		for _, file := range p.SourceFiles {
			objects = append(objects, "archives/"+file.SHA256)
		}
		// 对应用补丁或覆盖层后的源码树单独建键。补丁摘要用于核实输入，本身不对应独立的源码树。
		// Track the patched/overlaid effective source tree under its own key; patch digests verify inputs rather than a separate tree.
		if p.EffectiveSourceTreeSHA256 != "" {
			if !validDigest(p.EffectiveSourceTreeSHA256) {
				return nil, fmt.Errorf("invalid locked effective source tree digest")
			}
			objects = append(objects, "sources/"+p.EffectiveSourceTreeSHA256)
		}
		for _, digest := range p.PatchSHA256 {
			if !validDigest(digest) {
				return nil, fmt.Errorf("invalid locked patch digest")
			}
		}
		if p.OverlaySHA256 != "" && (!validDigest(p.OverlaySHA256) || p.EffectiveSourceTreeSHA256 == "") {
			return nil, fmt.Errorf("invalid locked overlay or missing effective source tree digest")
		}
	}
	// 紧凑格式的解会复用先前的内联边表。逐个扫描实际存储的边表即可覆盖这些解引用的 SDK。
	// Compact solutions reuse earlier inline edge lists, so scanning stored edge tables covers all referenced SDK prefixes.
	for _, solution := range lock.Solutions {
		for _, edge := range solution.Edges {
			id, ok := strings.CutPrefix(strings.TrimPrefix(edge.To, "host:"), "prefix:")
			if !ok {
				continue
			}
			identity, digest, ok := strings.Cut(id, "#")
			if !ok || identity == "" || !validDigest(digest) {
				return nil, fmt.Errorf("invalid SDK prefix lock identity %q", edge.To)
			}
			objects = append(objects, "sdk/"+digest)
		}
	}
	slices.Sort(objects)
	return slices.Compact(objects), nil
}

// snapshotObject 组合仓库名和快照摘要，生成与快照缓存目录对应的逻辑键。
// snapshotObject combines a registry name and snapshot digest into the logical key matching the snapshot cache layout.
func snapshotObject(name, digest string) string {
	return "snapshots/" + name + "/" + digest
}

// workspaceRecordName 用工作区路径的摘要生成登记文件名。Windows 下先统一为小写，
// 避免路径大小写差异产生多份记录。
// workspaceRecordName derives the record filename from the digest of the workspace path,
// lowercasing on Windows so case differences do not create duplicate records.
func workspaceRecordName(workspace string) string {
	if runtime.GOOS == "windows" {
		workspace = strings.ToLower(workspace)
	}
	return digestBytes([]byte(workspace)) + ".json"
}

// RegisterWorkspace 在发布新锁之前登记已核实的磁盘锁和可选的候选锁。
// 回收时仍以实际落盘的锁为准，发布失败不会让候选引用取代原引用。
// RegisterWorkspace records the verified on-disk lock and optional pending candidate lock before publishing a new lockfile.
// Garbage collection still treats the on-disk lock as authoritative so failed writes never replace original references.
func (s *Store) RegisterWorkspace(workspace string, verifiedLock, nextLock []byte) error {
	var verified, pending []string
	var err error
	if verifiedLock != nil {
		verified, err = lockObjects(verifiedLock)
		if err != nil {
			return err
		}
	}
	if nextLock != nil {
		pending, err = lockObjects(nextLock)
		if err != nil {
			return err
		}
	}
	return s.registerWorkspace(workspace, verified, pending)
}

// RegisterWorkspaceReferences 复用已解析的锁引用进行登记。
// verifiedLock 为 nil 时沿用已有的磁盘锁引用，nextLock 为 nil 时清除候选引用。
// RegisterWorkspaceReferences registers already-parsed lock references.
// A nil verifiedLock keeps the existing on-disk references, while a nil nextLock clears pending references.
func (s *Store) RegisterWorkspaceReferences(workspace string, verifiedLock, nextLock *LockReferences) error {
	verified, err := verifiedLock.objects()
	if err != nil {
		return err
	}
	pending, err := nextLock.objects()
	if err != nil {
		return err
	}
	return s.registerWorkspace(workspace, verified, pending)
}

// registerWorkspace 按工作区绝对路径更新引用文件。无变化时跳过加锁和写盘，
// 需要修改时在独占租约内重读并合并最新记录。
// registerWorkspace updates the reference file for an absolute workspace path.
// It skips locking and writing when unchanged, and otherwise re-reads and merges under an exclusive lease.
func (s *Store) registerWorkspace(workspace string, verified, pending []string) error {
	if !filepath.IsAbs(workspace) {
		return fmt.Errorf("workspace reference must use an absolute path")
	}
	dir := filepath.Join(s.cache, workspaceRecords)
	name := workspaceRecordName(workspace)
	mirror := s.importedMirror()
	// 并发检查期间先在租约外快速读取判断是否有变化，无变化时直接跳过加锁与写盘。
	// Perform a fast lock-free read first to detect no-op updates and skip locking/writing when nothing changed.
	record, err := readWorkspaceRecord(dir, name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read registry reference for %s: %w", workspace, err)
	}
	if len(verified)+len(pending) == 0 && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && !record.update(verified, pending, mirror) {
		return nil
	}
	if err := ensureRegistryDirectory(dir); err != nil {
		return err
	}
	release, err := platform.LeaseFile(context.Background(), filepath.Join(dir, name+".lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	// 租约外的读取只用于快速判断。等待租约期间其他进程可能已登记新的快照或镜像。
	// The unlocked read is only a fast path; other processes may have registered new snapshots or mirrors while waiting.
	record, err = readWorkspaceRecord(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		record = workspaceRecord{Workspace: workspace}
	} else if err != nil {
		return fmt.Errorf("read registry reference for %s: %w", workspace, err)
	}
	if !record.update(verified, pending, mirror) {
		return nil
	}
	content, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return platform.WriteFile(filepath.Join(dir, name), content, 0o600)
}

// update 合并已验证与候选引用，报告是否需要写盘。
// 仅当镜像关联的快照全部退出两组引用时才移除该关联。
// update merges verified and pending references and reports whether the record must be written.
// A mirror association is dropped only after all of its snapshots leave both reference sets.
func (r *workspaceRecord) update(verified, pending []string, mirror string) bool {
	// verified 为 nil 表示保留现有磁盘锁引用；非 nil（含空切片）则整体替换。
	// A nil verified slice preserves existing on-disk references; non-nil (including empty) replaces them.
	changed := verified != nil && !slices.Equal(r.Lock, verified)
	if changed {
		r.Lock = verified
	}
	if !slices.Equal(r.Pending, pending) {
		r.Pending = pending
		changed = true
	}
	// 当前操作来源是导入镜像时，将该镜像绑定到两组引用中的全部历史快照/稀疏仓库身份。
	// When operating against an imported mirror, bind it to all historical snapshot and sparse registry identities in both sets.
	if mirror != "" {
		var snapshots []string
		for _, objects := range [][]string{r.Lock, pending} {
			for _, object := range objects {
				if registrySnapshotReference(object) {
					snapshots = append(snapshots, object)
				}
			}
		}
		slices.Sort(snapshots)
		snapshots = slices.Compact(snapshots)
		if len(snapshots) > 0 && !slices.Equal(r.Mirrors[mirror], snapshots) {
			if r.Mirrors == nil {
				r.Mirrors = make(map[string][]string)
			}
			r.Mirrors[mirror] = snapshots
			changed = true
		}
	}
	// 只有某镜像关联的快照全部不在 Lock 与 pending 中时，才解除保留关系。
	// Release a mirror pin only when none of its associated snapshots remain in either Lock or pending.
	for digest, snapshots := range r.Mirrors {
		if !slices.ContainsFunc(snapshots, func(snapshot string) bool {
			return slices.Contains(r.Lock, snapshot) || slices.Contains(pending, snapshot)
		}) {
			delete(r.Mirrors, digest)
			changed = true
		}
	}
	return changed
}

// importedMirror 识别直接位于缓存 mirrors 目录下、以摘要命名的导入镜像。
// 普通本地仓库不参与镜像保留。
// importedMirror identifies digest-named imported mirrors stored directly under the cache mirrors directory.
// Plain local registries do not participate in mirror retention.
func (s *Store) importedMirror() string {
	if s.local == "" {
		return ""
	}
	relative, err := filepath.Rel(filepath.Join(s.cache, "mirrors"), s.local)
	if err != nil || !validDigest(relative) {
		return ""
	}
	return relative
}

// readWorkspaceRecord 核验记录名与工作区路径对应，并检查每个对象键。
// 镜像只能通过快照关系引用，不能直接写入锁对象列表。
// readWorkspaceRecord verifies that the record filename matches the workspace path and validates every object key.
// Mirrors may only be referenced via snapshot mappings, never directly inside locked object lists.
func readWorkspaceRecord(dir, name string) (workspaceRecord, error) {
	var record workspaceRecord
	data, err := readRegular(dir, name)
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	// 校验文件名与工作区路径摘要一致，阻止记录文件被改名或替换。
	// Confirm the filename matches the workspace path digest to prevent renamed or substituted records.
	if !filepath.IsAbs(record.Workspace) || workspaceRecordName(record.Workspace) != name {
		return record, fmt.Errorf("workspace identity differs from record name")
	}
	// 禁止把镜像对象键直接混入 Lock/Pending，镜像只能经由 Mirrors 映射关联快照。
	// Forbid mirror object keys directly inside Lock/Pending; mirrors may only be pinned through the Mirrors map.
	for _, objects := range [][]string{record.Lock, record.Pending} {
		for _, object := range objects {
			if !validObjectReference(object) || strings.HasPrefix(object, "mirrors/") {
				return record, fmt.Errorf("invalid locked object identity")
			}
		}
	}
	for mirror, snapshots := range record.Mirrors {
		if !validDigest(mirror) {
			return record, fmt.Errorf("invalid mirror identity")
		}
		for _, snapshot := range snapshots {
			if !registrySnapshotReference(snapshot) || !validObjectReference(snapshot) {
				return record, fmt.Errorf("invalid snapshot in mirror reference")
			}
		}
	}
	return record, nil
}

// validObjectReference 只接受已知类别与合法摘要组成的键，快照类键还须包含有效的仓库名。
// validObjectReference accepts only keys composed of a known category and valid digest; snapshot keys also require a valid registry name.
func validObjectReference(key string) bool {
	kind, value, _ := strings.Cut(key, "/")
	switch kind {
	case "snapshots", "sparse":
		name, digest, _ := strings.Cut(value, "/")
		return isRegistryName(name) && validDigest(digest)
	case "archives", "mirrors", "ports", "port-archives", "prebuilt", "proofs", "sdk", "sources":
		return validDigest(value)
	default:
		return false
	}
}

// registrySnapshotReference 识别可与导入镜像关联的历史快照和稀疏仓库身份，
// 具体名称与摘要由调用方校验。
// registrySnapshotReference identifies historical snapshot and sparse registry identities eligible for mirror association;
// callers validate the specific name and digest.
func registrySnapshotReference(key string) bool {
	return strings.HasPrefix(key, "snapshots/") || strings.HasPrefix(key, "sparse/")
}

// writeJSONRecord 按固定的 JSON 编码写入缓存记录。内容相同时保留原文件及修改时间，
// 避免无意义的写入。
// writeJSONRecord writes a cache record using deterministic JSON encoding, leaving the existing file and mtime
// untouched when contents are identical to avoid unnecessary writes.
func writeJSONRecord(dir, name string, value any) error {
	content, err := json.Marshal(value)
	if err != nil {
		return err
	}
	old, err := readRegular(dir, name)
	if err == nil && string(old) == string(content) {
		return nil
	}
	return platform.WriteFile(filepath.Join(dir, name), content, 0o600)
}
