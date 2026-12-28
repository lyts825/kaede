//go:build !windows

// 本文件实现非 Windows 平台上的源码只读权限设置、校验以及基于 os.Root 的安全缓存清理。
// This file implements source read-only protection, verification, and os.Root-based safe cache cleanup on non-Windows platforms.

package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// setSourceProtection 根据封存状态设置源码权限。解除封存时仅给所有者补回写入位。
// setSourceProtection applies POSIX mode bits according to seal state, restoring only the owner write bit when unsealing.
func setSourceProtection(path string, mode fs.FileMode, seal bool) error {
	want := protectedSourceMode(mode)
	if !seal {
		want |= 0o200
	}
	return os.Chmod(path, want)
}

// verifySourceProtection 要求权限与按类型推导出的只读模式一致，
// 同时拒绝 setuid、setgid 和粘滞位。
// verifySourceProtection requires permissions to match the expected read-only mode for the entry type
// and rejects setuid, setgid, and sticky bits.
func verifySourceProtection(path string, mode fs.FileMode) error {
	if mode.Perm() != protectedSourceMode(mode) || mode&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		return fmt.Errorf("source protection changed at %q", path)
	}
	return nil
}

// verifySourceEnvelope 在此平台无需检查 Windows 对象外层的访问控制表，
// 源码内容和只读权限由树扫描验证。
// verifySourceEnvelope is a no-op on non-Windows platforms because there is no outer Windows ACL to check;
// contents and read-only bits are verified during tree scanning.
func verifySourceEnvelope(string) error { return nil }

// openTree 拒绝误用仅为 Windows 设计的句柄保留流程，其他宿主通过常规目录接口读取清单。
// openTree rejects accidental use of the Windows-only handle-pinning flow; other hosts read manifests via normal directory APIs.
func (*sourcePins) openTree(string) ([]byte, *os.File, error) {
	return nil, nil, fmt.Errorf("source pins are only used on Windows")
}

// scanTree 提示调用方改用通用的封存目录扫描，此平台不使用 Windows 文件句柄保护。
// scanTree directs callers to the generic sealed-directory scan since Windows handle pinning is unused here.
func (*sourcePins) scanTree(*os.File) (tree, error) {
	return nil, fmt.Errorf("source pins are only used on Windows")
}

// removeCacheTree 先打开父目录根，后续递归只通过相对该根的条目名称访问缓存子树。
// removeCacheTree opens the parent directory as an os.Root so all recursive operations stay scoped relative to it.
func removeCacheTree(path string) error {
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer parent.Close()
	return removeCacheEntry(parent, filepath.Base(path))
}

// removeCacheEntry 非目录条目直接移除。对真实目录先确认打开前后文件身份一致，
// 再补齐所有者权限并自底向上清理子项。
// removeCacheEntry unlinks non-directory entries directly. For real directories it confirms file identity
// before and after opening, restores owner permissions, and removes children bottom-up.
func removeCacheEntry(parent *os.Root, name string) error {
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// 非目录条目（包括符号链接）直接删除而不递归进入，避免沿链接清理外部路径。
	// Remove non-directory entries (including symlinks) directly without descending so external paths are never touched.
	if !info.IsDir() {
		return parent.Remove(name)
	}
	// 通过相对父根打开子目录并用 SameFile 核对身份，防止检查与删除之间发生目录替换。
	// Open the subdirectory relative to the parent root and verify identity with SameFile to prevent swaps between check and delete.
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("cache directory changed: %q", dir.Name())
	}
	// 已封存目录默认只有 0o555，清理前补回所有者 0o700 权限以允许移除子项。
	// Sealed directories default to 0o555; restore owner 0o700 bits before removing children.
	if mode := opened.Mode().Perm(); mode&0o700 != 0o700 {
		if err := dir.Chmod(".", mode|0o700); err != nil {
			return err
		}
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := removeCacheEntry(dir, entry.Name()); err != nil {
			return err
		}
	}
	return parent.Remove(name)
}
