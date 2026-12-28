// glue.go 生成 CMake 工具链文件与共享 SDK 消费适配文件。
// glue.go generates the CMake toolchain file and shared SDK consumer glue files.

package env

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/platform"
	"kaede/internal/sdkglue"
)

// writeGlue 在环境的 lib 目录生成工具链入口和组件适配文件，
// 共用 SDK 的别名、版本和依赖处理规则。
// writeGlue writes the toolchain entry point and component adapter files under the environment's lib directory,
// reusing SDK rules for aliases, versions, and dependencies.
func writeGlue(root string, m envshim.Metadata, install envshim.Installation) error {
	write := func(name, text string) error {
		return platform.WriteFile(filepath.Join(root, "lib", filepath.FromSlash(name)), []byte(text), 0o644)
	}
	if err := write("cmake/kaede-toolchain.cmake", cmakeToolchain(m)); err != nil {
		return err
	}
	return sdkglue.Generate(install.Components, write)
}

// cmakeToolchain 生成 CMake 工具链文件，从脚本所在目录定位当前环境，
// 设置编译器、包查找路径及目标运行库选项。
// cmakeToolchain generates a CMake toolchain file that locates the environment relative to the script,
// configuring compilers, package lookup paths, and target runtime options.
func cmakeToolchain(m envshim.Metadata) string {
	var b strings.Builder
	// 工具链文件固定位于 lib/cmake/kaede-toolchain.cmake，向上两级即环境根目录，支持整体搬移。
	// The toolchain file always lives at lib/cmake/kaede-toolchain.cmake, two levels below the root, making the environment relocatable.
	b.WriteString("get_filename_component(_kaede_env \"${CMAKE_CURRENT_LIST_DIR}/../..\" ABSOLUTE)\n")
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
		// Visual Studio 生成器会忽略外部 CMAKE_C/CXX_COMPILER 缓存项并自行探测 MSBuild 工具集。
		// Visual Studio generators ignore external CMAKE_C/CXX_COMPILER cache entries and probe MSBuild toolsets instead.
		b.WriteString("if(CMAKE_GENERATOR MATCHES \"Visual Studio\")\n  message(FATAL_ERROR \"Use Ninja or MinGW Makefiles with a Kaede environment\")\nendif()\n")
	}
	for _, item := range []struct{ variable, program string }{
		{"CMAKE_C_COMPILER", "cc"}, {"CMAKE_CXX_COMPILER", "c++"}, {"CMAKE_AR", "ar"},
		{"CMAKE_RANLIB", "ranlib"}, {"PKG_CONFIG_EXECUTABLE", "pkg-config"},
	} {
		fmt.Fprintf(&b, "set(%s \"${_kaede_env}/bin/%s%s\" CACHE FILEPATH \"kaede environment\")\n", item.variable, item.program, suffix)
	}
	b.WriteString("list(PREPEND CMAKE_PREFIX_PATH \"${_kaede_env}\")\nset(CMAKE_FIND_PACKAGE_PREFER_CONFIG ON)\n")
	// 严格隔离在 CMake 配置期也覆写 pkg-config 搜索变量，防止外部子进程绕过激活脚本。
	// Under strict isolation, override pkg-config variables during CMake configure as well so subprocesses cannot bypass activation scripts.
	if m.Isolation == "strict" {
		b.WriteString("set(ENV{PKG_CONFIG_LIBDIR} \"${_kaede_env}/lib/pkgconfig\")\nunset(ENV{PKG_CONFIG_PATH})\n")
	}
	// MSVC 目标补充资源编译器、清单工具、CRT 运行库策略和显式三元组。
	// For MSVC targets, add the resource compiler, manifest tool, CRT runtime policy, and explicit target triples.
	if m.Target == model.MSVCTarget {
		b.WriteString("set(CMAKE_RC_COMPILER \"${_kaede_env}/bin/rc.exe\" CACHE FILEPATH \"kaede environment\")\nset(CMAKE_MT \"${_kaede_env}/bin/mt.exe\" CACHE FILEPATH \"kaede environment\")\n")
		value := map[string]string{"MT": "MultiThreaded", "MD": "MultiThreadedDLL", "MDd": "MultiThreadedDebugDLL"}[m.CRT]
		fmt.Fprintf(&b, "set(CMAKE_MSVC_RUNTIME_LIBRARY %q)\n", value)
		b.WriteString("set(CMAKE_C_COMPILER_TARGET x86_64-pc-windows-msvc)\nset(CMAKE_CXX_COMPILER_TARGET x86_64-pc-windows-msvc)\n")
	}
	// WASI 交叉编译使用静态库试编译，在此结束以免追加仅适用于宿主的动态装载设置。
	// WASI cross-compilation uses static library try-compiles and returns early to omit host-only dynamic loading settings.
	if model.IsWASI(m.Target) {
		b.WriteString("set(CMAKE_SYSTEM_NAME Generic)\nset(CMAKE_SYSTEM_PROCESSOR wasm32)\nset(CMAKE_TRY_COMPILE_TARGET_TYPE STATIC_LIBRARY)\nset(CMAKE_EXECUTABLE_SUFFIX_C .wasm)\nset(CMAKE_EXECUTABLE_SUFFIX_CXX .wasm)\n")
		return b.String()
	}
	if runtime.GOOS != "windows" {
		b.WriteString("list(APPEND CMAKE_BUILD_RPATH \"${_kaede_env}/lib\")\n")
	}
	if m.Toolchain.Flavor == "zig" {
		// 较新的 CMake 把驱动识别为 Clang 后会请求链接依赖文件，
		// Zig 0.14 的链接驱动无法接收该参数。
		// Newer CMake versions detect the driver as Clang and request linker dependency files,
		// which Zig 0.14's link driver does not accept.
		b.WriteString("set(CMAKE_LINK_DEPENDS_USE_LINKER FALSE)\n")
	}
	// Linux 共享 C++ 运行库模式下跳过默认 libstdc++/libc++，显式绑定环境自带的 libcpx-cxx.so。
	// In Linux shared C++ runtime mode, skip default libstdc++/libc++ and link the environment's libcpx-cxx.so explicitly.
	if runtime.GOOS == "linux" && m.CXXRuntime == "shared" {
		b.WriteString("if(EXISTS \"${_kaede_env}/lib/libcpx-cxx.so\")\n  foreach(_type EXE SHARED)\n    string(APPEND CMAKE_${_type}_LINKER_FLAGS_INIT \" -nostdlib++ \\\"${_kaede_env}/lib/libcpx-cxx.so\\\"\")\n  endforeach()\nendif()\n")
	}
	// Windows GNU 静态 C++ 运行库模式需同时向编译和可执行链接传入 -static。
	// Windows GNU static C++ runtime mode passes -static to both compilation and executable linking flags.
	if m.Target == model.WindowsTarget && m.CXXRuntime == "static" {
		b.WriteString("string(APPEND CMAKE_CXX_FLAGS_INIT \" -static -Wno-unused-command-line-argument\")\nstring(APPEND CMAKE_EXE_LINKER_FLAGS_INIT \" -static\")\n")
	}
	// 仅警告构建类型差异而不中止配置，允许用户出于调试目的覆盖 CMAKE_BUILD_TYPE。
	// Warn rather than abort on build-type mismatch so users can override CMAKE_BUILD_TYPE for debugging.
	fmt.Fprintf(&b, "string(TOLOWER \"${CMAKE_BUILD_TYPE}\" _kaede_type)\nif(_kaede_type AND NOT _kaede_type STREQUAL %q)\n  message(WARNING \"CMAKE_BUILD_TYPE differs from the Kaede environment configuration\")\nendif()\n", strings.ToLower(m.Profile))
	return b.String()
}
