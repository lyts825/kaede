// Package bininspect 静态读取原生可执行文件和共享库的装载信息，供打包和 SDK 校验使用，
// 全程不装载或运行被检查文件。
// Package bininspect statically reads loading metadata from native executables and shared libraries
// for packaging and SDK verification without loading or executing the inspected files.
package bininspect

import (
	"fmt"
	"strconv"
	"strings"

	"kaede/internal/platform"
)

// Image 保存静态解析得到的导入库名、搜索路径、装载标识和 glibc 版本需求：
//   - Imports 包含即时导入与延迟导入（PE）或 DT_NEEDED/DT_FILTER/DT_AUXILIARY（ELF）。
//   - Search 为 ELF 动态搜索路径（RUNPATH 优先于 RPATH），PE 下为空。
//   - Identity 为 ELF 的 DT_SONAME，PE 下为空。
//   - GLIBC 为 ELF 所需的最高 GLIBC_ 符号版本，无需求时为空。
//   - Signature 只表示 PE 安全目录 Size 非零，不能据此判断签名有效。
//
// Image holds statically parsed import names, search paths, loader identity, and glibc requirements:
//   - Imports contains eager and delay imports (PE) or DT_NEEDED/DT_FILTER/DT_AUXILIARY (ELF).
//   - Search holds ELF dynamic search paths (RUNPATH preferred over RPATH); empty for PE.
//   - Identity holds the ELF DT_SONAME; empty for PE.
//   - GLIBC holds the highest required ELF GLIBC_ symbol version; empty when none is required.
//   - Signature only indicates a non-zero PE security directory Size, not signature validity.
type Image struct {
	// Imports 为依赖库名列表，Search 为动态搜索路径。 / Imported library names and dynamic search paths.
	Imports, Search []string
	// Identity 为库装载名（SONAME），GLIBC 为最高 glibc 符号版本。 / Loader SONAME and highest required glibc version.
	Identity, GLIBC string
	// Signature 表示 PE 安全目录大小非零（未验签）。 / Indicates a non-zero PE security directory size (unverified).
	Signature bool
}

// Inspect 按目标平台选择 PE 或 ELF 解析器，
// 要求实际映像类型与调用方声明的可执行文件或共享库相符。
// Inspect dispatches to the PE or ELF parser for target and requires the actual image type
// to match whether the caller expects an executable or a shared library.
func Inspect(target, filename string, executable bool) (Image, error) {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget:
		return inspectPE(filename, executable)
	case platform.LinuxTarget:
		return inspectELF(filename, executable)
	default:
		return Image{}, fmt.Errorf("unsupported binary target %q", target)
	}
}

// SystemImport 判断依赖能否交给目标系统提供，其他库需要从随包分发的运行时文件中解析。
// SystemImport reports whether a dependency may be supplied by the target OS; all other libraries
// must resolve from bundled runtime files.
func SystemImport(target, name string) bool {
	switch target {
	case platform.WindowsTarget, platform.MSVCTarget:
		return platform.WindowsSystemDLL(name)
	case platform.LinuxTarget:
		// 仅将 glibc 与动态加载器核心库视为宿主基线依赖，其余运行库必须随包分发或由目标系统显式声明。
		// Treat only core glibc and dynamic-loader libraries as host baseline dependencies;
		// other runtime libraries must be bundled or explicitly declared by the target system.
		switch name {
		case "ld-linux-x86-64.so.2", "libanl.so.1", "libBrokenLocale.so.1", "libc.so.6", "libdl.so.2", "libm.so.6",
			"libpthread.so.0", "libresolv.so.2", "librt.so.1", "libutil.so.1":
			return true
		}
	}
	return false
}

// ValidateBaseline 比较 Linux 映像所需的最高 glibc 版本与编译目标指定的部署基线，
// 缺少版本约束时跳过比较。
// ValidateBaseline checks that a Linux image's highest required glibc version does not exceed
// the deployment baseline encoded in compilerTarget, skipping when no constraint is present.
func ValidateBaseline(target, compilerTarget, filename string, image Image) error {
	if target != platform.LinuxTarget || image.GLIBC == "" {
		return nil
	}
	// 从目标三元组（如 x86_64-linux-gnu.2.28）的 "-gnu." 后缀提取部署基线版本。
	// Extract the deployment baseline version after "-gnu." in compiler targets like x86_64-linux-gnu.2.28.
	_, baseline, ok := strings.Cut(compilerTarget, "-gnu.")
	if !ok {
		return nil
	}
	limit, err := parseVersion(baseline)
	if err != nil {
		return fmt.Errorf("invalid deployment baseline in compiler target %q: %w", compilerTarget, err)
	}
	actual, err := parseVersion(image.GLIBC)
	if err != nil {
		return err
	}
	if actual.newerThan(limit) {
		return fmt.Errorf("%s requires glibc %s above the deployment baseline %s", filename, image.GLIBC, baseline)
	}
	return nil
}

// version 将版本号各段分开存储，避免按字符串顺序比较多位数字时误判。
// version stores numeric version components separately to avoid lexicographic miscomparison of multi-digit numbers.
type version [3]uint64

// parseVersion 解析两段或三段的十进制版本号，省略的补丁号按零参与比较。
// parseVersion parses a two- or three-part decimal version string, treating an omitted patch segment as zero.
func parseVersion(value string) (version, error) {
	var result version
	parts := strings.Split(value, ".")
	if len(parts) < 2 || len(parts) > len(result) {
		return result, fmt.Errorf("invalid version %q", value)
	}
	for i, part := range parts {
		// 限制为 32 位无符号十进制数，同时拒绝负数、非数字和溢出值。
		// Restrict each component to a 32-bit unsigned decimal integer, rejecting negatives, non-digits, and overflow.
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return result, fmt.Errorf("invalid version %q", value)
		}
		result[i] = number
	}
	return result, nil
}

// newerThan 从主版本开始逐段比较，由首个不同的数值决定新旧，相同版本返回假。
// newerThan compares components from major to patch, returning true only if v is strictly greater than other.
func (v version) newerThan(other version) bool {
	for i, value := range v {
		if value != other[i] {
			return value > other[i]
		}
	}
	return false
}
