// config.go 提供目标平台常量、条件匹配、C++ 标准等级解析及构建配置（Profile）校验与生效逻辑。
// Provides target triple constants, condition matching, C++ standard levels, and profile validation/resolution.

package model

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"kaede/internal/platform"
)

// 复用平台层的目标三元组，让清单条件、求解矩阵与工具链选择使用同一套平台标识。
// Reuse platform-layer target triples so manifest conditions, solver matrices, and toolchain selection share identical IDs.
const (
	// WindowsTarget 为 Windows x86_64 原生工具链默认目标。
	// WindowsTarget is the default Windows x86_64 native toolchain target.
	WindowsTarget = platform.WindowsTarget
	// MSVCTarget 为 Windows x86_64 MSVC ABI 目标（构建工具仍运行于 WindowsTarget 主机）。
	// MSVCTarget is the Windows x86_64 MSVC ABI target (build tools still run on WindowsTarget).
	MSVCTarget = platform.MSVCTarget
	// LinuxTarget 为 Linux x86_64 原生目标。
	// LinuxTarget is the native Linux x86_64 target.
	LinuxTarget = platform.LinuxTarget
	// WASITarget 为单线程 wasm32-wasi 目标。
	// WASITarget is the single-threaded wasm32-wasi target.
	WASITarget = platform.WASITarget
	// WASIThreadsTarget 为启用共享内存线程的 wasm32-wasi 目标。
	// WASIThreadsTarget is the wasm32-wasi target with shared-memory threads enabled.
	WASIThreadsTarget = platform.WASIThreadsTarget
)

// HostTarget 返回当前进程所在主机的平台标识，交叉构建时它与产物平台可能不同。
//
// HostTarget returns the platform triple of the current host process, which may differ
// from the output target during cross-compilation.
func HostTarget() string {
	return platform.HostTarget()
}

// IsWASI 识别单线程和共享内存线程两种 WASI 目标。
//
// IsWASI reports whether target is either the single-threaded or threaded WASI target.
func IsWASI(target string) bool { return platform.IsWASI(target) }

// SupportedTarget 仅接受有明确操作系统映射的目标标识，避免凭字符串片段猜测平台。
//
// SupportedTarget accepts only target triples with an explicit OS mapping, avoiding
// heuristic substring guessing.
func SupportedTarget(triple string) bool {
	return OSForTarget(triple) != ""
}

// DefaultHostForTarget 推导原生目标的默认工具主机。MSVC 是产物的 ABI，
// 工具仍在 Windows 主机上运行。WASI 矩阵行由调用方另行指定原生主机。
//
// DefaultHostForTarget derives the default tool host for native targets. MSVC describes
// the artifact ABI while tools still run on the Windows host; WASI rows specify a native host separately.
func DefaultHostForTarget(target string) string {
	if target == MSVCTarget {
		return WindowsTarget
	}
	return target
}

// OSForTarget 将程序二进制接口不同的同系统目标归到同一个 os 条件，未知目标返回空串。
//
// OSForTarget maps targets of the same operating system with different ABIs to one os
// condition, returning an empty string for unknown triples.
func OSForTarget(triple string) string {
	switch triple {
	case WindowsTarget, MSVCTarget:
		return "windows"
	case LinuxTarget:
		return "linux"
	case WASITarget, WASIThreadsTarget:
		return "wasi"
	default:
		return ""
	}
}

// ArchForTarget 从目标平台取得 arch 条件，交叉编译时不能用当前进程的架构代替。
//
// ArchForTarget derives the arch condition from the target triple rather than the
// current host architecture so cross-compilation behaves accurately.
func ArchForTarget(triple string) string {
	switch triple {
	case WindowsTarget, MSVCTarget, LinuxTarget:
		return "x86_64"
	case WASITarget, WASIThreadsTarget:
		return "wasm32"
	default:
		return ""
	}
}

// MatchesTarget 用同一平台作为主机和目标，适合无需区分构建工具和最终产物的条件。
//
// MatchesTarget evaluates conditions using the same triple as both host and target,
// suitable when build tools and final artifacts share one platform.
func MatchesTarget(when map[string]string, target string) bool {
	return MatchesConditions(when, target, target, nil)
}

