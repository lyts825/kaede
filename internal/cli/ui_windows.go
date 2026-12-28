//go:build windows

// ui_windows.go 提供 Windows 平台的控制台句柄检测与虚拟终端处理启用逻辑。
//
// ui_windows.go provides Windows-specific console handle detection and
// virtual-terminal processing setup.

package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// isConsole 通过读取控制台模式识别 Windows 控制台句柄，重定向的文件或管道会返回失败。
//
// isConsole detects a Windows console handle via GetConsoleMode, which fails
// for redirected files and pipes.
func isConsole(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

// enableVirtualTerminal 在保留现有控制台模式位的前提下启用虚拟终端处理。
// 无法查询或设置模式时通知自动配色逻辑停用颜色。
//
// enableVirtualTerminal enables ENABLE_VIRTUAL_TERMINAL_PROCESSING while
// preserving existing console mode flags, returning false so auto-color disables
// ANSI sequences if querying or updating the mode fails.
func enableVirtualTerminal(f *os.File) bool {
	handle := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
