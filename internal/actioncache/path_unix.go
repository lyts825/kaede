//go:build !windows

// path_unix.go 提供非 Windows 平台上的路径解析、非阻塞依赖打开与打开句柄真实路径校验。
// path_unix.go provides non-Windows path resolution, non-blocking dependency opening, and open-handle canonical path checks.

package actioncache

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// resolvePath 解析搜索根或链接指向的真实位置，供动作边界检查。
// resolvePath resolves the real path of a search root or symlink target for action boundary checks.
func resolvePath(path string) (string, error) {
	return filepath.EvalSymlinks(path)
}

// openDependency 以非阻塞方式打开依赖，随后由调用方检查文件类型。
// openDependency opens a dependency in non-blocking mode so the caller can inspect its file type safely.
func openDependency(path string) (*os.File, error) {
	// 若普通文件被替换为命名管道，同步打开可能在检查类型之前就一直等待写入方。
	// If a regular file was replaced with a named pipe (FIFO), a blocking open could hang before type checks run.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// resolveOpenPath 在 Linux 上优先通过已打开的描述符取得真实路径。
// 遇到删除标记时再次比对文件身份，以区分被删除的文件和名字恰好带有该后缀的文件。
// resolveOpenPath prefers resolving the canonical path via the open descriptor on Linux.
// When encountering a " (deleted)" suffix, it re-checks file identity to distinguish unlinked files from literal names.
func resolveOpenPath(file *os.File, opened os.FileInfo) (string, error) {
	if runtime.GOOS == "linux" {
		// Linux 下读取 /proc/self/fd/<fd> 获取句柄对应的真实路径，避免路径竞争。
		// On Linux, read /proc/self/fd/<fd> to get the descriptor's real path and avoid path races.
		resolved, err := os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(file.Fd()), 10))
		if err == nil && filepath.IsAbs(resolved) {
			if strings.HasSuffix(resolved, " (deleted)") {
				// 核实该路径是否确实是名为 "... (deleted)" 的同一文件，而非已 unlink 的文件。
				// Verify whether the path refers to the same literal "... (deleted)" file rather than an unlinked inode.
				info, err := os.Stat(resolved)
				if err != nil || !os.SameFile(info, opened) {
					return "", os.ErrNotExist
				}
			}
			return filepath.Clean(resolved), nil
		}
	}
	// 无法使用进程文件系统时按原路径解析链接，调用方还会在读取结束后检查路径与句柄是否一致。
	// When procfs is unavailable, resolve symlinks from the original name; callers re-verify identity after reading.
	return resolvePath(file.Name())
}
