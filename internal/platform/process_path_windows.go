// 本文件在 Windows 上为过长或不可直接解析的启动路径创建临时目录联接或符号链接别名。
// This file creates temporary directory junction or symlink aliases on Windows for overly long or unresolvable launch paths.

package platform

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// ShortProcessPath 为过长的启动路径创建临时目录别名，不移动任何实际内容。
// 即使带有 Win32 扩展路径前缀，CreateProcessW 也可能拒绝过长的工作目录。
// It creates a temporary directory alias for an overly long launch path without moving files;
// CreateProcessW may still reject long working directories even with the Win32 extended-length prefix.
func ShortProcessPath(path, root string) (string, func() error, error) {
	if pathLength(path) < maxProcessPath {
		return path, nil, nil
	}
	return aliasProcessPath(path, root)
}

// maxProcessPath 为启动路径预留的长度边界，以 UTF-16 代码单元计（低于 Win32 MAX_PATH 260，
// 给 CreateProcessW 和目录接口预留余量）。
// maxProcessPath is the launch path limit in UTF-16 code units, below Win32 MAX_PATH (260)
// to leave headroom for CreateProcessW and directory APIs.
const maxProcessPath = 248

// executableProcessPath 除长度外还检查工具根能否逐级解析，必要时用临时别名启动程序。
// Beyond checking length, it verifies whether the tool root can be resolved step by step and aliases it if not.
func executableProcessPath(path, root string) (string, func() error, error) {
	if root != "" {
		// Windows 可以打开挂载路径，但联接中记录的目标不一定能按路径解析，
		// 直接用这种写法启动 LLVM 工具可能失败。
		// Windows can open mounted paths whose junction target cannot be resolved cleanly,
		// which may cause launching LLVM tools directly under that path to fail.
		if _, err := filepath.EvalSymlinks(root); err != nil {
			if info, statErr := os.Stat(root); statErr == nil && info.IsDir() {
				return aliasProcessPath(path, root)
			}
		}
	}
	return ShortProcessPath(path, root)
}

// aliasProcessPath 将根目录映射到短路径并保留根下的相对结构。
// 确认路径没有逃出根目录后才创建别名，返回的清理函数只删除别名及其临时父目录。
// It maps root to a short alias while preserving the relative path beneath it, refusing paths
// outside root. The returned cleanup removes only the alias and its temporary parent directory.
func aliasProcessPath(path, root string) (string, func() error, error) {
	if root == "" {
		root = filepath.Dir(path)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", nil, err
	}
	rel, err := filepath.Rel(root, path)
	// 拒绝经由 ".." 或跨卷跳出 alias root 的路径。
	// Reject paths that escape alias root via ".." or cross-volume references.
	if err != nil || !filepath.IsLocal(rel) {
		return "", nil, fmt.Errorf("process path %q is outside alias root %q", path, root)
	}
	parent, err := shortProcessTemp(rel, maxProcessPath)
	if err != nil {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			// 末级目录名本身过长时，直接为该目录创建别名，省去相对路径后缀。
			// When the target directory name itself is too long, alias it directly to drop the relative suffix.
			root, rel = path, "."
			parent, err = shortProcessTemp(rel, maxProcessPath)
		}
	}
	if err != nil {
		return "", nil, fmt.Errorf("cannot create a short process path for %s: %w", path, err)
	}
	alias := filepath.Join(parent, "d")
	if err := createDirectoryAlias(alias, root); err != nil {
		return "", nil, errors.Join(fmt.Errorf("alias process directory %s: %w", root, err), Remove(parent))
	}
	return filepath.Join(alias, rel), func() error {
		// 须先移除联接 alias 再删除空父目录 parent，并保留两步清理错误。
		// Remove the junction alias before removing its empty parent directory, joining both errors.
		return errors.Join(Remove(alias), Remove(parent))
	}, nil
}

// shortProcessTemp 从宿主临时目录及用户目录中选择可写且足够短的位置，
// 创建后还要按解析出的真实路径复核长度。
// It picks a writable, sufficiently short directory from temp and user locations and re-checks
// the length against the resolved real path after creation.
func shortProcessTemp(suffix string, limit int) (string, error) {
	temp := os.TempDir()
	// 经清理的环境可能没有 TEMP 或用户配置变量，
	// GetTempPath 会退回通常不可写的 Windows 系统目录。
	// Sanitized environments may lack TEMP or profile vars, causing GetTempPath to fall back
	// to the usually non-writable Windows system directory.
	local, _ := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, windows.KF_FLAG_DEFAULT)
	profile, _ := windows.KnownFolderPath(windows.FOLDERID_Profile, windows.KF_FLAG_DEFAULT)
	system, _ := windows.GetWindowsDirectory()
	candidates := []string{temp}
	if local != "" {
		candidates = append(candidates, filepath.Join(local, "Temp"), local)
	}
	candidates = append(candidates, profile)
	var errs error
	for _, dir := range candidates {
		// 为 MkdirTemp 最多十位的十进制随机后缀预留空间。
		// Reserve room for MkdirTemp's up-to-10-digit decimal suffix.
		if dir == "" || strings.EqualFold(filepath.Clean(dir), filepath.Clean(system)) ||
			pathLength(filepath.Join(dir, "kaede-1234567890", "d", suffix)) >= limit {
			continue
		}
		path, err := os.MkdirTemp(dir, "kaede-")
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		// 解析真实路径后再复核长度，防止候选临时目录本身是指向更长位置的联接。
		// Re-check length after resolving symlinks/junctions in case the temp root points to a longer path.
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil && pathLength(filepath.Join(resolved, "d", suffix)) < limit {
			return resolved, nil
		}
		errs = errors.Join(errs, err, Remove(path))
	}
	return "", errors.Join(errors.New("no writable short Windows temporary directory"), errs)
}

