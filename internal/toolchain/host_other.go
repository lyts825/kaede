//go:build !linux && !windows

// host_other.go 为非 Linux、非 Windows 宿主提供空的运行库兼容检查实现。
// host_other.go provides a no-op host runtime compatibility check on non-Linux, non-Windows platforms.

package toolchain

// checkHost 在其他宿主上不额外探测系统运行库。目标是否受支持由打开工具链的入口判断。
// checkHost performs no extra system runtime probing on other hosts; target support is decided by the toolchain open entry point.
func checkHost(*index) error {
	return nil
}
