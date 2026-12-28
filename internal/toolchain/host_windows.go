// host_windows.go 在 Windows 宿主上检查系统版本与 System32 中的通用 C 运行库（UCRT）。
// host_windows.go verifies the OS version and the presence of the system Universal CRT (UCRT) in System32 on Windows hosts.

package toolchain

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// ucrtExport 从 System32 解析 UCRT 的核心导出符号，仅用于存在性探测，
// 避免工作目录或 PATH 中的同名 DLL 影响宿主检查。
// ucrtExport resolves a core UCRT export from System32 purely for presence probing,
// preventing DLLs in the working directory or PATH from affecting the host check.
var ucrtExport = windows.NewLazySystemDLL("ucrtbase.dll").NewProc("__acrt_iob_func")

// checkHost 读取 Windows 实际版本，并以系统 UCRT 的指定导出能否解析来检查运行条件。
// checkHost reads the real Windows OS version and verifies that the required system UCRT export can be resolved.
func checkHost(*index) error {
	// RtlGetVersion 返回真实内核版本，不受进程兼容性清单欺骗。
	// RtlGetVersion returns the actual kernel version, unaffected by process compatibility manifests.
	version := windows.RtlGetVersion()
	return checkWindowsBaseline(version.MajorVersion, version.MinorVersion, version.BuildNumber, ucrtExport.Find)
}

// checkWindowsBaseline 先检查系统发行版本门槛，再单独检查通用 C 运行库，
// 两类不兼容分别报告。
// checkWindowsBaseline enforces the minimum Windows release threshold first and then checks the Universal CRT,
// reporting each incompatibility distinctly.
func checkWindowsBaseline(major, minor, build uint32, checkUCRT func() error) error {
	// 10240 为 Windows 10 正式版（RTM）的构建号，同时覆盖 Windows Server 2016 及更高版本。
	// Build 10240 is Windows 10 RTM, also covering Windows Server 2016 and later releases.
	const windows10RTM = 10240
	if major < 10 || major == 10 && minor == 0 && build < windows10RTM {
		return fmt.Errorf("this toolchain requires Windows 10 or Windows Server 2016 or later. Host version is %d.%d.%d",
			major, minor, build)
	}
	if err := checkUCRT(); err != nil {
		return fmt.Errorf("this toolchain requires the Windows system Universal CRT ucrtbase.dll: %w", err)
	}
	return nil
}
