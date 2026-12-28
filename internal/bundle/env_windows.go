// env_windows.go 在 Windows 宿主上直接向操作系统查询受控的系统搜索路径。
// env_windows.go queries Windows system APIs directly for a controlled DLL search PATH.

package bundle

import winapi "golang.org/x/sys/windows"

// systemSearchPath 从操作系统查询系统目录和 Windows 根目录，忽略调用方传入的 SystemRoot。
//
// systemSearchPath queries the OS for System32 and the Windows directory, ignoring any
// caller-supplied SystemRoot value.
func systemSearchPath(_ string) string {
	// 避免从宿主 PATH 引入私有编译器或 DLL 目录。首项查询失败时保留空搜索路径。
	// Avoid inheriting private compiler or DLL directories from the host PATH; return empty if the first query fails.
	sys, err := winapi.GetSystemDirectory()
	if err != nil {
		return ""
	}
	root, err := winapi.GetSystemWindowsDirectory()
	if err != nil {
		return sys
	}
	return sys + ";" + root
}
