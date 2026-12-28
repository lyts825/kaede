// 本文件实现可恢复、受布局校验保护的缓存清空流程，并兼容旧版 0.2.0 锁文件读者。
// This file implements recoverable, layout-validated cache purging compatible with legacy 0.2.0 lock readers.

package platform

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 清理暂存区与所有权标记使用固定的版本化名称，以便中断后识别未完成的操作。
// 暂存区位于缓存根目录下以保证重命名同卷原子；标记文件为零字节常规文件，防止误删无关目录。
// Fixed versioned names let interrupted purges be recognized for recovery.
// Keeping the stage inside the cache root ensures atomic same-volume renames; the zero-byte marker guards ownership.
const (
	// purgeStageName 是同卷清理暂存目录名。
	// purgeStageName is the same-volume staging directory name used during purge.
	purgeStageName = ".kaede-purge-v1"
	// purgeMarkerName 是证明暂存目录归 kaede 清理流程所有的零字节标记文件名。
	// purgeMarkerName is the zero-byte marker filename proving ownership of the purge stage directory.
	purgeMarkerName = ".kaede-cache-purge-v1.owner"
)

// purgeEntry 保存已识别条目的原始名称和类型。删除时据此选择目录清理器或单文件删除。
// purgeEntry records the original name and type of a recognized entry so deletion picks the right remover.
type purgeEntry struct {
	// name 是条目在磁盘上的原始名称（保留大小写）。
	// name is the entry's original on-disk name with case preserved.
	name string
	// dir 为 true 表示条目为目录，应通过目录清理器删除。
	// dir is true when the entry is a directory requiring the directory remover.
	dir bool
}

// purgePlan 区分仍在使用位置的条目与上次已移入暂存区的条目，
// 同时记录旧版锁文件和暂存区是否存在。
// purgePlan separates live entries from previously staged ones and tracks legacy lock and stage presence.
type purgePlan struct {
	// live 位于缓存根目录，detached 位于 purgeStageName 内。
	// live entries reside in the cache root; detached entries reside inside purgeStageName.
	live, detached []purgeEntry
	// legacy 表示存在旧版 cache-operation.lock；staged 表示存在暂存目录。
	// legacy reports whether cache-operation.lock exists; staged reports whether the stage directory exists.
	legacy, staged bool
}

// purgeFileLease 将释放文件锁与移除锁文件分开，只有全部缓存清理成功后才移除旧锁文件。
// purgeFileLease separates releasing the file lock from unlinking it so the legacy lock is removed only after cleanup succeeds.
type purgeFileLease struct {
	// close 释放锁并关闭句柄；remove 在清理完成后删除旧锁文件。
	// close releases the lock handle; remove deletes the legacy lock file after purging completes.
	close, remove func() error
}

