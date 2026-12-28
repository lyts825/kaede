//go:build linux

// ui_posix.go 提供 Linux 平台的终端探测与虚拟终端模式辅助函数。
//
// ui_posix.go provides Linux-specific terminal detection and virtual-terminal
// mode helpers.

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// isConsole 通过终端窗口尺寸查询是否成功识别 Linux 终端，普通文件或管道不支持该查询。
//
// isConsole detects a Linux terminal by querying its window size with TIOCGWINSZ,
// which fails for regular files and pipes.
func isConsole(f *os.File) bool {
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

// enableVirtualTerminal Linux 终端无需额外切换控制台模式，颜色策略仍由调用方决定。
//
// enableVirtualTerminal needs no console mode change on Linux; color policy is
// still determined by the caller.
func enableVirtualTerminal(_ *os.File) bool {
	return true
}
