// clang_linux_target.go 配置 Windows 发行版原生 Clang 交叉编译 Linux 目标时的默认驱动参数与链接输入顺序。
// clang_linux_target.go configures default driver flags and link input ordering for cross-compiling Linux targets with the native Clang shipped on Windows.

package toolchain

import (
	"path/filepath"
	"slices"
)

// linuxDriverDefaults 让 Windows 发行版中的原生 Clang 沿用 MinGW 的 AppContainer，
// 在其中交叉编译 Linux 目标。头文件和链接输入均取自固定的系统根目录。
// linuxDriverDefaults configures the native Clang in the Windows release to reuse MinGW's AppContainer
// for cross-compiling Linux targets, taking headers and link inputs from a pinned sysroot.
func (t *Tools) linuxDriverDefaults() {
	sys := filepath.Join(t.Root, "sysroot")
	lib := filepath.Join(sys, "lib")
	// 资源目录与链接器路径对应随 Windows 发行包一起分发的 Clang 23 与 lld。
	// Resource dir and linker paths point to the Clang 23 and lld bundled in the Windows distribution.
	t.ClangResourceDir = filepath.Join(t.Root, "lib", "clang", "23")
	t.Linker = filepath.Join(t.Root, "bin", "ld.lld.exe")
	driver := func(prefix []string, cxx bool) []string {
		// 禁用默认系统头文件搜索并固定 __GLIBC_MINOR__=17，使编译期看到的 API 与链接期 glibc 2.17 存根一致。
		// Disable default system header search and pin __GLIBC_MINOR__=17 so compile-time APIs match the glibc 2.17 link stubs.
		flags := append(slices.Clone(prefix), "--sysroot="+sys, "-nostdinc", "-resource-dir="+t.ClangResourceDir, "-D__GLIBC_MINOR__=17", "-Wno-unused-command-line-argument")
		add := func(path string) { flags = append(flags, "-isystem", path) }
		// C++ 在 Clang 内建头文件和 glibc 头文件之前搜索 libc++ 与 libc++abi，
		// 并显式选择与预编译目标库一致的 ABI、串行 PSTL 后端与无可见性/可用性注解配置。
		// For C++, search libc++ and libc++abi before Clang builtins and glibc headers,
		// explicitly matching the prebuilt target libraries' ABI, serial PSTL backend, and disabled visibility/availability annotations.
		if cxx {
			flags = append(flags, "-D_LIBCPP_DISABLE_VISIBILITY_ANNOTATIONS", "-D_LIBCPP_HAS_NO_VENDOR_AVAILABILITY_ANNOTATIONS", "-D_LIBCXXABI_DISABLE_VISIBILITY_ANNOTATIONS", "-D_LIBCPP_PSTL_BACKEND_SERIAL", "-D_LIBCPP_ABI_VERSION=1", "-D_LIBCPP_ABI_NAMESPACE=__1", "-D_LIBCPP_HARDENING_MODE=_LIBCPP_HARDENING_MODE_NONE")
			add(filepath.Join(lib, "libcxx", "include"))
			add(filepath.Join(lib, "libcxxabi", "include"))
		}
		// 后续按 Clang 内建头 -> glibc 架构/通用/内核头 -> libunwind 的固定顺序追加系统搜索目录。
		// Append remaining system include directories in fixed order: Clang builtins -> glibc arch/generic/kernel headers -> libunwind.
		add(filepath.Join(t.ClangResourceDir, "include"))
		for _, dir := range []string{"x86_64-linux-gnu", "generic-glibc", "x86-linux-any", "any-linux-any"} {
			add(filepath.Join(lib, "libc", "include", dir))
		}
		add(filepath.Join(lib, "libunwind", "include"))
		return flags
	}
	t.CCArgs = driver(t.CCArgs, false)
	t.CXXArgs = driver(t.CXXArgs, true)
}

// LinuxLinkInputs 复现 Zig 面向 glibc 2.17 的链接输入顺序。
// 这里的 glibc 共享对象只提供链接期符号，不能随应用分发。
// LinuxLinkInputs reproduces Zig's link input order targeting glibc 2.17.
// The glibc shared objects here only supply link-time symbols and must not be redistributed with applications.
func (t *Tools) LinuxLinkInputs(shared, staticCXX bool) []string {
	// 禁用默认库并关闭 build-id 以保持产物可复现；--allow-shlib-undefined 匹配仅靠链接存根解析的动态库语义。
	// Disable default libs and build-id for reproducible outputs; --allow-shlib-undefined matches stub-based shared library resolution.
	flags := []string{"-nostdlib", "-Wl,--as-needed", "-Wl,--allow-shlib-undefined", "-Wl,--build-id=none"}
	add := func(names ...string) {
		for _, name := range names {
			flags = append(flags, filepath.Join(t.Root, "sysroot", "lib", name))
		}
	}
	// 只有可执行文件需要指定动态加载器和进程启动对象，构建共享库时省略这两项。
	// Only executables require an explicit dynamic linker and startup object; omit both when linking shared libraries.
	if !shared {
		flags = append(flags, "-no-pie", "-Wl,--dynamic-linker=/lib64/ld-linux-x86-64.so.2")
		add("crt1.o")
	}
	// 静态链接 C++ 运行库时按 libc++abi、libc++、libunwind 的固定顺序加入。
	// When statically linking the C++ runtime, append libc++abi, libc++, and libunwind in fixed order.
	if staticCXX {
		add("libc++abi.a", "libc++.a", "libunwind.a")
	}
	// glibc 存根后附带 libc_nonshared.a 和 libcompiler_rt.a，补齐静态胶水符号与编译器内建函数。
	// Follow glibc stubs with libc_nonshared.a and libcompiler_rt.a to supply static glue symbols and compiler builtins.
	add("libm.so.6", "libpthread.so.0", "libc.so.6", "libdl.so.2", "librt.so.1", "libld.so.2", "libutil.so.1", "libresolv.so.2", "libc_nonshared.a", "libcompiler_rt.a")
	return flags
}