// pathLength 按 Windows API 使用的 UTF-16 代码单元计数，
// 避免把 UTF-8 字节数误当作路径长度。
// It counts UTF-16 code units as used by Windows APIs rather than UTF-8 byte lengths.
func pathLength(path string) int {
	return len(utf16.Encode([]rune(path)))
}

// createDirectoryAlias 创建指向现有目录的别名。若设置联接失败，移除为其创建的空目录。
// It creates a directory alias pointing to target, removing the newly created empty directory if junction setup fails.
func createDirectoryAlias(alias, target string) error {
	// UNC 目标需要目录符号链接。本地目录可用 NTFS 联接，无需符号链接特权。
	// UNC targets require a directory symlink; local directories use NTFS junctions without symlink privilege.
	if strings.HasPrefix(target, `\\?\UNC\`) {
		target = `\\` + target[len(`\\?\UNC\`):]
	} else {
		target = strings.TrimPrefix(target, `\\?\`)
	}
	name, err := windowsPath(alias)
	if err != nil {
		return err
	}
	if strings.HasPrefix(target, `\\`) {
		dest, err := windowsPath(target)
		if err != nil {
			return err
		}
		// 允许在启用开发者模式时无需管理员特权创建符号链接。
		// Allow creating symlinks without elevation when Developer Mode is enabled.
		const allowUnprivilegedCreate = 0x2 // SYMBOLIC_LINK_FLAG_ALLOW_UNPRIVILEGED_CREATE
		return windows.CreateSymbolicLink(name, dest, windows.SYMBOLIC_LINK_FLAG_DIRECTORY|allowUnprivilegedCreate)
	}
	if err := os.Mkdir(alias, 0o700); err != nil {
		return err
	}
	if err := setDirectoryJunction(name, target); err != nil {
		return errors.Join(err, Remove(alias))
	}
	return nil
}

// setDirectoryJunction 将新目录设置为指向本地目标的联接，
// 写入前检查重解析缓冲区是否超过系统上限。
// It configures a new directory as an NTFS junction to target, checking the reparse buffer size limit first.
func setDirectoryJunction(name *uint16, target string) error {
	substitute, err := windows.UTF16FromString(`\??\` + target)
	if err != nil {
		return err
	}
	// REPARSE_DATA_BUFFER（MOUNT_POINT_REPARSE_BUFFER）小端二进制布局：
	//   [0..3]   ReparseTag           = IO_REPARSE_TAG_MOUNT_POINT
	//   [4..5]   ReparseDataLength    = len(data)-8（不含前 8 字节公共头）
	//   [6..7]   Reserved             = 0
	//   [8..9]   SubstituteNameOffset = 0（相对 PathBuffer 起点，单位字节）
	//   [10..11] SubstituteNameLength = 2*(len(substitute)-1)（不含结尾 NUL）
	//   [12..13] PrintNameOffset      = 2*len(substitute)
	//   [14..15] PrintNameLength      = 0（空显示名，末尾多分配的 2 字节存放其 NUL 终止符）
	//   [16..]   PathBuffer           = UTF-16 "\??\<target>\0\0"
	// Little-endian binary layout of REPARSE_DATA_BUFFER (MOUNT_POINT_REPARSE_BUFFER):
	//   [0..3]   ReparseTag           = IO_REPARSE_TAG_MOUNT_POINT
	//   [4..5]   ReparseDataLength    = len(data)-8 (excluding the 8-byte common header)
	//   [6..7]   Reserved             = 0
	//   [8..9]   SubstituteNameOffset = 0 (bytes from start of PathBuffer)
	//   [10..11] SubstituteNameLength = 2*(len(substitute)-1) (excluding trailing NUL)
	//   [12..13] PrintNameOffset      = 2*len(substitute)
	//   [14..15] PrintNameLength      = 0 (empty print name; extra 2 trailing bytes hold its NUL)
	//   [16..]   PathBuffer           = UTF-16 "\??\<target>\0\0"
	const headerSize = 16
	data := make([]byte, headerSize+2*len(substitute)+2)
	if len(data) > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return fmt.Errorf("process directory is too long for a junction")
	}
	binary.LittleEndian.PutUint32(data[0:], windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(data[4:], uint16(len(data)-8))
	binary.LittleEndian.PutUint16(data[10:], uint16(2*(len(substitute)-1)))
	binary.LittleEndian.PutUint16(data[12:], uint16(2*len(substitute)))
	for i, word := range substitute {
		binary.LittleEndian.PutUint16(data[headerSize+2*i:], word)
	}
	// 以重解析点与备份语义打开空目录并写入 FSCTL_SET_REPARSE_POINT 控制码。
	// Open the empty directory with reparse/backup flags and apply FSCTL_SET_REPARSE_POINT.
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	var returned uint32
	err = windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &data[0], uint32(len(data)), nil, 0, &returned, nil)
	return errors.Join(err, windows.CloseHandle(h))
}