// PurgeCache 清空现有缓存但保留根目录，同时协调当前读者和仍使用 0.2.0 锁文件的读者。
// dryRun 只检查和计数，busy 表示租约竞争。remove 负责删除已移入暂存区的目录，
// 包括已封存的源码。
// It empties the cache while keeping the root directory, coordinating both current readers and legacy 0.2.0 lock readers.
// dryRun inspects and counts without modifying state; busy indicates lease contention; remove deletes staged directories including sealed sources.
func PurgeCache(ctx context.Context, cacheDir string, dryRun bool, remove func(string) error) (count int, busy bool, resultErr error) {
	// 阶段 1：校验根目录安全性并取得目录租约，串行化并发清理及新版命令的准入阶段。
	// Phase 1: Validate root safety and acquire the directory lease to serialize concurrent purges and new command admissions.
	root, exists, err := purgeRoot(cacheDir)
	if err != nil || !exists {
		return 0, false, err
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	admit, acquired, err := TryDirectoryLease(root)
	if err != nil || !acquired {
		return 0, err == nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, admit()) }()
	// 阶段 2：首次只读扫描；若为空则直接返回，若无旧锁则先校验布局再碰锁文件，
	// 避免对包含未知条目的目录留下新建锁文件副作用。
	// Phase 2: Initial read-only scan; return early if empty, or validate layout before touching the lock file when no legacy lock exists.
	plan, err := inspectPurge(root)
	if err != nil {
		return 0, false, err
	}
	if !plan.legacy && !plan.staged && len(plan.live) == 0 {
		return 0, false, nil
	}
	if !dryRun && remove == nil {
		return 0, false, errors.New("cache directory remover is missing")
	}
	hadLegacy := plan.legacy
	if !hadLegacy {
		if err := plan.validate(root); err != nil {
			return 0, false, err
		}
	}
	// 阶段 3：独占锁定旧版 cache-operation.lock（预演模式下不创建缺失文件）。
	// Phase 3: Exclusively lock legacy cache-operation.lock (without creating it during dryRun).
	lease, busy, err := tryPurgeFileLease(filepath.Join(root, cacheLeaseName), dryRun)
	if err != nil || busy {
		return 0, busy, err
	}
	if lease != nil {
		defer func() { resultErr = errors.Join(resultErr, lease.close()) }()
	}
	// 阶段 4：旧版 kaede 可能在只读预检与取得文件锁之间改动缓存。持有目录租约并处理旧版锁后重新检查，
	// 再决定清理范围。
	// Phase 4: Re-inspect after holding both the directory lease and legacy lock in case an older kaede modified the cache in between.
	plan, err = inspectPurge(root)
	if err != nil {
		return 0, false, err
	}
	if err := plan.validate(root); err != nil {
		return 0, false, err
	}
	count = len(plan.live) + len(plan.detached)
	if hadLegacy {
		count++
	}
	if dryRun {
		return count, false, nil
	}
	// 阶段 5：先完成上次中断的清理，避免新旧两批同名条目在同一个暂存目录中冲突；
	// 再将当前存活条目移入暂存区并删除。
	// Phase 5: Finish any interrupted purge first to prevent name collisions in the stage directory,
	// then detach live entries into the stage directory and delete them.
	stage := filepath.Join(root, purgeStageName)
	if plan.staged {
		if err := clearPurgeStage(ctx, stage, plan.detached, remove); err != nil {
			return 0, false, err
		}
	}
	if len(plan.live) != 0 {
		if err := detachCacheEntries(ctx, root, stage, plan.live); err != nil {
			return 0, false, err
		}
		if err := clearPurgeStage(ctx, stage, plan.live, remove); err != nil {
			return 0, false, err
		}
	}
	// 解除旧锁文件的名称后，0.2.0 读者可能立即创建新锁并进入下一轮操作。因此必须先清完旧数据。
	// Once the legacy lock name is unlinked, 0.2.0 readers may create a new lock immediately, so old data must be gone first.
	if err := lease.remove(); err != nil {
		return 0, false, err
	}
	return count, false, nil
}

// validate 分别按缓存布局验证原位置和暂存区中的内容，任一处存在未知条目都停止清理。
// It validates the cache layout in both the root and stage directories, aborting if either holds unrecognized entries.
func (p purgePlan) validate(root string) error {
	if err := validateNamespaces(root, p.live); err != nil {
		return err
	}
	return validateNamespaces(filepath.Join(root, purgeStageName), p.detached)
}

