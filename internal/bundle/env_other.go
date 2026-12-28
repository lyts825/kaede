//go:build !windows

// env_other.go 在非 Windows 宿主上构造用于检查 Windows 目标的模拟系统搜索路径。
// env_other.go constructs a simulated Windows system search path on non-Windows hosts
// for checking Windows target environments.

package bundle

import "strings"

// systemSearchPath 在非 Windows 宿主上仅供检查 Windows 目标的搜索路径，
// 不在该宿主启动 Windows 进程。
//
// systemSearchPath derives a Windows system PATH from root solely for inspecting Windows
// target environments on non-Windows hosts; no Windows process is launched here.
func systemSearchPath(root string) string {
	root = strings.TrimRight(root, `\/`)
	// 要求传入合法的 Windows 盘符根（如 C:\Windows），拒绝含分隔符、空字节或引号的值。
	// Require a valid Windows drive-rooted path (e.g. C:\Windows), rejecting separators, NULs, or quotes.
	if len(root) < 3 || root[1] != ':' || root[2] != '\\' || strings.ContainsAny(root, ";\x00\"") {
		return ""
	}
	return root + `\System32;` + root
}
