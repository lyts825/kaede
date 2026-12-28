// gc.go 负责在独占租约保护下回收过期的工具链快照与对应的 Zig 缓存目录。
// gc.go reclaims expired toolchain snapshots and their associated Zig cache directories under exclusive lease protection.

package toolchain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"kaede/internal/platform"
)

// ZigCacheDir 按工具链身份划分受相同租约保护的 Zig 缓存。非标准摘要形式的 ID 先散列，
// 避免直接作为目录名。
// ZigCacheDir partitions the Zig cache under the same lease by toolchain identity, hashing non-digest IDs
// so they are never used directly as directory names.
func (tools *Tools) ZigCacheDir(cacheDir string) string {
	identity := tools.ID
	if !validDigest(identity) {
		hash := sha256.Sum256([]byte(identity))
		identity = hex.EncodeToString(hash[:])
	}
	return filepath.Join(cacheDir, "zig", identity)
}

// Prune 使用与安装流程相同的独占租约回收过期工具链和 Zig 缓存。
// 旧版进程未必在整个构建期间持锁，因此保留无法证明使用该协议的目录。
// Prune reclaims expired toolchains and Zig caches using the same exclusive lease as installation.
// Directories that cannot prove compliance with the lease protocol are preserved for older processes.
func Prune(cacheDir string, cutoff time.Time, dryRun bool) (string, error) {
	return PruneWithProtected(cacheDir, cutoff, dryRun, nil)
}

// PruneWithProtected 合并工具链与 Zig 缓存中出现的摘要，跳过受保护和当前发行版的身份。
// 按稳定顺序处理其余条目，汇总回收数量与各项失败。
// PruneWithProtected unions identities across toolchain and Zig caches, skipping protected and current-release entries,
// processes remaining entries in deterministic order, and returns a summary report plus joined errors.
func PruneWithProtected(cacheDir string, cutoff time.Time, dryRun bool, protected map[string]bool) (string, error) {
	if cacheDir == "" {
		return "", errors.New("toolchain cache path is empty")
	}
	toolBase, zigBase := filepath.Join(cacheDir, "toolchains"), filepath.Join(cacheDir, "zig")
	identities := make(map[string]bool)
	legacy := 0
	for _, base := range []string{toolBase, zigBase} {
		exists, err := platform.DirectoryExists(base)
		if err != nil {
			return "", err
		}
		if !exists {
			continue
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			// 剥离上次中断回收留下的 .pruning 后缀，把残留待删目录归并到同一身份下统一处理。
			// Strip any leftover .pruning suffix from an interrupted prune so the staged directory is grouped under its identity.
			identity := strings.TrimSuffix(entry.Name(), ".pruning")
			if validDigest(identity) {
				identities[identity] = true
			} else if base == zigBase && len(identity) == 16 && strings.Trim(identity, "0123456789abcdef") == "" {
				// 旧版 Zig 缓存仅使用 16 位十六进制前缀命名且不受租约保护，只计数保留不回收。
				// Legacy Zig caches named with 16-hex prefixes lack lease protection; count and keep them.
				legacy++
			}
		}
	}
	var result pruneResult
	var failures error
	// 按摘要字典序遍历，保证日志报告和回收行为在不同运行间确定一致。
	// Iterate in sorted digest order for deterministic logs and reclamation behavior across runs.
	for _, identity := range slices.Sorted(maps.Keys(identities)) {
		// 外部环境显式保护的身份直接跳过，不计入当前发行保留数。
		// Skip identities explicitly protected by the caller without counting them as current releases.
		if protected[identity] {
			continue
		}
		if identity == bundleSHA256 || identity == crossRelease.digest {
			result.current++
			continue
		}
		tools := filepath.Join(toolBase, identity)
		zig := filepath.Join(zigBase, identity)
		// 单个身份失败不中断其余条目的回收，汇总所有错误一并返回。
		// Failure on one identity does not abort remaining entries; join and return all errors together.
		if err := result.pruneIdentity(tools, zig, identity, cutoff, dryRun); err != nil {
			failures = errors.Join(failures, fmt.Errorf("prune toolchain %s: %w", identity, err))
		}
	}
	action := "Reclaimed"
	if dryRun {
		action = "Would reclaim"
	}
	report := fmt.Sprintf("%s toolchains: %d, Zig caches: %d. Retained current releases: %d, active leases: %d, legacy directories without declared build leases: %d.",
		action, result.tools, result.zig, result.current, result.active, result.legacy+legacy)
	return report, failures
}

