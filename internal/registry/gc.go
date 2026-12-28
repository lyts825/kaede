// 文件 gc.go 实现注册表内容寻址缓存的引用核对、遗留对象保护与安全垃圾回收（Prune）。
// File gc.go implements reference reconciliation, legacy-object protection, and crash-safe
// garbage collection (Prune) for the content-addressed registry cache.

package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kaede/internal/platform"
)

// 清单记录尚未确定归属的旧对象。待删除前缀标识已从内容地址移开的对象，供后续回收继续处理。
// legacyInventory records pre-tracking objects whose ownership is not yet established;
// collectedPrefix marks objects detached from their content address so later prunes can finish deleting them.
const (
	// legacyInventory 保存未登记归属的旧对象键列表文件名。
	// legacyInventory is the filename storing the list of untracked legacy object keys.
	legacyInventory = "legacy-objects.json"
	// collectedPrefix 是待续删残留对象重命名时使用的前缀。
	// collectedPrefix is the rename prefix applied to detached objects awaiting deletion completion.
	collectedPrefix = ".kaede-collected-"
)

// cachedObject 记录缓存对象的逻辑键、实际路径和修改时间。
// detached 表示已移出正常的查找路径，删除中断后仍可识别。
// cachedObject tracks a cached entry's logical key, on-disk path, and modification time.
// detached indicates it was moved out of its normal lookup path so an interrupted removal can resume.
type cachedObject struct {
	// key 格式与锁文件引用一致（如 archives/<sha256>、snapshots/<reg>/<sha256>）；path 为磁盘实际路径。
	// key matches the lockfile reference format (e.g., archives/<sha256>, snapshots/<reg>/<sha256>); path is on disk.
	key, path string
	// 磁盘条目的修改时间，用于与回收截止时间 cutoff 比较。
	// On-disk modification time compared against the prune cutoff timestamp.
	age time.Time
	// true 表示条目已带 collectedPrefix，属于上次中断后待续删的残留对象。
	// true when the entry carries collectedPrefix as a leftover from an interrupted deletion.
	detached bool
}