// MatchesConditions 要求所有条件同时满足。保留键来自主机和当前依赖或动作的目标，
// 其余值从所选矩阵行读取。
//
// MatchesConditions requires every condition to match. Reserved keys come from the host
// and active dependency or action target; remaining keys are read from the selected matrix row.
func MatchesConditions(when map[string]string, host, target string, conditions map[string]string) bool {
	return MatchesFeatureConditions(when, host, target, conditions, nil)
}

// MatchesFeatureConditions 逐项匹配平台、自定义条件和本包特性。
// 为兼容旧矩阵，行内显式声明的 feature 优先于包的启用特性列表。
//
// MatchesFeatureConditions matches platform, custom, and package feature conditions one
// by one. For compatibility with legacy matrices, an explicit row-level feature takes
// precedence over the package's enabled feature list.
func MatchesFeatureConditions(when map[string]string, host, target string, conditions map[string]string, features []string) bool {
	for key, want := range when {
		var got string
		switch key {
		case "arch":
			got = ArchForTarget(target)
		case "os":
			got = OSForTarget(target)
		case "host":
			got = host
		case "target":
			got = target
		case "feature":
			// 矩阵行显式声明了 feature 键时直接采用该值（包括空值阻止回退），否则再核对启用特性切片。
			// Use an explicitly declared feature key from the matrix row (even if empty, preventing fallback); otherwise check enabled features.
			var declared bool
			got, declared = conditions[key]
			if !declared && slices.Contains(features, want) {
				got = want
			}
		default:
			got = conditions[key]
		}
		// 未解析出值（空串）一律视为不满足条件，避免空取值误匹配。
		// Treat unresolved empty values as non-matching to avoid accidental matches against empty strings.
		if got == "" || got != want {
			return false
		}
	}
	return true
}

// CXXLevel 将标准名称转成可比较的年份，避免按字符串把 c++98 排在 c++20 后面。
// 未知写法返回 0。
//
// CXXLevel converts a C++ standard edition name to a comparable year so c++98 does not
// sort after c++20 lexicographically. Unknown names return 0.
func CXXLevel(edition string) int {
	switch edition {
	case "c++98":
		return 1998
	case "c++03":
		return 2003
	case "c++11":
		return 2011
	case "c++14":
		return 2014
	case "c++17":
		return 2017
	case "c++20":
		return 2020
	case "c++23":
		return 2023
	case "c++26":
		return 2026
	default:
		return 0
	}
}

// cpuName 只校验 CPU 名称的字符范围（字母或数字开头，后续允许字母、数字、下划线和连字符），
// 具体微架构是否可用还取决于所选编译器和目标平台。
// cpuName checks only the allowed character set for CPU names; actual microarchitecture support depends on compiler and target.
var cpuName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// validateProfile 校验配置中允许的运行库、优化和检测选项。空值留给默认配置补齐，
// 此处只检查声明本身，实际工具链的支持范围还需在构建时判断。
//
// validateProfile validates runtime, optimization, and sanitizer options declared in a
// profile. Empty values defer to defaults; actual toolchain support is checked at build time.
func validateProfile(p Profile) error {
	// 仅接受 MSVC 支持的 CRT 变体；空值留给工具链按默认规则选取。
	// Accept only supported MSVC CRT variants; empty values defer to toolchain defaults.
	if p.CRT != "" && p.CRT != "MT" && p.CRT != "MD" && p.CRT != "MDd" {
		return fmt.Errorf("crt must be MT, MD or MDd")
	}
	if err := validateCompileOptions(p.CStandard, p.DebugInfo); err != nil {
		return err
	}
	if err := validateNativeOptions(p.CXXStandard, p.Optimization, p.Warnings); err != nil {
		return err
	}
	switch p.Linkage {
	case "", "static", "shared":
	default:
		return fmt.Errorf("linkage %q must be static or shared", p.Linkage)
	}
	switch p.CXXRuntime {
	case "", "auto", "static", "shared":
	default:
		return fmt.Errorf("cxx-runtime %q must be auto, static or shared", p.CXXRuntime)
	}
	if p.CPU != "" && !cpuName.MatchString(p.CPU) {
		return fmt.Errorf("invalid cpu %q", p.CPU)
	}
	if err := validateDefines("defines", p.Defines); err != nil {
		return err
	}
	// sanitizer 名称需先通过通用标识符去重校验，再限制在受支持的 ASan/UBSan 集合内。
	// Sanitizer names must pass generic identifier deduplication before restricting to supported ASan/UBSan values.
	if err := validateNames(p.Sanitize); err != nil {
		return fmt.Errorf("sanitize: %w", err)
	}
	for _, sanitizer := range p.Sanitize {
		if sanitizer != "address" && sanitizer != "undefined" {
			return fmt.Errorf("unsupported sanitizer %q (expected address or undefined)", sanitizer)
		}
	}
	switch p.LTO {
	case "", "none", "thin", "full":
	default:
		return fmt.Errorf("lto %q must be none, thin or full", p.LTO)
	}
	switch p.Strip {
	case "", "none", "debuginfo", "symbols":
	default:
		return fmt.Errorf("strip %q must be none, debuginfo or symbols", p.Strip)
	}
	return nil
}

