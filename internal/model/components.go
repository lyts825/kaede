// components.go 实现组件名校验、库目标判定与依赖目标筛选辅助函数。
// Implements component name validation, library target classification, and dependency target selection helpers.

package model

import (
	"fmt"
	"slices"
	"strings"
)

// ValidateComponents 检查组件名称在不区分大小写的文件系统上是否仍能唯一定位目标。
//
// ValidateComponents checks that component names remain valid and uniquely identify targets
// even on case-insensitive filesystems.
func ValidateComponents(components []string) error {
	seen := make(map[string]bool, len(components))
	for _, name := range components {
		if !ValidName(name) {
			return fmt.Errorf("components: invalid name %q", name)
		}
		// 统一转小写查重，提前拦截仅大小写不同的组件名冲突。
		// Case-fold names to catch duplicate component collisions early.
		folded := strings.ToLower(name)
		if seen[folded] {
			return fmt.Errorf("components: duplicate name %q", name)
		}
		seen[folded] = true
	}
	return nil
}

// LibraryTarget 判断目标能否作为库依赖使用，包含无需链接的纯头文件目标。
//
// LibraryTarget reports whether a target kind can be consumed as a library dependency,
// including header-only targets that require no linking.
func LibraryTarget(kind string) bool {
	switch kind {
	case "lib", "staticlib", "sharedlib", "header-only":
		return true
	}
	return false
}

// SelectDependencyTargets 按提供方的声明顺序筛选组件。未指定组件时遵守库的默认导出开关，
// 显式指定时仍须通过平台条件检查。只有主机依赖可以选取可执行工具。
//
// SelectDependencyTargets filters components in provider declaration order. When omitted,
// library default-export flags are respected; explicit requests still pass platform checks.
// Only host dependencies may select executable tools.
func SelectDependencyTargets(targets []Target, components []string, host bool, matches func(Target) bool) (selected []Target, missing []string) {
	for _, target := range targets {
		library := LibraryTarget(target.Kind)
		// 过滤不可被当前依赖上下文引用的目标类型；test 目标永不导出，bin 仅在 host 构建依赖中可选。
		// Skip target kinds disallowed in this dependency context; tests are never exported and bins require host dependencies.
		if !library && !(host && target.Kind == "bin") {
			continue
		}
		// 显式指定 components 时按白名单筛选（覆盖 default-export = false）；
		// 未指定时库目标须未显式关闭 default-export，主机工具则默认参与筛选。
		// Explicit components act as an allowlist (overriding default-export = false);
		// otherwise libraries must not opt out via default-export, while host tools are eligible by default.
		if len(components) != 0 {
			if !slices.Contains(components, target.Name) {
				continue
			}
		} else if library && target.DefaultExport != nil && !*target.DefaultExport {
			continue
		}
		if matches(target) {
			selected = append(selected, target)
		}
	}
	// 从实际选中结果反查未满足的请求，包含名称存在但在当前平台不可用的组件。
	// Derive missing entries from the selected set so platform-ineligible components are reported too.
	for _, component := range components {
		if !slices.ContainsFunc(selected, func(target Target) bool { return target.Name == component }) {
			missing = append(missing, component)
		}
	}
	return selected, missing
}

// ComponentSelectionError 区分没有可用的默认导出和指定组件缺失，
// 让调用方知道应检查哪一类配置。
//
// ComponentSelectionError distinguishes having no applicable default exports from missing
// explicitly requested components so callers know which configuration to inspect.
func ComponentSelectionError(components, missing []string) string {
	if len(components) == 0 {
		return "has no applicable default-export library or host tool"
	}
	return "has unavailable components: " + strings.Join(missing, ", ")
}