// purgeRoot 解析待清理路径并排除文件系统根、系统目录、用户目录和非普通目录。
// 缓存尚未创建时直接返回不存在。
// It resolves the target path and rejects filesystem roots, system/user directories, and linked or non-directory paths;
// a missing cache directory simply returns exists=false.
func purgeRoot(path string) (string, bool, error) {
	if path == "" {
		return "", false, errors.New("cache directory is empty")
	}
	root, err := filepath.Abs(path)
	if err != nil {
		return "", false, err
	}
	if filepath.Dir(root) == root {
		return "", false, fmt.Errorf("refusing to purge filesystem root %s", root)
	}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return root, false, nil
	}
	if err != nil {
		return "", false, err
	}
	if !info.IsDir() || !plainPurgeEntry(root) {
		return "", false, fmt.Errorf("refusing to purge a linked or non-directory cache at %s", root)
	}
	home, _ := os.UserHomeDir()
	cache, _ := os.UserCacheDir()
	config, _ := os.UserConfigDir()
	protected := []string{home, cache, config, os.TempDir(), filepath.VolumeName(root) + string(filepath.Separator)}
	if runtime.GOOS == "windows" {
		for _, name := range []string{"SystemRoot", "ProgramFiles", "ProgramFiles(x86)", "ProgramData", "PUBLIC"} {
			protected = append(protected, os.Getenv(name))
		}
	} else {
		protected = append(protected, "/bin", "/dev", "/etc", "/home", "/opt", "/proc", "/run", "/sbin", "/sys", "/usr", "/var", "/Applications", "/Library", "/System", "/Users")
	}
	// 按文件系统身份比较受保护目录，避免同一目录的其他路径写法绕过保护。
	// Compare protected directories by filesystem identity (os.SameFile) so alternate spellings cannot bypass the guard.
	for _, dir := range protected {
		if dir != "" {
			if other, err := os.Stat(dir); err == nil && os.SameFile(info, other) {
				return "", false, fmt.Errorf("refusing to purge system or user directory %s", root)
			}
		}
	}
	return root, true, nil
}

// inspectPurge 只读扫描顶层条目，分离旧版锁、可恢复的暂存区和待移出的缓存内容。
// 意外名称或类型会中止操作。
// It scans top-level entries read-only to classify the legacy lock, recoverable stage directory, and live cache entries;
// unexpected names or types abort the purge.
func inspectPurge(root string) (purgePlan, error) {
	var plan purgePlan
	entries, err := os.ReadDir(root)
	if err != nil {
		return plan, err
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		switch purgeEntryName(entry.Name()) {
		case cacheLeaseName:
			if !entry.Type().IsRegular() || !plainPurgeEntry(path) {
				return plan, fmt.Errorf("unsafe cache lock %s", path)
			}
			plan.legacy = true
		case purgeStageName:
			if !entry.IsDir() || !plainPurgeEntry(path) {
				return plan, fmt.Errorf("unsafe cache purge stage %s", path)
			}
			plan.staged = true
			plan.detached, err = inspectPurgeStage(path)
			if err != nil {
				return plan, err
			}
		default:
			item, err := cachePurgeEntry(root, entry)
			if err != nil {
				return plan, err
			}
			plan.live = append(plan.live, item)
		}
	}
	return plan, nil
}

