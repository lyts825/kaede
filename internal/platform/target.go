// target.go 定义受支持的目标三元组常量以及 WASI 检测、内存链接参数和宿主默认目标解析。
// target.go defines supported target triple constants along with WASI
// detection, memory link flags, and default host target resolution.

package platform

import "runtime"

// 统一使用完整目标三元组，区分 Windows 的两种 ABI 和 WASI 的两种线程模型。
// Canonical full target triples distinguish the two Windows ABIs and the two
// WASI threading models.
const (
	// MSVCTarget 表示 Windows MSVC ABI 目标三元组。
	// MSVCTarget identifies the Windows MSVC ABI target triple.
	MSVCTarget = "x86_64-pc-windows-msvc"
	// WindowsTarget 表示 Windows GNU (MinGW) ABI 目标三元组。
	// WindowsTarget identifies the Windows GNU (MinGW) ABI target triple.
	WindowsTarget = "x86_64-w64-windows-gnu"
	// LinuxTarget 表示 Linux x86-64 GNU 目标三元组。
	// LinuxTarget identifies the Linux x86-64 GNU target triple.
	LinuxTarget = "x86_64-unknown-linux-gnu"
	// WASITarget 表示单线程 WASI Preview 1 目标三元组。
	// WASITarget identifies the single-threaded WASI Preview 1 target triple.
	WASITarget = "wasm32-wasip1"
	// WASIThreadsTarget 表示多线程 WASI Preview 1 目标三元组。
	// WASIThreadsTarget identifies the threaded WASI Preview 1 target triple.
	WASIThreadsTarget = "wasm32-wasip1-threads"
)

// IsWASI 识别可由 WASI 运行时执行的单线程及多线程目标，与当前宿主平台无关。
// IsWASI reports whether target is a single-threaded or threaded WASI target
// executable by a WASI runtime, independent of the current host platform.
func IsWASI(target string) bool {
	return target == WASITarget || target == WASIThreadsTarget
}

// WASILinkArgs 统一构建器和编译器代理使用的内存约束。两种目标都限制为最多 64 MiB，
// 线程目标还固定初始页数并导入、导出同一块内存。
// WASILinkArgs returns shared memory linker constraints for both the builder
// and compiler proxy. Both targets cap memory at 64 MiB; the threads target
// additionally fixes the initial memory size and imports/exports shared memory.
func WASILinkArgs(target string) []string {
	switch target {
	case WASIThreadsTarget:
		return []string{"-Wl,--initial-memory=67108864", "-Wl,--max-memory=67108864", "-Wl,--import-memory", "-Wl,--export-memory"}
	case WASITarget:
		return []string{"-Wl,--max-memory=67108864"}
	}
	return nil
}

// HostTarget 返回受支持宿主的默认原生目标。Windows 默认选择 GNU ABI，
// 未支持的系统或架构返回空串。
// HostTarget returns the default native target triple for supported hosts.
// Windows defaults to the GNU ABI; unsupported OS/architecture pairs return "".
func HostTarget() string {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "windows/amd64":
		return WindowsTarget
	case "linux/amd64":
		return LinuxTarget
	default:
		return ""
	}
}
