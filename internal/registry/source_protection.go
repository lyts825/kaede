// 本文件定义跨平台的源码缓存封存、句柄固定集合与安全递归清理辅助函数。
// This file defines cross-platform source cache sealing, handle-pinning collections, and safe recursive cleanup helpers.

package registry

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// sourcePins 汇集构建期间为已验证源码保留的文件和目录句柄，当前只在 Windows 上使用。
// sourcePins collects open file and directory handles holding verified sources during builds (currently used only on Windows).
type sourcePins struct {
	files []*os.File // 已固定的文件与目录句柄列表，按打开顺序保存以便逆序关闭。Pinned file and directory handles stored in open order for reverse closing.
}

// close 按打开顺序的逆序释放句柄，先关闭子项再关闭父目录。允许未启用保护或已清空的集合。
// close releases handles in reverse open order (children before parent directories). Safe on nil or empty sets.
func (p *sourcePins) close() error {
	if p == nil {
		return nil
	}
	var err error
	for _, file := range slices.Backward(p.files) {
		err = errors.Join(err, file.Close())
	}
	p.files = nil
	return err
}

// protectedSourceMode 将目录和可执行文件设为只读可执行，普通数据文件只保留读权限。
// protectedSourceMode maps directories and executables to read-only executable mode (0555) and regular files to read-only (0444).
func protectedSourceMode(mode fs.FileMode) fs.FileMode {
	if mode.IsDir() || mode.Perm()&0o111 != 0 {
		return 0o555
	}
	return 0o444
}

// sealSource 收集实际目录和常规文件，跳过符号链接本身，再应用各平台的只读保护。
// sealSource gathers real directories and regular files (skipping symlinks) and applies platform-specific read-only protection bottom-up.
func sealSource(root string) error {
	// entry 记录待封存条目的路径与原始权限模式。
	// entry records the path and original file mode of an item to be sealed.
	type entry struct {
		path string      // 条目路径。Entry path.
		mode fs.FileMode // 原始文件模式。Original file mode.
	}
	var entries []entry
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return err
		}
		stat, err := d.Info()
		if err != nil {
			return err
		}
		if !stat.IsDir() && !stat.Mode().IsRegular() {
			return fmt.Errorf("unsupported source entry %q", path)
		}
		entries = append(entries, entry{path: path, mode: stat.Mode()})
		return nil
	}); err != nil {
		return err
	}
	// 先封存子项，最后再限制父目录权限，避免提前失去修改子项所需的访问权。
	// Seal children first and restrict parent directories last so child modification permissions are not lost prematurely.
	for _, entry := range slices.Backward(entries) {
		if err := setSourceProtection(entry.path, entry.mode, true); err != nil {
			return fmt.Errorf("seal source entry %q: %w", entry.path, err)
		}
	}
	return nil
}

// removeSourceObject 只清理确认存在的普通源码对象目录，目录已经消失时视为清理成功。
// removeSourceObject deletes an existing regular source object directory, treating absence as success.
func removeSourceObject(dir string) error {
	if err := requireSourceDirectory(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return RemoveCacheTree(dir)
}

// RemoveCacheTree 移除已隔离的缓存子树。调用方必须先确认路径归属或将其移出使用区域。
// 链接只移除条目本身，清理时不能沿链接修改外部对象权限。
// RemoveCacheTree removes an isolated cache subtree. Callers must confirm ownership or move it out of active use first.
// Symlinks are unlinked without following them or altering external target permissions.
func RemoveCacheTree(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// 拒绝把文件系统根目录传给递归删除逻辑。
	// Refuse to pass a filesystem root to recursive deletion.
	if path == filepath.Dir(path) {
		return fmt.Errorf("cannot remove filesystem root %q", path)
	}
	if err := removeCacheTree(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// requireSourceDirectory 通过 Lstat 检查源码缓存路径本身是目录，不接受指向目录的符号链接。
// requireSourceDirectory uses Lstat to ensure the cache path itself is a directory rather than a symlink to one.
func requireSourceDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid source cache directory %q", path)
	}
	return nil
}
