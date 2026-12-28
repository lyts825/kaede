// dependencies.go 实现工作区依赖继承以及依赖表与特性声明的校验逻辑。
// Implements workspace dependency inheritance and validation for dependency tables and features.

package model

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/Masterminds/semver/v3"
)

// InheritDependency 从工作区根继承来源和版本，保留成员声明的可见性与条件。
// 两端特性取并集，成员显式指定组件时则使用成员自己的列表。
//
// InheritDependency inherits source and version fields from the workspace root while
// preserving member-declared visibility and conditions. Features are merged as a set
// union, and an explicit member component list overrides the shared default.
func InheritDependency(dependency, shared Dependency) Dependency {
	dependency.Registry, dependency.Version, dependency.Path = shared.Registry, shared.Version, shared.Path
	dependency.Prefix = shared.Prefix
	dependency.URL, dependency.SHA256, dependency.Port = shared.URL, shared.SHA256, shared.Port
	// 仅成员显式声明继承时调用；使用新建切片求并集并去重排序，避免修改 shared.Features。
	// Invoked only on explicit inheritance; build a fresh sorted, deduplicated union without mutating shared.Features.
	features := append([]string{}, shared.Features...)
	features = append(features, dependency.Features...)
	slices.Sort(features)
	dependency.Features = slices.Compact(features)
	// 仅当成员未指定组件子集时才沿用工作区默认组件列表。
	// Reuse the workspace default component list only when the member specifies none.
	if len(dependency.Components) == 0 {
		dependency.Components = shared.Components
	}
	return dependency
}

// validateDependencies 检查同一张表中的名称冲突和该表可用的声明形式。
// 共享依赖描述来源，是否公开或何时启用由实际使用它的成员决定。
//
// validateDependencies checks name collisions and allowed declaration forms within a
// dependency table. Shared workspace entries describe sources, whereas visibility and
// activation conditions belong on the consuming member declarations.
func validateDependencies(field string, deps map[string]Dependency, port bool) error {
	names := make(map[string]string, len(deps))
	// 按排序键遍历以稳定首个错误，并在同一张表内拒绝仅大小写不同的重名依赖。
	// Iterate sorted keys for deterministic errors and reject case-only duplicate names within the same table.
	for _, name := range sortedKeys(deps) {
		if !ValidName(name) {
			return fmt.Errorf("%s: invalid dependency name %q", field, name)
		}
		key := strings.ToLower(name)
		if previous, ok := names[key]; ok {
			return fmt.Errorf("%s: names %q and %q differ only by case", field, previous, name)
		}
		names[key] = name
		dep := deps[name]
		// 依表角色限制可用字段：workspace 继承仅限工程侧依赖表，dev-dependencies 永不对外公开，
		// workspace.dependencies 只承载可共享的来源与版本声明。
		// Restrict fields by table role: workspace inheritance applies only to project dependencies,
		// dev-dependencies are always private, and workspace.dependencies hold shareable source/version fields only.
		if dep.Workspace && (field == "workspace.dependencies" || field == "overrides" || port) {
			return fmt.Errorf("%s.%s: workspace inheritance is only supported by package dependency declarations", field, name)
		}
		if field == "dev-dependencies" && dep.Public {
			return fmt.Errorf("%s.%s: development dependencies are private", field, name)
		}
		if field == "workspace.dependencies" && (dep.Optional || dep.Public || dep.WholeArchive || len(dep.When) != 0) {
			return fmt.Errorf("%s.%s: public, optional, whole-archive and when belong on package dependency declarations", field, name)
		}
		if err := validateDependency(dep, port); err != nil {
			return fmt.Errorf("%s.%s: %w", field, name, err)
		}
		// 覆盖项只替换来源或版本，避免同时改变引用方的特性、可见性和链接方式。
		// Overrides replace only source or version so consumer features, visibility, and linkage remain unchanged.
		if field == "overrides" {
			if dep.URL != "" || dep.Prefix != "" {
				return fmt.Errorf("overrides.%s: URL and SDK prefix sources belong on dependency declarations", name)
			}
			if dep.Path != "" && dep.Registry != "" {
				return fmt.Errorf("overrides.%s: path and registry cannot both be set", name)
			}
			if dep.Registry == "" && dep.Version == "" && dep.Path == "" {
				return fmt.Errorf("overrides.%s: expected registry, version or path", name)
			}
			if dep.Public || dep.Optional || dep.Features != nil || dep.When != nil || dep.WholeArchive || dep.Components != nil {
				return fmt.Errorf("overrides.%s: only registry, version and path may be overridden", name)
			}
		}
	}
	return nil
}

