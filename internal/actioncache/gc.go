// gc.go 实现动作缓存的引用标记与过期垃圾回收，包括损坏诊断隔离和空闲动作锁清理。
// gc.go implements reference-aware action cache garbage collection, including corrupt diagnostic quarantine and stale action lock cleanup.

package actioncache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"kaede/internal/platform"
)

// GC 按存放时间和引用状态回收动作索引和内容对象。独占缓存锁防止清理正在恢复或发布的文件。
// GC reclaims action indices and content objects by age and reachability under an exclusive cache lock to avoid racing active restores or publishes.
func GC(cacheDir, workspace string, dry bool, maxAge time.Duration) (string, error) {
	return GCContext(context.Background(), cacheDir, workspace, dry, maxAge)
}

// GCContext 允许调用方取消等待，已有可复用的缓存锁时沿用它。
// 没有环境引用快照时保留组件变体。
// GCContext allows cancellation via ctx and reuses an existing cache lock when present; component variants are kept when no pinned snapshot is supplied.
func GCContext(ctx context.Context, cacheDir, workspace string, dry bool, maxAge time.Duration) (summary string, resultErr error) {
	return GCWithVariants(ctx, cacheDir, workspace, dry, maxAge, nil)
}

// GCWithVariants 先保护环境引用的组件变体，再沿动作映射标记可达对象。
// pinned 为 nil 表示无法确定环境引用，不能据此推断所有变体均无人使用。
// GCWithVariants protects environment-pinned component variants before marking reachable action mappings and objects.
// A nil pinned map means environment references are unknown, so no variants may be presumed unused.
func GCWithVariants(ctx context.Context, cacheDir, workspace string, dry bool, maxAge time.Duration, pinned map[string]bool) (summary string, resultErr error) {
	if maxAge < 0 {
		return "", errors.New("action cache GC age cannot be negative")
	}
	cacheDir, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	s := store{cacheDir}
	// 阶段 1：限时取得缓存独占锁，与动作执行/变体投影使用的共享锁互斥。
	// Phase 1: Acquire an exclusive cache lease with timeout to exclude shared leases held by actions and variant projections.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lease, err := s.lease(ctx, platform.ExclusiveLease)
	if err != nil {
		return "", err
	}
	// 使用 errors.Join 同时保留回收主错误和释放锁时可能发生的错误。
	// Use errors.Join to preserve both the primary GC error and any lease-release error.
	defer func() { resultErr = errors.Join(resultErr, lease()) }()

	// 阶段 2：收集所有工作区诊断中的存活引用、失效工作区记录与损坏记录。
	// Phase 2: Collect live references, stale workspace diagnostics, and corrupt diagnostic records across all workspaces.
	refs, err := s.gcReferences()
	if err != nil {
		return "", err
	}

	// 阶段 3：遍历组件变体。仅当调用方提供了 pinned 快照且全部诊断都可读时，才允许回收过期未固定变体。
	// Phase 3: Walk component variants; reclaim expired unpinned variants only when pinned is non-nil and all diagnostics are readable.
	before := time.Now().Add(-maxAge)
	objects := make(map[string]bool)
	var variants []string
	err = s.walkVariants(ctx, func(v Variant, fields variantFields, d fs.DirEntry) error {
		info, err := d.Info()
		if err != nil {
			return err
		}
		if pinned != nil && !pinned[v.BuildID] && !refs.unreadable && info.ModTime().Before(before) {
			variants = append(variants, s.variantPath(v.BuildID))
			return nil
		}
		// 保留变体时必须同时保留其成品和对应的动作记录。多个变体可能共用同一个内容对象。
		// Keeping a variant requires keeping both its output objects and referenced action keys; multiple variants may share objects.
		for _, file := range v.Files {
			objects[digestPrefix+file.SHA256] = true
		}
		for _, action := range fields.Evidence.Actions {
			refs.actions[action.Key] = true
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	// 阶段 4：检查动作映射与依赖发现映射；任一诊断不可读时保守跳过整个映射和对象回收。
	// Phase 4: Inspect action and discovery mappings; if any diagnostic is unreadable, conservatively skip mapping and object reclamation.
	var mappingPaths []string
	for _, group := range []struct {
		name string
		keys map[string]bool
	}{
		{name: "actions", keys: refs.actions},
		{name: "discovery", keys: refs.discoveries},
	} {
		if refs.unreadable {
			break
		}
		dir := filepath.Join(cacheDir, group.name, "sha256")
		err := walkFiles(dir, func(path string, entry fs.DirEntry) error {
			if filepath.Dir(path) != dir || !isMappingName(entry.Name()) {
				return nil
			}
			key := digestPrefix + strings.TrimSuffix(entry.Name(), ".json")
			var mapping actionMapping
			if !readJSON(path, &mapping) || mapping.Key != key || !validDigest(mapping.Manifest) {
				return fmt.Errorf("cannot read action cache mapping %s", path)
			}
			fi, err := entry.Info()
			if err != nil {
				return err
			}
			// 只有不受引用保护且已达到回收期限的映射才进入删除集合。
			// 其余映射引用的清单及产物必须保留到下一轮。
			// Delete only unreferenced mappings older than the cutoff; keep manifests and outputs of all other mappings for this pass.
			if !group.keys[key] && fi.ModTime().Before(before) {
				mappingPaths = append(mappingPaths, path)
				return nil
			}
			objects[mapping.Manifest] = true
			if group.name == "actions" {
				manifest, ok := s.mapping(key)
				if !ok {
					return fmt.Errorf("cannot read live action cache manifest for %s", key)
				}
				for _, output := range manifest.Outputs {
					objects[output.Digest] = true
				}
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}

	// 阶段 5：收集未被任何存活变体或映射引用且已过期的 CAS 对象；忽略非法命名或错放路径的文件。
	// Phase 5: Collect expired CAS objects unreferenced by any live variant or mapping; ignore malformed names or misplaced paths.
	var objectPaths []string
	var objectBytes int64
	dir := filepath.Join(cacheDir, "action-cas", "sha256")
	err = walkFiles(dir, func(path string, entry fs.DirEntry) error {
		digest := digestPrefix + entry.Name()
		if refs.unreadable || !validDigest(digest) || s.objectPath(digest) != path || objects[digest] {
			return nil
		}
		fi, err := entry.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().Before(before) {
			objectPaths = append(objectPaths, path)
			objectBytes += fi.Size()
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	// 阶段 6：动作必须先持有缓存共享锁才能使用逐键锁。此处持有独占锁，可以安全回收闲置的锁文件。
	// Phase 6: Actions must hold the shared cache lease before taking per-key locks, so this exclusive lease safely reclaims idle lock files.
	lockPaths, err := agedActionLocks(cacheDir, before)
	if err != nil {
		return "", err
	}
	verb := "Would reclaim"
	quarantined := refs.corrupt
	// 预览和实际回收使用同一份候选列表，只有实际回收才移动损坏记录并删除过期对象。
	// Dry-run and live collection share the exact same candidate lists; only live runs quarantine corrupt files and delete expired items.
	if !dry {
		verb = "Reclaimed"
		var warnings []string
		quarantined, warnings = s.quarantineDiagnostics(refs.corrupt)
		refs.warnings = append(refs.warnings, warnings...)
		for _, paths := range [][]string{refs.stale, variants, mappingPaths, objectPaths, lockPaths} {
			for _, path := range paths {
				if err := platform.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return "", fmt.Errorf("collect action cache %s: %w", path, err)
				}
			}
		}
	}
	var report strings.Builder
	if len(variants) > 0 {
		fmt.Fprintf(&report, "%s %d unreferenced component variant index entries.\n", verb, len(variants))
	}
	fmt.Fprintf(&report, "%s %d unreferenced action cache mappings and %d content objects (%d bytes).\n", verb, len(mappingPaths), len(objectPaths), objectBytes)
	fmt.Fprintf(&report, "%s %d stale workspace diagnostic records and %d idle action locks.\n", verb, len(refs.stale), len(lockPaths))
	fmt.Fprint(&report, "References from existing workspaces are retained")
	if workspace != "" && filepath.Clean(workspace) != "." {
		fmt.Fprintf(&report, ", including %s", workspace)
	}
	fmt.Fprintln(&report, ".")
	for _, warning := range refs.warnings {
		fmt.Fprintln(&report, "Warning:", warning)
	}
	quarantine := "quarantined "
	if dry {
		quarantine = "would quarantine "
	}
	for _, path := range quarantined {
		fmt.Fprintf(&report, "Warning: %scorrupt action diagnostic record %s\n", quarantine, path)
	}
	return report.String(), nil
}

// cacheReferences 分开保存需保护的动作与扫描记录、已失效的工作区记录和可隔离的损坏记录。
// 无法读取的记录仍可能持有有效引用。
// cacheReferences separates protected action/discovery keys, stale workspace diagnostics, and corrupt records eligible for quarantine.
// Unreadable records may still hold live references and therefore block deletion.
type cacheReferences struct {
	actions, discoveries map[string]bool // 受存活工作区诊断保护的完整动作键与声明键集合。/ Full action keys and declared keys pinned by live workspace diagnostics.
	stale, corrupt       []string        // stale 为已确认缺失工作区的记录；corrupt 为格式或位置非法的记录。/ stale lists diagnostics for missing workspaces; corrupt lists invalid records.
	warnings             []string        // 回收过程中产生的非致命告警文本。/ Non-fatal warning messages collected during GC.
	unreadable           bool            // 只要存在任一读取失败的诊断即置为 true，阻断本轮变体/映射/对象删除。/ True if any diagnostic failed to read, blocking variant/mapping/object deletion.
}

// gcReferences 扫描所有工作区的诊断记录，保留当前和上一次不同输入的引用，
// 同一目录只检查一次。只有确认工作区不再存在时才把对应记录列为过期。
// gcReferences scans diagnostics across all workspaces, retaining both current and previous distinct references and stat-checking each workspace once.
// Records are marked stale only when the workspace directory is confirmed missing.
func (s store) gcReferences() (cacheReferences, error) {
	refs := cacheReferences{actions: make(map[string]bool), discoveries: make(map[string]bool)}
	checked := make(map[string]bool)
	err := walkFiles(s.diagnostics(""), func(path string, entry fs.DirEntry) error {
		if !isMappingName(entry.Name()) {
			return nil
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			// 读取失败不能证明记录已损坏，未知引用仍可能保护有效内容，此轮需保守保留。
			// A read error does not prove corruption; unknown references may protect live content, so retain conservatively.
			refs.unreadable = true
			refs.warnings = append(refs.warnings, fmt.Sprintf("Cannot read action diagnostic record %s (%v). Retaining action cache mappings and content objects.", path, err))
			return nil
		}
		var record diagnosticRecord
		if json.Unmarshal(data, &record) != nil || !s.validDiagnostic(path, record) {
			refs.corrupt = append(refs.corrupt, path)
			return nil
		}
		id := pathID(record.Workspace)
		missing, ok := checked[id]
		if !ok {
			info, statErr := os.Stat(record.Workspace)
			// 仅当路径明确不存在或已变成非目录时才视作失效；权限错误等暂态故障保守保留引用。
			// Treat a workspace as stale only when missing or no longer a directory; preserve references on transient/permission errors.
			missing = errors.Is(statErr, os.ErrNotExist) || statErr == nil && !info.IsDir()
			if statErr != nil && !missing {
				refs.warnings = append(refs.warnings, fmt.Sprintf("Cannot inspect workspace %s (%v). Retaining its action cache references.", record.Workspace, statErr))
			}
			checked[id] = missing
		}
		if missing {
			refs.stale = append(refs.stale, path)
			return nil
		}
		for _, action := range []diagnosticAction{record.Current, record.Previous} {
			if action.Key != "" {
				refs.actions[action.Key] = true
			}
			if action.Discovery != "" {
				refs.discoveries[action.Discovery] = true
			}
		}
		return nil
	})
	return refs, err
}

// validDiagnostic 核对记录所在目录、文件名和内部摘要格式，
// 防止其他工作区的文件被误当作本地引用。
// validDiagnostic verifies a diagnostic record's parent directory, filename, and digest formats so foreign files cannot pose as local references.
func (s store) validDiagnostic(path string, record diagnosticRecord) bool {
	if !filepath.IsAbs(record.Workspace) || pathID(filepath.Dir(path)) != pathID(s.diagnostics(record.Workspace)) {
		return false
	}
	if filepath.Base(path) != digestName(record.identity())+".json" {
		return false
	}
	for _, action := range []diagnosticAction{record.Current, record.Previous} {
		if action.Key != "" && !validDigest(action.Key) || action.Discovery != "" && !validDigest(action.Discovery) {
			return false
		}
	}
	return true
}

// quarantineDiagnostics 将已确认损坏的诊断移入本轮独立的隔离目录。逐项报告移动失败，
// 保留无法处理的原文件。
// quarantineDiagnostics moves confirmed corrupt diagnostic files into a fresh quarantine directory, reporting per-file failures while leaving unmovable files in place.
func (s store) quarantineDiagnostics(paths []string) (moved, warnings []string) {
	if len(paths) == 0 {
		return nil, nil
	}
	root := filepath.Join(s.dir, "diagnostics", "quarantine")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, []string{fmt.Sprintf("cannot create a quarantine directory for %d corrupt action diagnostic records (%v)", len(paths), err)}
	}
	dir, err := os.MkdirTemp(root, "actions-")
	if err != nil {
		return nil, []string{fmt.Sprintf("cannot create a quarantine directory for %d corrupt action diagnostic records (%v)", len(paths), err)}
	}
	for _, path := range paths {
		// 拼入工作区目录摘要前缀，防止不同工作区的同名记录在扁平隔离目录中相互覆盖。
		// Prefix with the workspace directory digest so same-named records from different workspaces do not collide in the flat quarantine folder.
		name := filepath.Base(filepath.Dir(path)) + "-" + filepath.Base(path)
		if err := platform.Rename(path, filepath.Join(dir, name)); err != nil {
			warnings = append(warnings, fmt.Sprintf("cannot quarantine corrupt action diagnostic record %s (%v)", path, err))
			continue
		}
		moved = append(moved, path)
	}
	if len(moved) == 0 {
		_ = platform.Remove(dir)
	}
	return moved, warnings
}

// agedActionLocks 只在动作锁目录的直接子项中筛选过期且名称符合动作摘要的锁文件。
// agedActionLocks selects expired digest-named lock files located directly under the actions lease directory.
func agedActionLocks(cacheDir string, before time.Time) ([]string, error) {
	dir := filepath.Join(cacheDir, "leases", "actions")
	var paths []string
	err := walkFiles(dir, func(path string, entry fs.DirEntry) error {
		name, found := strings.CutSuffix(entry.Name(), ".lock")
		if filepath.Dir(path) != dir || !found || !validDigest(digestPrefix+name) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().Before(before) {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

// isMappingName 要求索引文件名由完整的小写十六进制摘要及 JSON 扩展名组成。
// isMappingName requires an index filename to be a full lowercase hex digest followed by ".json".
func isMappingName(name string) bool {
	return strings.HasSuffix(name, ".json") && validDigest(digestPrefix+strings.TrimSuffix(name, ".json"))
}

// walkFiles 对尚未创建的缓存子目录按空目录处理。只访问普通文件，其他遍历错误继续向上传递。
// walkFiles treats a missing cache subdirectory as empty, visits only regular files, and propagates all other walk errors.
func walkFiles(dir string, visit func(string, fs.DirEntry) error) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if path == dir && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			return visit(path, entry)
		}
		return nil
	})
}