// validateNativeOptions 统一检查目标与构建配置共用的 C++ 标准、优化等级和警告策略。
//
// validateNativeOptions validates C++ standard, optimization level, and warning policy
// options shared by targets and build profiles.
func validateNativeOptions(cxxStandard, optimization, warnings string) error {
	if cxxStandard != "" && CXXLevel(cxxStandard) == 0 {
		return fmt.Errorf("cxx-standard %q is unsupported", cxxStandard)
	}
	switch optimization {
	case "", "0", "1", "2", "3", "s", "z", "g":
	default:
		return fmt.Errorf("optimization %q is unsupported", optimization)
	}
	switch warnings {
	case "", "none", "default", "all", "extra", "pedantic":
	default:
		return fmt.Errorf("warnings %q must be none, default, all, extra or pedantic", warnings)
	}
	return nil
}

// validateCompileOptions 检查 C 标准及调试信息级别，旧版布尔值在解码时已转为字符串。
//
// validateCompileOptions validates the C standard and debug info level; legacy boolean
// values are normalized to strings during decoding.
func validateCompileOptions(cStandard, debugInfo string) error {
	switch cStandard {
	case "", "c89", "c90", "c99", "c11", "c17", "c23":
	default:
		return fmt.Errorf("c-standard %q is unsupported", cStandard)
	}
	switch debugInfo {
	case "", "none", "line-tables", "full":
	default:
		return fmt.Errorf("debug-info %q must be none, line-tables or full", debugInfo)
	}
	return nil
}

// EffectiveProfile 校验并填充一份独立的生效配置。省略名称时选择 debug，
// 仅 debug 和 release 允许省略声明，其他名称必须能在清单中找到。
//
// EffectiveProfile validates and populates an independent effective profile. An empty
// name selects debug; only debug and release may be omitted from the manifest.
func EffectiveProfile(name string, profiles map[string]Profile) (Profile, error) {
	if name == "" {
		name = "debug"
	}
	p, found := profiles[name]
	if !found && name != "debug" && name != "release" {
		return Profile{}, fmt.Errorf("profile %q is not declared", name)
	}
	if err := validateProfile(p); err != nil {
		return Profile{}, fmt.Errorf("profile %q: %w", name, err)
	}
	// 为未显式指定的字段补齐默认值：release 默认 O2 且无调试信息，debug 默认 O0 且 full 调试信息，
	// 其余自定义配置沿用 O0、none 调试信息、static 链接、auto C++ 运行库和 baseline CPU。
	// Fill defaults for omitted fields: release uses O2/none, debug uses O0/full,
	// and custom profiles default to O0, none debug info, static linkage, auto C++ runtime, and baseline CPU.
	if p.Optimization == "" {
		p.Optimization = "0"
		if name == "release" {
			p.Optimization = "2"
		}
	}
	if p.Linkage == "" {
		p.Linkage = "static"
	}
	if p.CXXRuntime == "" {
		p.CXXRuntime = "auto"
	}
	if p.CPU == "" {
		p.CPU = "baseline"
	}
	if p.DebugInfo == "" {
		p.DebugInfo = "none"
		if name == "debug" {
			p.DebugInfo = "full"
		}
	}
	// 显式开关优先。自定义配置没有约定的发布语义，按优化等级推断是否保留断言。
	// Explicit settings win. Custom profiles lack implied release semantics, so assertions follow optimization level.
	if p.Assertions == nil {
		assertions := name == "debug" || name != "release" && (p.Optimization == "0" || p.Optimization == "g")
		p.Assertions = &assertions
	}
	p.Name = name
	return p, nil
}

