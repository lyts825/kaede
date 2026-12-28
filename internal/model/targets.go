// targets.go 负责校验清单中的构建目标、平台条件分支、跨目标依赖引用、分发资源、包含目录、预处理器宏与系统库名称。
// targets.go validates build targets, platform branches, target dependency references, bundle assets,
// include directories, preprocessor defines, and system library names in manifests.

package model

import (
	"fmt"
	"maps"
	"path"
	"strings"
	"unicode"

	"kaede/internal/platform"
)

// validateTargets 分两遍校验。先收集所有库目标并检查名称冲突，再验证引用，
// 允许目标引用后声明的库。
// validateTargets validates targets in two passes: first collecting all library targets and checking name collisions,
// then validating references so targets may depend on libraries declared later in the manifest.
func validateTargets(m *Manifest, port bool) error {
	// 第一遍：检查目标名合法性与大小写不敏感唯一性，校验 kind 并收集全部本地库目标集合。
	// Pass 1: verify target name validity and case-insensitive uniqueness, validate kind, and collect local library names.
	names := make(map[string]string, len(m.Targets))
	libraries := make(map[string]bool)
	for i, t := range m.Targets {
		if t.ConsumerTest && (port || t.Kind != "test") {
			return fmt.Errorf("targets.%s.consumer-test is only supported on project test targets", t.Name)
		}
		if !ValidName(t.Name) {
			return fmt.Errorf("targets[%d].name %q is invalid", i, t.Name)
		}
		key := strings.ToLower(t.Name)
		if previous, ok := names[key]; ok {
			return fmt.Errorf("targets[%d].name %q conflicts with %q", i, t.Name, previous)
		}
		names[key] = t.Name
		switch t.Kind {
		case "bin", "test":
		case "staticlib", "sharedlib", "header-only", "lib":
			libraries[t.Name] = true
		default:
			return fmt.Errorf("targets.%s.kind %q is unsupported", t.Name, t.Kind)
		}
	}
	// 只有测试目标能看到开发依赖。合并前复制映射，避免扩大普通目标的依赖范围。
	// Only test targets can see dev-dependencies; copy the map before merging to keep regular targets isolated.
	testDeps := m.Dependencies
	if len(m.DevDependencies) != 0 {
		testDeps = make(map[string]Dependency, len(m.Dependencies)+len(m.DevDependencies))
		maps.Copy(testDeps, m.Dependencies)
		maps.Copy(testDeps, m.DevDependencies)
	}
	abi := m.Package.ABI
	if port {
		abi = m.Port.ABI
	}
	// 第二遍：结合预编译标志、ABI 契约与目标类型校验每个目标的详细配置及跨目标依赖引用。
	// Pass 2: validate each target's full settings and cross-target references using prebuilt status, ABI contract, and kind.
	for _, t := range m.Targets {
		prebuilt := port && m.Build.Driver == "prebuilt"
		if err := validatePrebuiltTarget(t, prebuilt); err != nil {
			return fmt.Errorf("targets.%s: %w", t.Name, err)
		}
		if err := ValidateCABI(abi, t); err != nil {
			return err
		}
		deps := m.Dependencies
		if t.Kind == "test" {
			deps = testDeps
		}
		if err := validateTarget(t, deps, libraries, prebuilt); err != nil {
			return fmt.Errorf("targets.%s: %w", t.Name, err)
		}
		if port && m.Build.Driver == "header-only" && t.Kind != "header-only" {
			return fmt.Errorf("targets.%s: the header-only driver requires kind = %q", t.Name, "header-only")
		}
	}
	return nil
}

