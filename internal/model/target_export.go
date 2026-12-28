// target_export.go 定义库目标对外导出的 CMake 和 pkg-config 命名元数据及校验规则。
// target_export.go defines exported CMake and pkg-config naming metadata and validation rules for library targets.

package model

import (
	"fmt"
	"regexp"
	"strings"
)

// TargetExport 为同一个已安装的库声明 CMake 和 pkg-config 消费方使用的名称。
// TargetExport declares the names exposed to CMake and pkg-config consumers for an installed library.
type TargetExport struct {
	// CMakePackage 为导出的 CMake 配置包名（如 Foo），不得为保留名 "kaede"（忽略大小写）。
	// CMakePackage is the exported CMake config package name (e.g., Foo); "kaede" is reserved (case-insensitive).
	CMakePackage string `toml:"cmake-package" json:"cmake-package,omitempty"`
	// CMakeTargets 为导出的 CMake 目标名列表（最多包含一个 "::" 命名空间分隔符，允许 {linkage} 占位符）。
	// CMakeTargets lists exported CMake target names (at most one "::" separator; {linkage} placeholder allowed).
	CMakeTargets []string `toml:"cmake-targets" json:"cmake-targets,omitempty"`
	// CMakeLegacyVars 为旧版 CMake 查找脚本兼容变量前缀，指定时必须同时提供至少一个 CMakeTargets 条目。
	// CMakeLegacyVars is the legacy Find-module variable prefix; requires at least one CMakeTargets entry when set.
	CMakeLegacyVars string `toml:"cmake-legacy-vars" json:"cmake-legacy-vars,omitempty"`
	// PkgConfig 为生成的 pkg-config (.pc) 逻辑名称列表。
	// PkgConfig lists logical names for generated pkg-config (.pc) files.
	PkgConfig []string `toml:"pkg-config" json:"pkg-config,omitempty"`
}

// exportName 用于检查导出包名、CMake 目标名片段及 pkg-config 名称，
// 允许常见的版本号与连接符。
// exportName validates exported package names, CMake target segments, and pkg-config names,
// allowing common version characters and separators.
var exportName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]*$`)

// exportVariable 约束兼容旧版 CMake 用法的变量前缀，首字符必须是字母或下划线。
// exportVariable constrains legacy CMake variable prefixes, requiring a leading ASCII letter or underscore.
var exportVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateTargetExport 校验导出名、命名空间及旧式变量前缀，保留 kaede 自用的名称。
// 校验目标名时先代入合法的链接类型，以允许带占位符的导出模板。
// ValidateTargetExport checks exported names, namespaces, and legacy variable prefixes while reserving kaede names.
// Target names substitute a valid linkage token first so templates with {linkage} are validated properly.
func ValidateTargetExport(e *TargetExport) error {
	if e == nil {
		return nil
	}
	if e.CMakePackage != "" && (!exportName.MatchString(e.CMakePackage) || strings.EqualFold(e.CMakePackage, "kaede")) {
		return fmt.Errorf("invalid or reserved cmake-package %q", e.CMakePackage)
	}
	if e.CMakeLegacyVars != "" && (!exportVariable.MatchString(e.CMakeLegacyVars) || len(e.CMakeTargets) == 0) {
		return fmt.Errorf("cmake-legacy-vars requires a variable prefix and at least one cmake-targets entry")
	}
	for _, name := range e.CMakeTargets {
		// 先把合法占位符 {linkage} 代入具体取值 "static"，避免花括号干扰标识符正则，并禁止保留命名空间 "kaede"。
		// Substitute {linkage} with "static" so braces do not fail identifier matching, and forbid the reserved "kaede" namespace.
		parts := strings.Split(strings.ReplaceAll(name, "{linkage}", "static"), "::")
		if len(parts) > 2 || strings.EqualFold(parts[0], "kaede") {
			return fmt.Errorf("invalid or reserved CMake target %q", name)
		}
		for _, part := range parts {
			if !exportName.MatchString(part) {
				return fmt.Errorf("invalid CMake target %q", name)
			}
		}
	}
	for _, name := range e.PkgConfig {
		if !exportName.MatchString(name) {
			return fmt.Errorf("invalid pkg-config name %q", name)
		}
	}
	return nil
}
