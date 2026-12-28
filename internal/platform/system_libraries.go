// system_libraries.go 提供系统库名称校验以及 WASI 静态库与 Windows 系统 DLL 的白名单判断。
// system_libraries.go provides system library name validation and allowlists
// for WASI static libraries and Windows system DLLs.

package platform

import (
	"regexp"
	"strings"
)

// systemLibraryName 限制系统库标识符的首字符和后续字符，
// 排除路径分隔符及以短横线开头的选项。
// systemLibraryName restricts the leading and subsequent characters of a system
// library identifier, rejecting path separators and leading-dash flags.
var systemLibraryName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)

// ParseSystemLibrary 去掉可选的 sys: 前缀，验证名称字符及末尾句点。
// 拒绝末尾句点以避免与不带尾点的名称产生歧义或被平台路径规则折叠。
// 调用方应先检查返回的布尔值，再将名称传入链接阶段。
// ParseSystemLibrary strips an optional sys: prefix and validates allowed
// characters and the absence of a trailing dot (which could alias or be folded
// by platform path rules). Callers must check the returned bool before passing
// the name to linking.
func ParseSystemLibrary(value string) (string, bool) {
	value = strings.TrimPrefix(value, "sys:")
	return value, systemLibraryName.MatchString(value) && !strings.HasSuffix(value, ".")
}

// WASISystemLibrary 只允许固定版本 WASI 系统根目录提供的静态库。
// 模拟库在应用内实现相关接口，不授予宿主进程访问权，pthread 仅供线程目标使用。
// WASISystemLibrary allows only static libraries supplied by the pinned WASI
// sysroot. Emulated libraries implement their APIs inside the module without
// granting host access, and pthread is allowed only for the threads target.
func WASISystemLibrary(target, name string) bool {
	if !IsWASI(target) {
		return false
	}
	switch name {
	case "c", "m", "wasi-emulated-getpid", "wasi-emulated-mman", "wasi-emulated-process-clocks", "wasi-emulated-signal":
		return true
	case "pthread":
		// 单线程 wasm32-wasip1 目标不提供线程支持，仅多线程目标允许链接 pthread。
		// Single-threaded wasm32-wasip1 lacks threading support; only the
		// threads target may link pthread.
		return target == WASIThreadsTarget
	}
	return false
}

// WindowsSystemDLL 忽略大小写匹配已知系统 DLL 与 API 集名称。
// 未列入清单的依赖需要由上层继续检查。
// WindowsSystemDLL performs a case-insensitive lookup against known Windows
// system DLLs and API set names. Dependencies outside this list must be checked
// by higher layers.
func WindowsSystemDLL(name string) bool {
	switch strings.ToLower(name) {
	case "advapi32.dll", "bcrypt.dll", "cfgmgr32.dll", "combase.dll", "comctl32.dll", "comdlg32.dll",
		"credui.dll", "crypt32.dll", "cryptui.dll", "d2d1.dll", "d3d11.dll", "d3d12.dll", "dnsapi.dll",
		"dwmapi.dll", "dwrite.dll", "dxgi.dll", "gdi32.dll", "hid.dll", "imm32.dll", "iphlpapi.dll",
		"kernel32.dll", "kernelbase.dll", "mpr.dll", "msimg32.dll", "msvcrt.dll", "mswsock.dll", "netapi32.dll",
		"normaliz.dll", "ntdll.dll", "ole32.dll", "oleaut32.dll", "propsys.dll", "psapi.dll", "rasapi32.dll",
		"rpcrt4.dll", "secur32.dll", "sensapi.dll", "setupapi.dll", "shcore.dll", "shell32.dll", "shlwapi.dll",
		"ucrtbase.dll", "user32.dll", "userenv.dll", "uxtheme.dll", "version.dll", "winhttp.dll", "wininet.dll",
		"winmm.dll", "wintrust.dll", "ws2_32.dll", "wtsapi32.dll",
		"api-ms-win-core-console-l1-1-0.dll", "api-ms-win-core-datetime-l1-1-0.dll", "api-ms-win-core-debug-l1-1-0.dll",
		"api-ms-win-core-errorhandling-l1-1-0.dll", "api-ms-win-core-fibers-l1-1-0.dll", "api-ms-win-core-fibers-l1-1-1.dll",
		"api-ms-win-core-file-l1-1-0.dll", "api-ms-win-core-file-l1-2-0.dll", "api-ms-win-core-file-l2-1-0.dll",
		"api-ms-win-core-handle-l1-1-0.dll", "api-ms-win-core-heap-l1-1-0.dll", "api-ms-win-core-interlocked-l1-1-0.dll",
		"api-ms-win-core-kernel32-legacy-l1-1-1.dll", "api-ms-win-core-libraryloader-l1-1-0.dll", "api-ms-win-core-localization-l1-2-0.dll",
		"api-ms-win-core-memory-l1-1-0.dll", "api-ms-win-core-namedpipe-l1-1-0.dll", "api-ms-win-core-processenvironment-l1-1-0.dll",
		"api-ms-win-core-processthreads-l1-1-0.dll", "api-ms-win-core-processthreads-l1-1-1.dll", "api-ms-win-core-profile-l1-1-0.dll",
		"api-ms-win-core-rtlsupport-l1-1-0.dll", "api-ms-win-core-string-l1-1-0.dll", "api-ms-win-core-synch-l1-1-0.dll",
		"api-ms-win-core-synch-l1-2-0.dll", "api-ms-win-core-sysinfo-l1-1-0.dll", "api-ms-win-core-sysinfo-l1-2-0.dll",
		"api-ms-win-core-timezone-l1-1-0.dll", "api-ms-win-core-util-l1-1-0.dll",
		"api-ms-win-crt-conio-l1-1-0.dll", "api-ms-win-crt-convert-l1-1-0.dll",
		"api-ms-win-crt-environment-l1-1-0.dll", "api-ms-win-crt-filesystem-l1-1-0.dll",
		"api-ms-win-crt-heap-l1-1-0.dll", "api-ms-win-crt-locale-l1-1-0.dll",
		"api-ms-win-crt-math-l1-1-0.dll", "api-ms-win-crt-multibyte-l1-1-0.dll",
		"api-ms-win-crt-private-l1-1-0.dll", "api-ms-win-crt-process-l1-1-0.dll",
		"api-ms-win-crt-runtime-l1-1-0.dll", "api-ms-win-crt-stdio-l1-1-0.dll",
		"api-ms-win-crt-string-l1-1-0.dll", "api-ms-win-crt-time-l1-1-0.dll",
		"api-ms-win-crt-utility-l1-1-0.dll":
		return true
	default:
		return false
	}
}