// EffectiveWorkspaceProfile 按名称优先选取工作区的整份配置。
// 只有根未声明同名配置时才查成员，避免把两个层级的字段拼成一份意料之外的配置。
//
// EffectiveWorkspaceProfile selects the whole workspace profile when declared under the
// given name, falling back to member profiles only when the root omits it so fields from
// different scopes are never merged unexpectedly.
func EffectiveWorkspaceProfile(name string, workspace, member map[string]Profile) (Profile, error) {
	name = cmp.Or(name, "debug")
	if _, ok := workspace[name]; ok {
		return EffectiveProfile(name, workspace)
	}
	return EffectiveProfile(name, member)
}

// PrivateDefines 合并配置和目标的私有宏。关闭断言时，
// 只有公开和私有宏都未指定 NDEBUG 才自动补入。
//
// PrivateDefines merges profile and target private macros. When assertions are disabled,
// NDEBUG is appended automatically only if neither public nor private defines specify it.
func (p Profile) PrivateDefines(private, public []string) []string {
	// profile 宏排在目标私有宏之前，保证后续按顺序传入编译器时目标级定义可覆盖配置级默认。
	// Order profile defines before target private defines so target-level definitions override profile defaults.
	defines := make([]string, 0, len(p.Defines)+len(private))
	defines = append(defines, p.Defines...)
	defines = append(defines, private...)
	// 截取首个 "=" 之前的宏名，使 NDEBUG=1 等带值形式也被视为已显式声明。
	// Match the macro name before the first "=" so valued forms like NDEBUG=1 count as explicit.
	isNDEBUG := func(definition string) bool {
		name, _, _ := strings.Cut(definition, "=")
		return name == "NDEBUG"
	}
	if p.Assertions != nil && !*p.Assertions &&
		!slices.ContainsFunc(defines, isNDEBUG) && !slices.ContainsFunc(public, isNDEBUG) {
		defines = append(defines, "NDEBUG")
	}
	return defines
}

// TargetPlatformConditions 仅为条件分支补充缺省的 profile 和 linkage。
// 固定库类型决定默认链接方式，显式选择始终优先。无需补充时直接返回原映射，调用方应只读使用。
//
// TargetPlatformConditions fills default profile and linkage values for platform branches.
// Fixed library kinds determine default linkage while explicit values always win; when no
// additions are needed the original map is returned and must be treated as read-only.
func TargetPlatformConditions(selected map[string]string, target Target, profile Profile) map[string]string {
	_, hasProfile := selected["profile"]
	_, hasLinkage := selected["linkage"]
	// 目标不含 platform 分支或两个键已全部显式给出时直接返回原映射，避免无谓拷贝。
	// Return the original map without copying when the target has no platform branches or both keys are already set.
	if len(target.Platform) == 0 || hasProfile && hasLinkage {
		return selected
	}
	conditions := make(map[string]string, len(selected)+2)
	maps.Copy(conditions, selected)
	if !hasProfile {
		conditions["profile"] = cmp.Or(profile.Name, "debug")
	}
	if !hasLinkage {
		// 固定类型的 staticlib/sharedlib 以目标类型为准，通用 lib 才回退到 profile.Linkage。
		// Fixed staticlib/sharedlib targets override profile linkage; generic lib falls back to profile.Linkage.
		linkage := cmp.Or(profile.Linkage, "static")
		switch target.Kind {
		case "staticlib":
			linkage = "static"
		case "sharedlib":
			linkage = "shared"
		}
		conditions["linkage"] = linkage
	}
	return conditions
}