// inspectPurgeStage 允许刚创建的空暂存区。非空时必须存在零字节常规标记文件，
// 剩余条目也须符合缓存布局。
// It allows a newly created empty stage; a non-empty stage must contain the zero-byte regular marker file
// and only recognized cache entries.
func inspectPurgeStage(dir string) ([]purgeEntry, error) {
	entries, err := os.ReadDir(dir)
	// 允许空暂存区（上次在创建目录后、写入标记前中断）。
	// Allow an empty stage directory (interrupted after mkdir and before writing the marker).
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	// 非空暂存区必须持有零字节常规标记文件，确认其由 kaede 清理流程创建。
	// A non-empty stage must hold a zero-byte regular marker file confirming kaede created it.
	marker := filepath.Join(dir, purgeMarkerName)
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 0 || !plainPurgeEntry(marker) {
		return nil, fmt.Errorf("unrecognized cache purge stage %s", dir)
	}
	var result []purgeEntry
	for _, entry := range entries {
		if purgeEntryName(entry.Name()) == purgeMarkerName {
			continue
		}
		item, err := cachePurgeEntry(dir, entry)
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}

// cachePurgeEntry 按名称和类型共同识别缓存顶层目录或锁文件，
// 拒绝把未知的用户内容加入清理计划。
// It recognizes top-level cache directories and lock files by both name and type,
// refusing to add unknown user content to the purge plan.
func cachePurgeEntry(root string, entry fs.DirEntry) (purgeEntry, error) {
	path := filepath.Join(root, entry.Name())
	if plainPurgeEntry(path) {
		switch purgeEntryName(entry.Name()) {
		case "actions", "action-cas", "discovery", "diagnostics", "leases", "registry", "toolchains", "tool-tmp", "zig",
			"variants", "envs", "msvc-toolchains":
			if entry.IsDir() {
				return purgeEntry{name: entry.Name(), dir: true}, nil
			}
		case "action-store.lock":
			if entry.Type().IsRegular() {
				return purgeEntry{name: entry.Name()}, nil
			}
		}
	}
	return purgeEntry{}, fmt.Errorf("refusing to purge unrecognized cache entry %s", path)
}

// validateNamespaces 逐一检查各缓存目录的直接子项，
// 名称、类型和链接属性均符合约定后才能移动。
// It validates every direct child of each cache namespace directory for expected name, type, and non-link status.
func validateNamespaces(root string, entries []purgeEntry) error {
	for _, entry := range entries {
		if !entry.dir {
			continue
		}
		dir := filepath.Join(root, entry.name)
		children, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, child := range children {
			path := filepath.Join(dir, child.Name())
			if !cacheNamespaceChild(purgeEntryName(entry.name), purgeEntryName(child.Name()), child) || !plainPurgeEntry(path) {
				return fmt.Errorf("refusing to purge unrecognized cache entry %s", path)
			}
		}
	}
	return nil
}

// cacheNamespaceChild 按各缓存子系统的实际布局识别哈希目录、锁文件和中断操作可能留下的过渡名称。
// It recognizes hash directories, lock files, and transient names left by interrupted operations for each cache subsystem.
func cacheNamespaceChild(namespace, name string, child fs.DirEntry) bool {
	switch namespace {
	case "actions":
		return child.IsDir() && (name == "sha256" || name == "conflicts")
	case "action-cas", "discovery", "variants":
		return child.IsDir() && name == "sha256"
	case "envs":
		if !child.IsDir() {
			return child.Type().IsRegular() && (name == "registry.json" || name == "registry.lock")
		}
		// 临时环境目录固定为 "ephemeral-" 后接 16 位小写十六进制标识。
		// Ephemeral environment directories always match "ephemeral-" followed by a 16-char lowercase hex ID.
		key, found := strings.CutPrefix(name, "ephemeral-")
		return found && isHexCacheID(key, 16)
	case "diagnostics":
		return child.IsDir() && (name == "actions" || name == "quarantine")
	case "leases":
		return child.IsDir() && name == "actions"
	case "registry":
		if child.IsDir() {
			switch name {
			case "archives", "current", "downloads", "metadata", "mirrors", "port-archives", "ports", "prebuilt", "proofs", "sdk", "snapshots", "sources", "workspace-refs":
				return true
			}
			return false
		}
		// 接受原子写入中断残留的 ".kaede-write-<纯数字>" 临时文件。
		// Accept ".kaede-write-<digits>" temp files left by interrupted atomic writes.
		id, temporary := strings.CutPrefix(name, ".kaede-write-")
		return child.Type().IsRegular() && (name == "legacy-objects.json" || name == "legacy-inventory.lock" ||
			temporary && id != "" && strings.Trim(id, "0123456789") == "")
	case "toolchains", "msvc-toolchains":
		// 对象目录名为 64 位 SHA-256 十六进制（可带 .pending/.previous/.pruning 过渡后缀）；锁文件为 64 位十六进制加 .lock。
		// Object directories are 64-char SHA-256 hex IDs (optionally with .pending/.previous/.pruning); locks append .lock.
		id := strings.TrimSuffix(name, ".lock")
		if id == name && child.IsDir() {
			for _, suffix := range []string{".pending", ".previous", ".pruning"} {
				id = strings.TrimSuffix(id, suffix)
			}
			return isHexCacheID(id, 64)
		}
		return id != name && child.Type().IsRegular() && isHexCacheID(id, 64)
	case "zig":
		// 同时兼容 64 位与 16 位十六进制目录名及其 .pruning 清理中状态。
		// Accept both 64-char and 16-char hex directory names, with optional .pruning suffix.
		id := strings.TrimSuffix(name, ".pruning")
		return child.IsDir() && (isHexCacheID(id, 64) || isHexCacheID(id, 16))
	case "tool-tmp":
		return child.IsDir() || child.Type().IsRegular()
	default:
		return false
	}
}

// isHexCacheID 同时检查标识符长度和小写十六进制字符集，
// 防止把普通同名后缀文件当作缓存对象。
// It verifies both exact length and lowercase hexadecimal characters to avoid matching ordinary files.
func isHexCacheID(name string, size int) bool {
	return len(name) == size && strings.Trim(name, "0123456789abcdef") == ""
}

// purgeEntryName 在 Windows 上忽略大小写比较已知名称。
// 实际移动和删除仍使用遍历时取得的原名称。
// It lowercases names for comparison on Windows while actual moves and deletions keep the original entry names.
func purgeEntryName(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(name)
	}
	return name
}