// validateTarget 依据目标种类和预编译状态检查资源、生成步骤、编译选项与链接依赖的组合。
// validateTarget checks assets, generation steps, compile options, and link dependencies against the target kind and prebuilt flag.
func validateTarget(t Target, deps map[string]Dependency, libraries map[string]bool, prebuilt bool) error {
	// 嵌入式资源、WASI 权限与导出元数据各有适用的目标种类限制。
	// Embedded assets, WASI permissions, and export metadata each apply only to specific target kinds.
	if t.Embedded != nil {
		if prebuilt || t.Kind != "bin" && t.Kind != "test" {
			return fmt.Errorf("embedded assets require a bin or test target")
		}
		if err := t.Embedded.validate(); err != nil {
			return err
		}
	}
	if t.WASI != nil {
		if t.Kind != "bin" && t.Kind != "test" {
			return fmt.Errorf("wasi permissions require bin or test")
		}
		if err := t.WASI.Validate(); err != nil {
			return err
		}
	}
	if err := ValidateTargetExport(t.Export); err != nil {
		return err
	}
	if t.Export != nil && (t.Kind == "bin" || t.Kind == "test") {
		return fmt.Errorf("export metadata requires a library target")
	}
	// PCH 仅限需要编译源码的原生目标，且须为不含通配字符集的单个规范化相对头文件。
	// PCH is restricted to native source-compiling targets and must name a single normalized relative header without character classes.
	if t.PCH != "" {
		if t.Kind == "header-only" || prebuilt {
			return fmt.Errorf("pch requires a native target that compiles sources")
		}
		if err := validatePath(t.PCH, false, false); err != nil {
			return fmt.Errorf("pch: %w", err)
		}
		if t.PCH == "." || path.Clean(t.PCH) != t.PCH || strings.ContainsAny(t.PCH, "[]") {
			return fmt.Errorf("pch must name a single package-relative header")
		}
	}
	if err := validateConfigurations(t.Configure); err != nil {
		return err
	}
	if err := validateHeaderMap(t.PublicHeaderMap); err != nil {
		return err
	}
	if err := validateSynthesis(t.Kind, t.Synthesize); err != nil {
		return err
	}
	if err := validateGenerators(t); err != nil {
		return err
	}
	if err := validateConditions(t.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if err := validatePaths("sources", t.Sources, true); err != nil {
		return err
	}
	if err := validateAssets(t.Assets); err != nil {
		return err
	}
	if err := validatePaths("exclude", t.Exclude, true); err != nil {
		return err
	}
	if err := validateCompileOptions(t.CStandard, t.DebugInfo); err != nil {
		return err
	}
	if err := validateNativeOptions(t.CXXStandard, t.Optimization, t.Warnings); err != nil {
		return err
	}
	switch t.Visibility {
	case "", "default", "hidden":
	default:
		return fmt.Errorf("visibility %q must be default or hidden", t.Visibility)
	}
	if t.Subsystem != "" && (t.Kind != "bin" || t.Subsystem != "console" && t.Subsystem != "windows") {
		return fmt.Errorf("subsystem must be console or windows on a bin target")
	}
	if err := validatePaths("public-headers", t.PublicHeaders, false); err != nil {
		return err
	}
	if err := validateIncludesAndFlags(t.IncludeDirs, t.Defines, t.PublicDefines, t.SystemLibraries); err != nil {
		return err
	}
	if err := validateTargetDeps(t.Name, t.Dependencies, t.LocalDependencies, deps, libraries); err != nil {
		return err
	}
	// 这里统计声明中可能产生的源码，包含合成单元、生成器输出和各平台分支。
	// 当前平台实际编译哪些文件要等条件求值和文件匹配完成后才能确定。
	// Count all declared potential sources, including synthesized units, generator outputs, and platform branches.
	// The exact files compiled on a given platform are determined after condition evaluation and globbing.
	sourceCount := len(t.Sources) + len(t.Synthesize)
	for _, generator := range t.Generate {
		for _, output := range generator.Outputs {
			if GeneratedSource(output) {
				sourceCount++
			}
		}
	}
	for i, platform := range t.Platform {
		if err := validatePlatform(t.Name, platform, deps, libraries); err != nil {
			return fmt.Errorf("platform[%d]: %w", i, err)
		}
		sourceCount += len(platform.Sources)
	}
	// 按目标种类校验源码数量不变量：header-only 禁含源码，prebuilt 禁含源码或代码生成步骤，
	// 其余待编译目标必须声明至少一个潜在源码来源。
	// Enforce source-count invariants by kind: header-only forbids sources, prebuilt forbids sources and generators,
	// and all other compilable targets must declare at least one potential source.
	if t.Kind == "header-only" && sourceCount != 0 {
		return fmt.Errorf("header-only targets cannot have sources")
	}
	if prebuilt && (sourceCount != 0 || len(t.Configure) != 0 || len(t.Generate) != 0) {
		return fmt.Errorf("prebuilt targets cannot compile sources or generate files")
	}
	if t.Kind != "header-only" && sourceCount == 0 && !prebuilt {
		return fmt.Errorf("a target of kind %q requires sources", t.Kind)
	}
	return nil
}

// validatePlatform 要求每个条件分支声明非空的 when，分支内的路径和依赖沿用主体的校验规则。
// validatePlatform requires every conditional branch to specify a non-empty when map and reuses main target rules for paths and deps.
func validatePlatform(name string, p Platform, deps map[string]Dependency, libraries map[string]bool) error {
	if len(p.When) == 0 {
		return fmt.Errorf("when must specify at least one condition")
	}
	if err := validateConditions(p.When, false); err != nil {
		return fmt.Errorf("when: %w", err)
	}
	if err := validatePaths("sources", p.Sources, true); err != nil {
		return err
	}
	if err := validateAssets(p.Assets); err != nil {
		return err
	}
	if err := validatePaths("exclude", p.Exclude, true); err != nil {
		return err
	}
	if err := validateIncludesAndFlags(p.IncludeDirs, p.Defines, p.PublicDefines, p.SystemLibraries); err != nil {
		return err
	}
	return validateTargetDeps(name, p.Dependencies, p.LocalDependencies, deps, libraries)
}

// validateTargetDeps 解析目标引用的命名边界。表形式只能指向本地库，
// 同名外部依赖、本地自引用和未声明的引用都需要在构建前报错。
// validateTargetDeps enforces naming boundaries for target references: table entries must name local libraries,
// and local/external collisions, self-links, and undeclared references fail before building.
func validateTargetDeps(target string, refs []string, local map[string]bool, deps map[string]Dependency, libraries map[string]bool) error {
	if err := validateNames(refs); err != nil {
		return fmt.Errorf("dependencies: %w", err)
	}
	for _, ref := range refs {
		_, external := deps[ref]
		// 表形式依赖（{ name, public, whole-archive }）仅允许引用同包内的库目标。
		// Table-form dependencies ({ name, public, whole-archive }) may reference only library targets in the same package.
		if _, table := local[ref]; table && !libraries[ref] {
			return fmt.Errorf("dependencies: table for %q must name a library in the same package", ref)
		}
		// 阻止本地库与外部依赖同名引起的解析歧义。
		// Prevent resolution ambiguity when a local library and an external dependency share a name.
		if libraries[ref] && external {
			return fmt.Errorf("dependencies: %q matches a local library and a package dependency", ref)
		}
		if libraries[ref] && ref == target {
			return fmt.Errorf("dependencies: target %q cannot link itself", ref)
		}
		if !libraries[ref] && !external {
			return fmt.Errorf("dependencies: %q is not a library target or package dependency", ref)
		}
	}
	return nil
}

// validateAssets 逐项校验分发资源，在错误中保留清单数组下标。
// validateAssets validates each bundle asset and preserves the manifest array index in errors.
func validateAssets(assets []Asset) error {
	for i, asset := range assets {
		if err := asset.Validate(); err != nil {
			return fmt.Errorf("assets[%d]: %w", i, err)
		}
	}
	return nil
}

// validatePaths 将同一字段的路径按统一规则检查，调用方决定是否接受文件匹配模式。
// validatePaths validates every path in a field uniformly; the caller controls whether glob patterns are permitted.
func validatePaths(field string, paths []string, glob bool) error {
	for i, p := range paths {
		if err := validatePath(p, glob, false); err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

// validateIncludesAndFlags 校验包含目录及宏，并按平台层认可的系统库语法检查链接输入。
// validateIncludesAndFlags validates include directories, preprocessor defines, and system library link names via the platform parser.
func validateIncludesAndFlags(includes, defines, publicDefines, libraries []string) error {
	if err := validatePaths("includes", includes, false); err != nil {
		return err
	}
	if err := validateDefines("defines", defines); err != nil {
		return err
	}
	if err := validateDefines("public-defines", publicDefines); err != nil {
		return err
	}
	for i, library := range libraries {
		if _, ok := platform.ParseSystemLibrary(library); !ok {
			return fmt.Errorf("system-libraries[%d]: invalid library name %q", i, library)
		}
	}
	return nil
}

// validateDefines 只把首个等号之前的部分当作宏名，值可以包含等号，但整项不能带控制字符。
// validateDefines treats only the prefix before the first "=" as the macro name; values may contain "=" but no control characters.
func validateDefines(field string, defines []string) error {
	for i, define := range defines {
		name, _, _ := strings.Cut(define, "=")
		if !macroName.MatchString(name) || strings.ContainsFunc(define, unicode.IsControl) {
			return fmt.Errorf("%s[%d]: invalid preprocessor definition %q", field, i, define)
		}
	}
	return nil
}
