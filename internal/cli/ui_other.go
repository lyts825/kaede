//go:build !windows && !linux

// ui_other.go 为非 Windows 且非 Linux 平台提供终端探测与虚拟终端模式的通用回退实现。
//
// ui_other.go provides fallback terminal detection and virtual-terminal mode
// helpers for platforms other than Windows and Linux.

package cli

import "os"

// isConsole 在缺少专用终端探测实现的平台上以字符设备作为近似判断，
// 无法读取文件状态时视为非终端。
//
// isConsole approximates TTY detection on platforms without a dedicated probe
// by checking for a character device, returning false if Stat fails.
func isConsole(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// enableVirtualTerminal 这些平台没有额外的控制台初始化步骤，
// 直接允许调用方使用已选的终端样式。
//
// enableVirtualTerminal requires no extra console initialization on these
// platforms and always allows the caller's chosen terminal styling.
func enableVirtualTerminal(_ *os.File) bool {
	return true
}