// detachCacheEntries 先创建并同步所有权标记，再逐项把内容移进同一缓存根下的暂存区。
// 操作中断后可根据两侧实际条目继续清理。
// It creates and syncs the ownership marker before moving entries into the same-root stage directory,
// allowing interrupted purges to resume from whichever side holds each entry.
func detachCacheEntries(ctx context.Context, root, stage string, entries []purgeEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return err
	}
	// 先刷盘零字节标记文件并同步暂存目录，保证移动任一条目之前中断恢复都能验证暂存区归属。
	// Flush the zero-byte marker and sync the stage directory before moving any entry so recovery can verify ownership.
	marker, err := os.OpenFile(filepath.Join(stage, purgeMarkerName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(marker.Sync(), marker.Close(), syncDirectory(stage)); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		from, to := filepath.Join(root, entry.name), filepath.Join(stage, entry.name)
		// 目录使用禁止替换的 publishDirectoryStage（兼容 Windows 目录移动的短暂占用重试），普通文件直接 Rename。
		// Directories use non-replacing publishDirectoryStage (retrying transient Windows locks); regular files use Rename.
		if entry.dir {
			if err := publishDirectoryStage(from, to); err != nil {
				return err
			}
			if err := syncRename(from, to); err != nil {
				return err
			}
		} else if err := Rename(from, to); err != nil {
			return err
		}
	}
	return nil
}

// clearPurgeStage 仅删除计划中已移出的条目并核实它们确实消失。确认没有意外剩余内容后，
// 最后移除标记和暂存目录。
// It deletes only planned staged entries, verifies each is gone, confirms no unexpected entries remain,
// and finally removes the marker and stage directory.
func clearPurgeStage(ctx context.Context, stage string, entries []purgeEntry, remove func(string) error) error {
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(stage, entry.name)
		if entry.dir {
			if err := remove(path); err != nil {
				return err
			}
		} else if err := Remove(path); err != nil {
			return err
		}
		// 删除后用 Lstat 复核目标已彻底消失，防止静默残留。
		// Re-check with Lstat after deletion to confirm the entry is completely gone.
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cache purge entry remains at %s: %v", path, err)
		}
	}
	// 再次扫描暂存区确认仅剩标记文件（若存在），确保不会删除期间混入的未知条目。
	// Re-scan the stage directory so only the marker file (if present) remains and no unexpected entry is removed.
	remaining, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, entry := range remaining {
		if purgeEntryName(entry.Name()) != purgeMarkerName {
			return fmt.Errorf("unexpected entry %s in cache purge stage", filepath.Join(stage, entry.Name()))
		}
	}
	if err := Remove(filepath.Join(stage, purgeMarkerName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return Remove(stage)
}
