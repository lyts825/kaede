//go:build !windows

// 本文件在非 Windows 平台上透传原始进程路径，无需创建短路径别名。
// This file passes process paths through unchanged on non-Windows platforms where no short aliases are needed.

package platform

// executableProcessPath 让可执行文件与工作目录共用宿主的路径处理规则。
// It delegates executable path handling to ShortProcessPath so executables and working directories share rules.
func executableProcessPath(path, root string) (string, func() error, error) {
	return ShortProcessPath(path, root)
}

// ShortProcessPath 直接返回原始路径。当前平台无需创建启动别名，也无需额外清理。
// It returns the original path unchanged because this platform needs no launch alias or cleanup.
func ShortProcessPath(path, _ string) (string, func() error, error) {
	return path, nil, nil
}
