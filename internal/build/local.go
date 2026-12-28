// local.go 负责本机 GNU（GCC/Clang）与 cl.exe 驱动的能力校验及 cl.exe 编译参数映射。
// local.go handles capability validation for local GNU (GCC/Clang) and cl.exe drivers and maps
// build settings to cl.exe compiler flags.

package build

import (
	"cmp"
	"fmt"
	"slices"

	"kaede/internal/toolchain"
)

// validateLocalPlan 提前拒绝本机 GNU 或 CL 驱动无法支持的组合，
// 涵盖 ThinLTO、CPU 选项、ABI 检查、模块和汇编。
// validateLocalPlan eagerly rejects feature combinations unsupported by local GNU or cl.exe drivers,
// including ThinLTO, custom CPU tuning, C ABI checks, C++ modules, and assembly sources.
func validateLocalPlan(t *toolchain.Tools, p *plan) error {
	// 仅约束本机 GNU 或 cl.exe 驱动，受管工具链走各自的能力校验路径。
	// Restrict checks to local GNU or cl.exe drivers; managed toolchains validate their own capabilities.
	if !t.HostGNU() && !t.CL() {
		return nil
	}
	if t.GCC() && p.profile.LTO == "thin" {
		return fmt.Errorf("TARGET_UNSUPPORTED: GCC does not support ThinLTO")
	}
	if t.CL() && p.profile.CPU != "" && p.profile.CPU != "baseline" {
		return fmt.Errorf("TARGET_UNSUPPORTED: cl.exe does not support custom CPU options")
	}
	// C ABI 校验、C++ 模块接口以及 cl.exe 下的汇编源文件均无法由本机驱动直接承担。
	// C ABI witnesses, C++ module interfaces, and assembly sources under cl.exe cannot be handled by local drivers.
	for _, u := range p.units {
		if u.cABI != nil {
			return fmt.Errorf("TARGET_UNSUPPORTED: C ABI verification for %s requires a managed Clang toolchain", u.key)
		}
		for _, src := range u.sources {
			if moduleExtension(src) {
				return fmt.Errorf("MODULE_UNSUPPORTED: module interfaces for %s require a managed Clang toolchain", src)
			}
			lang := sourceLanguage(src)
			if t.CL() && lang != "c" && lang != "c++" {
				return fmt.Errorf("TARGET_UNSUPPORTED: cl.exe does not support assembly source %s", src)
			}
		}
	}
	return nil
}

// clCompileFlags 为原生动作与编译数据库生成同一套 CL 参数，
// 统一语言标准、运行库、诊断和头文件查找顺序。
// clCompileFlags produces a single consistent set of cl.exe flags for both native build actions
// and compile_commands.json, aligning language standards, CRT, diagnostics, and include search order.
func clCompileFlags(opt Options, p *plan, u *unit, source, language string) []string {
	// 先拆出默认包含目录，等加入项目和依赖目录后再追加 VC 和 SDK 的头文件路径。
	// Split out default /I include directories so project and dependency paths precede VC and SDK headers.
	defaults := opt.Tools.CCArgs
	includes := slices.Index(defaults, "/I")
	if includes < 0 {
		includes = len(defaults)
	}
	args := slices.Clone(defaults[:includes])
	// 未显式指定 CRT 时默认采用静态链接运行库 /MT。
	// Default to the statically linked CRT (/MT) when no CRT is explicitly configured.
	args = append(args, "/"+cmp.Or(p.profile.CRT, "MT"))
	if language == "c++" {
		// 强制按 C++ 编译并映射语言标准；C++23/26 统一交给 cl.exe 的 /std:c++latest。
		// Force C++ mode and map the standard; C++23/26 both map to cl.exe's /std:c++latest.
		args = append(args, "/TP")
		switch u.standard {
		case "c++17", "c++20":
			args = append(args, "/std:"+u.standard)
		case "c++23", "c++26":
			args = append(args, "/std:c++latest")
		default:
			args = append(args, "/std:c++14")
		}
		if u.exceptions == nil || *u.exceptions {
			args = append(args, "/EHsc")
		} else {
			// 关闭异常时同时定义 _HAS_EXCEPTIONS=0，防止 MSVC STL 头文件仍假设启用异常。
			// Also define _HAS_EXCEPTIONS=0 when disabling exceptions so MSVC STL headers stay consistent.
			args = append(args, "/EHs-c-", "/D_HAS_EXCEPTIONS=0")
		}
		if u.rtti != nil && !*u.rtti {
			args = append(args, "/GR-")
		}
	} else {
		// 强制按 C 编译；C23 映射到 cl.exe 的 /std:clatest。
		// Force C mode; C23 maps to cl.exe's /std:clatest.
		args = append(args, "/TC")
		switch u.cStandard {
		case "c11", "c17":
			args = append(args, "/std:"+u.cStandard)
		case "c23":
			args = append(args, "/std:clatest")
		}
	}
	// 优化、调试信息和警告级别映射；未指定或调试优化统一关闭优化以免干扰断点调试。
	// Map optimization, debug info, and warning levels; unset or debug optimization disables optimization for debugging.
	switch cmp.Or(u.optimization, p.profile.Optimization) {
	case "", "0", "g":
		args = append(args, "/Od")
	case "s", "z", "1":
		args = append(args, "/O1")
	default:
		args = append(args, "/O2")
	}
	if u.debugInfo != "" && u.debugInfo != "none" {
		// 使用 /Z7 将 CodeView 调试信息直接内嵌进对象文件，不产生共享 PDB。
		// Use /Z7 to embed CodeView debug info directly in object files without generating a shared PDB.
		args = append(args, "/Z7")
	}
	switch u.warnings {
	case "none":
		args = append(args, "/w")
	case "all":
		args = append(args, "/W3")
	case "extra", "pedantic":
		args = append(args, "/W4")
	}
	if u.warningsAsErrors != nil && *u.warningsAsErrors {
		args = append(args, "/WX")
	}
	// 包含搜索顺序：合成源所在单元目录 -> 本地目录 -> 依赖系统目录 -> VC/SDK 默认目录。
	// Include search order: unit directory (for synthetic sources) -> local dirs -> dependency system dirs -> VC/SDK defaults.
	inputs, synthetic := sourceInterface(u, source)
	if synthetic {
		args = append(args, "/I", u.dir)
	}
	for _, dir := range append(inputs.local, inputs.system...) {
		args = append(args, "/I", dir)
	}
	args = append(args, defaults[includes:]...)
	for _, def := range inputs.defines {
		args = append(args, "/D"+def)
	}
	return args
}

// clFlags 识别本包以 /nologo 开头构造的 CL 参数，供包含选项和输出选项选择对应语法。
// clFlags reports whether flags were constructed for cl.exe (prefixed with /nologo) so callers
// can choose MSVC-style include and output flag syntax.
func clFlags(flags []string) bool { return len(flags) > 0 && flags[0] == "/nologo" }

// syntaxOnlyFlag 选择只做语法检查的驱动选项，让本机编译能力探测无需产生对象文件。
// syntaxOnlyFlag returns the driver flag that performs syntax checking without emitting an object file.
func syntaxOnlyFlag(t *toolchain.Tools) string {
	if t.CL() {
		return "/Zs"
	}
	return "-fsyntax-only"
}