// Prune 回收早于 cutoff 且没有引用的仓库对象。调用方须持有缓存的独占租约，
// 读取方在使用源码目录的整个期间都须保留共享租约。
// dryRun 仍读取并核对引用，但不会写回清单或删除对象。
// Prune reclaims unreferenced registry cache objects older than cutoff. Callers must hold an
// exclusive cache lease while readers keep a shared lease for as long as source directories are in use.
// dryRun still reads and reconciles references without rewriting inventories or deleting objects.
func Prune(cacheDir string, cutoff time.Time, dryRun bool) (string, error) {
	if cacheDir == "" {
		return "", fmt.Errorf("registry cache directory is required")
	}
	abs, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	s := &Store{cache: filepath.Join(abs, "registry")}
	info, err := os.Lstat(s.cache)
	if errors.Is(err, fs.ErrNotExist) {
		return registryPruneSummary(dryRun, nil, 0, nil), nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("invalid registry cache directory %s", s.cache)
	}
	objects, err := s.cachedObjects()
	if err != nil {
		return "", err
	}
	// 旧缓存可能早于工作区登记机制。首次扫描先保护这批对象，清单损坏时则暂缓回收，
	// 避免把未知归属当成无引用。
	// Older caches may predate workspace registration. Protect them on the first scan and defer
	// pruning if the inventory is corrupt rather than treating unknown ownership as unreferenced.
	legacy, err := readLegacyInventory(s.cache)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		legacy = inventory(objects)
	case err != nil:
		return fmt.Sprintf("Warning: registry cache pruning deferred. Cannot read the legacy object inventory (%v).\n", err), nil
	}
	live, err := s.currentReferences()
	if err != nil {
		return fmt.Sprintf("Warning: registry cache pruning deferred (%v).\n", err), nil
	}
	records, err := registryDirEntries(filepath.Join(s.cache, workspaceRecords))
	if err != nil {
		return "", err
	}
	// referenceUpdate 记录需要在本轮校验后回写的单个工作区登记更新。
	// referenceUpdate captures a single workspace reference record update to persist after reconciliation.
	type referenceUpdate struct {
		// name 为登记文件名（如 <digest>.json）。
		// name is the registration filename (e.g., <digest>.json).
		name string
		// record 为刷新后的工作区锁与镜像引用记录。
		// record holds the refreshed lock and mirror reference data.
		record workspaceRecord
	}
	// 汇总各已登记工作区的磁盘锁状态。retired 记录工作区锁已消失、可清理的登记文件；
	// known 只接纳经过核验的锁引用，用来解除 legacy 清单保护。
	// Aggregate on-disk lock state across registered workspaces. retired collects registrations whose
	// workspace lock disappeared; known only accepts verified lock references to release legacy protection.
	refDir := filepath.Join(s.cache, workspaceRecords)
	var warnings, retired []string
	var updates []referenceUpdate
	known := make(map[string]bool)
	for _, entry := range records {
		base, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validDigest(base) {
			continue
		}
		name := entry.Name()
		record, err := readWorkspaceRecord(refDir, name)
		if err != nil {
			return fmt.Sprintf("Warning: registry cache pruning deferred. Cannot read workspace references for %s (%v).\n", name, err), nil
		}
		// 旧锁曾明确认领过这些对象。即使工作区已经移除，这些键也可以从未登记的旧对象清单中退出。
		// The prior lock explicitly claimed these objects, so they can leave the untracked legacy
		// inventory even if the workspace directory has since been removed.
		for _, key := range record.Lock {
			known[key] = true
		}
		for _, key := range mirrorsFor(record, record.Lock) {
			known[key] = true
		}
		lock, pending, err := workspaceLock(record.Workspace)
		if errors.Is(err, fs.ErrNotExist) {
			retired = append(retired, name)
			continue
		}
		// 解析事务未完成或锁文件暂不可读时，两份引用都要保留。
		// 只有成功读取磁盘上的锁才能替换登记记录。
		// Keep both committed and pending references while a resolve transaction is active or the lockfile
		// cannot be read; only a successfully read on-disk lock may replace the registered record.
		if err != nil || pending {
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("Retaining known registry objects for workspace %s (%v)", record.Workspace, err))
			}
			lock = append(slices.Clone(record.Lock), record.Pending...)
		} else {
			if !slices.Equal(record.Lock, lock) || len(record.Pending) > 0 {
				record.Lock, record.Pending = lock, nil
				updates = append(updates, referenceUpdate{name, record})
			}
			for _, key := range lock {
				known[key] = true
			}
			for _, key := range mirrorsFor(record, lock) {
				known[key] = true
			}
		}
		for _, key := range lock {
			live[key] = true
		}
		for _, key := range mirrorsFor(record, lock) {
			live[key] = true
		}
	}
	// 只有经过核验的锁引用才能解除旧对象保护。候选锁可以临时保住对象，
	// 但不能单独证明它的历史归属。
	// Only verified lock references may clear legacy protection; pending candidate locks retain objects
	// temporarily without proving historical ownership.
	legacy = slices.DeleteFunc(legacy, func(key string) bool { return known[key] })
	legacySet := make(map[string]bool, len(legacy))
	for _, key := range legacy {
		legacySet[key] = true
	}
	// 分为三类：detached（续删上次中断的残留）、expired（无引用且非遗留且早于 cutoff）、其余保留。
	// Partition into three buckets: detached (resume interrupted deletions), expired (unreferenced,
	// non-legacy, older than cutoff), and everything else retained.
	var expired, detached []cachedObject
	for _, obj := range objects {
		if obj.detached {
			detached = append(detached, obj)
		} else if !live[obj.key] && !legacySet[obj.key] && obj.age.Before(cutoff) {
			expired = append(expired, obj)
		}
	}
	if !dryRun {
		// 先持久化已经核实的引用变化，再处理上次删除留下的目录，最后才回收本次选中的对象。
		// Persist verified reference updates first, finish deleting previously detached directories next,
		// and finally detach and collect objects selected in this pass.
		for _, update := range updates {
			if err := writeJSONRecord(refDir, update.name, update.record); err != nil {
				return "", fmt.Errorf("update registry reference %s: %w", update.name, err)
			}
		}
		if err := writeJSONRecord(s.cache, legacyInventory, legacy); err != nil {
			return "", fmt.Errorf("write legacy registry inventory: %w", err)
		}
		for _, obj := range detached {
			if err := removeCollectedObject(obj.key, obj.path); err != nil {
				return "", fmt.Errorf("finish collecting registry object %s: %w", obj.key, err)
			}
		}
		for _, obj := range expired {
			path := filepath.Join(filepath.Dir(obj.path), collectedPrefix+filepath.Base(obj.path))
			// 先改名释放原来的内容地址。即使删除只完成一部分，下次仍可接着清理，
			// 也不妨碍重新导入同一对象。
			// Rename first to free the content address immediately so a partial deletion can resume later
			// without blocking re-import of the same object.
			if err := platform.Rename(obj.path, path); err != nil {
				return "", fmt.Errorf("detach registry object %s: %w", obj.key, err)
			}
			if err := removeCollectedObject(obj.key, path); err != nil {
				return "", fmt.Errorf("collect registry object %s: %w", obj.key, err)
			}
			if err := removeRegistryRecord(obj.path + ".lock"); err != nil {
				return "", err
			}
		}
		for _, name := range retired {
			path := filepath.Join(refDir, name)
			if err := removeRegistryRecord(path); err != nil {
				return "", err
			}
			if err := removeRegistryRecord(path + ".lock"); err != nil {
				return "", err
			}
		}
	}
	return registryPruneSummary(dryRun, expired, len(legacy), warnings), nil
}