// validateDependency 检查来源组合、版本约束和启用条件。
// 工作区继承、SDK 前缀和直连地址各有独立约束，不能依赖字段出现的先后顺序决定使用哪个来源。
//
// validateDependency validates source combinations, version constraints, and activation
// conditions. Workspace inheritance, SDK prefixes, and direct URLs carry independent
// rules rather than relying on field order to choose a source.
func validateDependency(dep Dependency, port bool) error {
	// 工作区继承和 SDK 前缀均与其余来源字段互斥；其中 prefix 允许引用父目录（allowParent = true）。
	// Workspace inheritance and SDK prefixes are mutually exclusive with other source fields; prefix allows parent segments (allowParent = true).
	if dep.Workspace && (dep.Registry != "" || dep.Version != "" || dep.Path != "" || dep.URL != "" || dep.Prefix != "") {
		return fmt.Errorf("workspace inheritance supplies the source and version")
	}
	if dep.Prefix != "" {
		if port || dep.Path != "" || dep.Registry != "" || dep.Version != "" || dep.URL != "" {
			return fmt.Errorf("prefix is a project SDK source and cannot be combined with path, registry, version or url")
		}
		if err := validatePath(dep.Prefix, false, true); err != nil {
			return fmt.Errorf("prefix: %w", err)
		}
	}
	// 直连地址必须绑定摘要。可选的 port 只对直连来源有效。
	// Direct URLs must be pinned with a SHA-256 digest; optional port applies only to direct URL sources.
	if dep.URL != "" {
		if err := ValidateSourceURL(dep.URL); err != nil {
			return fmt.Errorf("url: %w", err)
		}
		if !validDigest(dep.SHA256) {
			return fmt.Errorf("sha256 is required with url and must contain 64 hexadecimal digits")
		}
		if dep.Path != "" || dep.Registry != "" {
			return fmt.Errorf("url cannot be combined with path or registry")
		}
		if dep.Port != "" {
			if err := validateSourcePath(dep.Port, false); err != nil {
				return fmt.Errorf("port: %w", err)
			}
		}
	} else if dep.SHA256 != "" || dep.Port != "" {
		return fmt.Errorf("sha256 and port require url")
	}
	if dep.Registry != "" && !ValidName(dep.Registry) {
		return fmt.Errorf("invalid registry name %q", dep.Registry)
	}
	if dep.Version != "" {
		// 先排除控制字符再交由 semver 解析，防止日志或锁文件中混入不可见字符。
		// Reject control characters before semver parsing so invisible bytes cannot enter logs or lockfiles.
		if strings.ContainsFunc(dep.Version, unicode.IsControl) {
			return fmt.Errorf("invalid version constraint %q", dep.Version)
		}
		if _, err := semver.NewConstraint(dep.Version); err != nil {
			return fmt.Errorf("invalid version constraint %q: %w", dep.Version, err)
		}
	}
	if dep.Path != "" {
		if port {
			return fmt.Errorf("path dependencies are unsupported in port.toml")
		}
		// path 与 registry 同时出现表示本地路径覆盖注册表包，必须给出版本以便求解器核对。
		// Setting both path and registry denotes a local override for a registry package and requires a version for solver verification.
		if dep.Registry != "" && dep.Version == "" {
			return fmt.Errorf("a dependency with path and registry requires a version")
		}
		if err := validatePath(dep.Path, false, true); err != nil {
			return fmt.Errorf("path: %w", err)
		}
	}
	if err := validateNames(dep.Features); err != nil {
		return fmt.Errorf("features: %w", err)
	}
	if err := ValidateComponents(dep.Components); err != nil {
		return err
	}
	if err := validateConditions(dep.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	return nil
}

// validateFeatures 区分启用依赖、请求依赖特性和引用本包特性。
// 此处检查名称及引用是否合法，互斥组中哪些特性实际同时启用由求解阶段判断。
//
// validateFeatures validates dep: activation, dependency/feature forwarding, and local
// feature references. Only syntax and reference validity are checked here; mutual
// exclusion conflicts among simultaneously enabled features are evaluated during solving.
func validateFeatures(m *Manifest) error {
	for _, name := range sortedKeys(m.Features) {
		if !ValidName(name) {
			return fmt.Errorf("invalid feature name %q", name)
		}
		// 每个特性条目支持三种语法："dep:依赖名"（启用可选依赖）、"依赖名/特性名"（透传依赖特性）和本包特性名。
		// Feature entries accept three forms: "dep:<name>" (enable optional dep), "<dep>/<feature>" (forward feature), or a local feature name.
		for _, entry := range m.Features[name] {
			if dep, ok := strings.CutPrefix(entry, "dep:"); ok {
				if !definesDependency(m, dep) {
					return fmt.Errorf("features.%s: unknown dependency %q", name, dep)
				}
				continue
			}
			if dep, feature, ok := strings.Cut(entry, "/"); ok {
				if !definesDependency(m, dep) || !ValidName(feature) {
					return fmt.Errorf("features.%s: invalid dependency feature %q", name, entry)
				}
				continue
			}
			if _, ok := m.Features[entry]; !ok {
				return fmt.Errorf("features.%s: unknown feature %q", name, entry)
			}
		}
	}
	for i, group := range m.MutexFeatures {
		if len(group) < 2 {
			return fmt.Errorf("mutex-features[%d]: at least two features are required", i)
		}
		if err := validateNames(group); err != nil {
			return fmt.Errorf("mutex-features[%d]: %w", i, err)
		}
		for _, feature := range group {
			if _, ok := m.Features[feature]; !ok {
				return fmt.Errorf("mutex-features[%d]: unknown feature %q", i, feature)
			}
		}
	}
	return nil
}

// definesDependency 在普通、构建和开发依赖中查找特性引用的名字，不要求它们当前已经启用。
//
// definesDependency reports whether name is declared in dependencies, build-dependencies,
// or dev-dependencies, regardless of whether it is currently active.
func definesDependency(m *Manifest, name string) bool {
	_, target := m.Dependencies[name]
	_, host := m.BuildDependencies[name]
	_, dev := m.DevDependencies[name]
	return target || host || dev
}