// pruneResult 分别统计工具链、Zig 缓存以及因当前版本、活动租约和旧版布局而保留的数量。
// pruneResult tallies reclaimed toolchains and Zig caches plus entries kept due to current release, active leases, or legacy layout.
type pruneResult struct {
	// tools 与 zig 为已回收（预演模式下为预计回收）的目录数；
	// current、active、legacy 分别为因当前发行版、存在活动租约及旧版/未声明租约而保留的数量。
	// tools and zig count reclaimed (or would-reclaim in dry-run) directories;
	// current, active, and legacy count entries preserved as current release, actively leased, or legacy/unleased.
	tools, zig, current, active, legacy int
}

// pruneIdentity 非阻塞地尝试取得单个身份的独占锁，按完成标记时间判断是否过期。
// 只有对应工具链已不存在或本轮会回收时，才考虑删除 Zig 缓存。
// pruneIdentity non-blockingly tries to acquire an exclusive lease for one identity and checks expiration via the ready marker timestamp.
// The paired Zig cache is considered for removal only if the toolchain directory is absent or reclaimed in this pass.
func (r *pruneResult) pruneIdentity(tools, zig, identity string, cutoff time.Time, dry bool) error {
	lock := tools + ".lock"
	info, err := os.Lstat(lock)
	// 缺少租约文件说明目录来自未采用租约协议的旧版本，保守保留以免误删仍在使用的工具链。
	// Missing lock file means the directory predates the lease protocol; keep it conservatively to avoid deleting active tools.
	if errors.Is(err, os.ErrNotExist) {
		r.legacy++
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("lease path %s is not a regular file", lock)
	}
	// 非阻塞获取独占锁；若任一构建读锁或安装写锁正被持有则直接计入 active 并跳过。
	// Acquire the exclusive lease without blocking; skip and count as active if any build or install lock is held.
	release, acquired, err := platform.TryLeaseFile(lock, platform.ExclusiveLease)
	if err != nil {
		return err
	}
	if !acquired {
		r.active++
		return nil
	}
	defer release()

	hasTools, err := platform.DirectoryExists(tools)
	if err != nil {
		return err
	}
	if hasTools {
		// 完成标记与租约标记必须同时匹配当前摘要，否则视为归属不明的旧目录予以保留。
		// Both ready and lease markers must match the current digest; otherwise treat as an unowned legacy directory and keep it.
		if !published(tools, identity) || !marker(tools, leaseName, identity+"\n") {
			r.legacy++
			return nil
		}
		// 以完成标记 .kaede-complete 的修改时间作为最近使用时间（每次校验打开都会刷新）。
		// Use the modification time of the ready marker (.kaede-complete) as last-used time (refreshed on every verified open).
		used, err := os.Stat(filepath.Join(tools, readyName))
		if err != nil {
			return err
		}
		if used.ModTime().Before(cutoff) {
			if err := removeDirectory(tools, dry); err != nil {
				return err
			}
			r.tools++
			hasTools = false
		}
	}
	// 只有工具链目录原本不存在或已在上面被判定回收时，才继续检查对应的 Zig 缓存目录。
	// Inspect the paired Zig cache only when the toolchain directory was already absent or reclaimed above.
	if !hasTools {
		hasZig, err := platform.DirectoryExists(zig)
		if err != nil {
			return err
		}
		if hasZig {
			used, err := os.Stat(zig)
			if err != nil {
				return err
			}
			if used.ModTime().Before(cutoff) {
				if err := removeDirectory(zig, dry); err != nil {
					return err
				}
				r.zig++
			}
		}
	}
	if !dry {
		// 回收后仍保留同一路径的租约文件，避免并发进程为同一摘要分别持有新旧文件上的锁。
		// Keep the lease file path after pruning so concurrent processes never lock distinct old/new inodes for the same digest.
		return errors.Join(platform.RemoveAll(tools+".pruning"), platform.RemoveAll(zig+".pruning"))
	}
	return nil
}

// removeDirectory 先移除上次遗留的待删目录，再将正式目录改名后递归删除。
// 预演时不触碰文件系统。
// removeDirectory clears any leftover staging directory, renames the live directory aside, and removes it recursively.
// It makes no filesystem changes during dry runs.
func removeDirectory(directory string, dry bool) error {
	if dry {
		return nil
	}
	// 先整体改名为 .pruning 再递归删除，防止删除中途被中断时正式路径残留半删除状态。
	// Rename atomically to .pruning before recursive removal so an interrupted delete never leaves a half-removed live path.
	pending := directory + ".pruning"
	if err := platform.RemoveAll(pending); err != nil {
		return err
	}
	if err := platform.Rename(directory, pending); err != nil {
		return err
	}
	return platform.RemoveAll(pending)
}