// registryPruneSummary 分别报告本轮过期对象数和仍受保护的旧对象数，
// 续删的残留对象不重复计数。
// registryPruneSummary formats the prune report with counts for newly expired objects and
// still-protected legacy objects, without double-counting resumed detached deletions.
func registryPruneSummary(dryRun bool, expired []cachedObject, legacy int, warnings []string) string {
	verb := "Reclaimed"
	if dryRun {
		verb = "Would reclaim"
	}
	var report strings.Builder
	for _, warning := range warnings {
		fmt.Fprintf(&report, "Warning: %s.\n", warning)
	}
	fmt.Fprintf(&report, "%s %d unreferenced registry objects. Retained %d legacy objects without recorded ownership.\n", verb, len(expired), legacy)
	return report.String()
}

// initializeLegacy 在首次写入新缓存对象前为旧对象建立清单。取得独占租约后再次检查，
// 防止并发初始化覆盖已有清单。
// initializeLegacy snapshots pre-existing cache objects before writing new ones. It rechecks
// under an exclusive lease to prevent concurrent initializers from overwriting an existing inventory.
func (s *Store) initializeLegacy() error {
	if err := ensureRegistryDirectory(s.cache); err != nil {
		return err
	}
	// 快路径：清单已存在时先做 Lstat，避免常规写入每次都竞争全局初始化锁。
	// Fast path: Lstat the inventory first so steady-state writes avoid contending on the init lock.
	info, err := os.Lstat(filepath.Join(s.cache, legacyInventory))
	if err == nil {
		if info.Mode().IsRegular() {
			return nil
		}
		return fmt.Errorf("invalid legacy registry inventory")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// 独占锁内双重检查清单是否存在，防止并发首次写入彼此覆盖快照。
	// Double-check inventory existence inside the exclusive lease so concurrent first writes do not clobber each other.
	release, err := platform.LeaseFile(context.Background(), filepath.Join(s.cache, "legacy-inventory.lock"), platform.ExclusiveLease)
	if err != nil {
		return err
	}
	defer release()
	if _, err := readLegacyInventory(s.cache); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	objects, err := s.cachedObjects()
	if err != nil {
		return err
	}
	return writeJSONRecord(s.cache, legacyInventory, inventory(objects))
}

// inventory 按键排序仍位于正常路径的旧式对象，使清单内容与目录枚举顺序无关。
// inventory returns a sorted list of non-detached legacy object keys so the serialized inventory
// is independent of directory iteration order.
func inventory(objects []cachedObject) []string {
	keys := make([]string, 0, len(objects))
	for _, obj := range objects {
		if !obj.detached && legacyRegistryObject(obj.key) {
			keys = append(keys, obj.key)
		}
	}
	slices.Sort(keys)
	return keys
}

// legacyRegistryObject 限定引入稀疏仓库前就存在的对象类别。
// 后来新增的类别从创建之初便能追踪引用，按常规规则回收。
// legacyRegistryObject restricts legacy protection to object kinds that existed before sparse
// registries; newer kinds track references from creation and follow normal pruning rules.
func legacyRegistryObject(key string) bool {
	kind, _, _ := strings.Cut(key, "/")
	switch kind {
	case "archives", "ports", "sources", "snapshots", "mirrors":
		return true
	}
	return false
}

// readLegacyInventory 读取旧对象清单并逐项验证键的结构。空数组表示没有遗留对象，
// JSON null 则视为清单损坏。
// readLegacyInventory loads the legacy object inventory and validates every key format.
// An empty JSON array means no legacy objects, whereas JSON null is rejected as corrupt.
func readLegacyInventory(root string) ([]string, error) {
	data, err := readRegular(root, legacyInventory)
	if err != nil {
		return nil, err
	}
	var keys []string
	if err := json.Unmarshal(data, &keys); err != nil {
		return nil, err
	}
	if keys == nil {
		return nil, fmt.Errorf("the legacy object inventory must contain a list of object identifiers")
	}
	for _, key := range keys {
		if !validObjectReference(key) {
			return nil, fmt.Errorf("the legacy object inventory contains invalid identifier %q", key)
		}
	}
	return keys, nil
}

// workspaceLock 从工作区磁盘状态提取有效引用。存在解析事务标记时返回 pending，
// 留给调用方同时保护新旧两组引用。
// workspaceLock reads active object references from a workspace on disk. When a resolve transaction
// marker is present, it returns pending=true so the caller preserves both old and new reference sets.
func workspaceLock(workspace string) (objects []string, pending bool, err error) {
	_, err = os.Lstat(filepath.Join(workspace, ".kaede", "resolve-transaction.json"))
	if err == nil {
		return nil, true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	data, err := readRegular(workspace, "kaede.lock")
	if err != nil {
		return nil, false, err
	}
	objects, err = lockObjects(data)
	return objects, false, err
}

// mirrorsFor 按快照关联找出仍需保留的导入镜像。镜像中只要有一个快照还在使用，
// 整个镜像就要保留。
// mirrorsFor returns imported mirror keys that must stay pinned because at least one snapshot
// associated with the mirror is still referenced by objects.
func mirrorsFor(record workspaceRecord, objects []string) []string {
	var mirrors []string
	for digest, snapshots := range record.Mirrors {
		if slices.ContainsFunc(snapshots, func(snapshot string) bool { return slices.Contains(objects, snapshot) }) {
			mirrors = append(mirrors, "mirrors/"+digest)
		}
	}
	return mirrors
}

// currentReferences 收集各仓库当前指向的快照，即使暂时没有工作区锁引用它们也须保留。
// 引用内容异常时中止本轮判断。
// currentReferences gathers the snapshot currently referenced by each registry's .ref file, which
// must remain live even when no workspace lock references it; malformed refs abort the prune pass.
func (s *Store) currentReferences() (map[string]bool, error) {
	live := make(map[string]bool)
	dir := filepath.Join(s.cache, "current")
	entries, err := registryDirEntries(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".ref")
		if !ok || !isRegistryName(name) {
			continue
		}
		data, err := readRegular(dir, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("cannot read the current reference for registry %s (%w)", name, err)
		}
		digest := strings.TrimSpace(string(data))
		if !validDigest(digest) {
			return nil, fmt.Errorf("invalid current reference for registry %s", name)
		}
		live[snapshotObject(name, digest)] = true
	}
	return live, nil
}

// cachedObjects 按已知缓存布局枚举对象。逻辑键与锁文件中的引用一致，
// 实际路径还可能带有分片目录或待清理前缀。
// cachedObjects enumerates cached objects across the known layout. Logical keys match lockfile
// references while actual paths may include shard subdirectories or the detached prefix.
func (s *Store) cachedObjects() ([]cachedObject, error) {
	var found []cachedObject
	add := func(key, dir string) error {
		entries, err := registryDirEntries(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			digest, detached := strings.CutPrefix(entry.Name(), collectedPrefix)
			if !entry.IsDir() || !validDigest(digest) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			found = append(found, cachedObject{key + "/" + digest, filepath.Join(dir, entry.Name()), info.ModTime(), detached})
		}
		return nil
	}
	for _, kind := range []string{"archives", "ports", "port-archives", "prebuilt", "proofs", "mirrors", "sdk"} {
		if err := add(kind, filepath.Join(s.cache, kind)); err != nil {
			return nil, err
		}
	}
	// 先检查 sources 根目录自身不是符号链接或非常规条目，再遍历各分片子目录。
	// Verify the sources root itself is not a symlink or irregular entry before scanning shard subdirectories.
	if _, err := registryDirEntries(filepath.Join(s.cache, "sources")); err != nil {
		return nil, err
	}
	for _, dir := range s.sourcePaths("") {
		if err := add("sources", dir); err != nil {
			return nil, err
		}
	}
	// 快照以仓库名和摘要共同定位，不能把不同仓库中摘要相同的目录当作同一个缓存条目。
	// Snapshots are keyed by both registry name and digest so identical digests across registries stay distinct.
	snapshotRoot := filepath.Join(s.cache, "snapshots")
	registries, err := registryDirEntries(snapshotRoot)
	if err != nil {
		return nil, err
	}
	for _, entry := range registries {
		if entry.IsDir() && isRegistryName(entry.Name()) {
			if err := add("snapshots/"+entry.Name(), filepath.Join(snapshotRoot, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	transient, err := s.downloadObjects()
	return append(found, transient...), err
}

// registryDirEntries 将尚未创建的缓存目录视为空集合。用 Lstat 检查末级路径，
// 拒绝沿符号链接枚举其他目录。
// registryDirEntries treats a missing cache directory as empty and uses Lstat on the leaf path
// to refuse enumerating through a symlink.
func registryDirEntries(dir string) ([]fs.DirEntry, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("invalid registry directory %s", dir)
	}
	return os.ReadDir(dir)
}

// ensureRegistryDirectory 创建登记目录并核实末级路径的类型，
// 防止把指向目录的符号链接作为登记位置。
// ensureRegistryDirectory creates dir and verifies via Lstat that the final path component is a
// real directory rather than a symlink.
func ensureRegistryDirectory(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid registry directory %s", dir)
	}
	return nil
}

// removeRegistryRecord 删除引用或租约文件，允许重试时发现文件已经不存在。
// removeRegistryRecord deletes a reference or lease file, ignoring ErrNotExist so retries are idempotent.
func removeRegistryRecord(path string) error {
	if err := platform.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove registry metadata %s: %w", path, err)
	}
	return nil
}

// removeCollectedObject 对可能带只读保护的源码、预编译产物和 SDK 使用专门的目录清理流程，
// 其他对象按普通路径删除。
// removeCollectedObject uses removeSourceObject for sources, prebuilt artifacts, and SDKs that may
// carry read-only protection, and falls back to platform.RemoveAll for other object kinds.
func removeCollectedObject(key, path string) error {
	if strings.HasPrefix(key, "sources/") || strings.HasPrefix(key, "prebuilt/") || strings.HasPrefix(key, "sdk/") {
		return removeSourceObject(path)
	}
	return platform.RemoveAll(path)
}
