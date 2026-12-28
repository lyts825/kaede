// load_build.go 负责解码构建目标、平台条件分支及构建配置相关的 TOML 文档，
// 处理旧版与新版兼容写法，并保留调试级别、依赖形式与资源形式的原始结构供后续校验。
// load_build.go decodes TOML documents for build targets, platform branches, and profiles,
// handling legacy and current syntax variants while preserving raw structures for validation.

package model

import "fmt"

// targetDocument 只暂存有多种合法写法的字段，其余字段由嵌入的 Target 直接解码。
// targetDocument stages only fields that accept multiple valid TOML forms;
// all remaining fields decode directly into the embedded Target.
type targetDocument struct {
	Target
	// RawDebugInfo 兼容旧版布尔值与新版字符串级别。
	// RawDebugInfo accepts both legacy boolean flags and modern string debug levels.
	RawDebugInfo any `toml:"debug-info"`
	// RawDependencies 兼容依赖名字符串简写与本地依赖配置表。
	// RawDependencies accepts both string shorthand names and local dependency configuration tables.
	RawDependencies []any `toml:"dependencies"`
	// RawPlatform 暂存需要单独解码资源和依赖的平台条件分支。
	// RawPlatform stages conditional platform branches whose assets and dependencies require custom decoding.
	RawPlatform []platformDocument `toml:"platform"`
	// LegacyConfigure 与 ConfigureArray 分别承载单表与经预处理改写的数组表形式，二者互斥。
	// LegacyConfigure and ConfigureArray hold the single-table and preprocessed array-table forms respectively; they are mutually exclusive.
	LegacyConfigure *configureDocument  `toml:"configure"`
	ConfigureArray  []configureDocument `toml:"kaede-internal-configure-array"`
	// RawAssets 兼容分发资源数组（[]any）与编译期嵌入表（map[string]any）。
	// RawAssets accepts either a bundle asset array ([]any) or a compile-time embedding table (map[string]any).
	RawAssets any `toml:"assets"`
}

// platformDocument 记录条件分支的资源列表和依赖。分支只能追加分发文件，
// 嵌入表由目标主体声明。
// platformDocument holds assets and dependencies for a conditional platform branch.
// Branches may only append bundle files; embedding tables are declared on the main target.
type platformDocument struct {
	Platform
	// RawAssets 暂存分支级分发资源列表，待统一解码为 Asset 切片。
	// RawAssets stages branch-level bundle assets for decoding into an Asset slice.
	RawAssets []any `toml:"assets"`
	// RawDependencies 暂存分支级依赖列表（字符串简写或本地依赖表）。
	// RawDependencies stages branch-level dependencies (string shorthands or local dependency tables).
	RawDependencies []any `toml:"dependencies"`
}

// profileDocument 保留 debug-info 的原始类型，以兼容旧版布尔写法。
// profileDocument preserves the raw type of debug-info to support legacy boolean syntax.
type profileDocument struct {
	Profile
	// RawDebugInfo 暂存布尔值或字符串形式的调试信息级别。
	// RawDebugInfo stages the debug-info level as either a boolean or a string.
	RawDebugInfo any `toml:"debug-info"`
}

// decodeTargets 依次转换目标和条件分支，错误携带目标及分支下标。
// 资源数组用于分发，表形式用于编译期嵌入，两种形式分别落入不同字段。
// decodeTargets converts targets and their platform branches in order, attaching target and branch indices to errors.
// Array assets represent distributable bundles while table assets represent compile-time embeddings.
func decodeTargets(raw []targetDocument) ([]Target, error) {
	if raw == nil {
		return nil, nil
	}
	targets := make([]Target, len(raw))
	for i, doc := range raw {
		field := fmt.Sprintf("targets[%d]", i)
		target := doc.Target
		var err error
		// 按 TOML 值的实际形态分派：数组进入分发资源 Assets，表进入编译期嵌入 Embedded。
		// Dispatch on the decoded TOML shape: arrays populate Assets, while tables populate Embedded.
		switch assets := doc.RawAssets.(type) {
		case nil:
		case []any:
			target.Assets, err = decodeAssets(assets)
		case map[string]any:
			target.Embedded = new(EmbeddedAssets)
			err = decodeTable(assets, target.Embedded)
		default:
			err = fmt.Errorf("assets requires an array of bundle files or an embedding table")
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		target.DebugInfo, err = decodeDebugInfo(doc.RawDebugInfo)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		target.Dependencies, target.LocalDependencies, target.LocalWholeArchive, err = decodeTargetDependencies(doc.RawDependencies)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		target.Configure, err = decodeConfigure(doc.LegacyConfigure, doc.ConfigureArray)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		if doc.RawPlatform != nil {
			target.Platform = make([]Platform, len(doc.RawPlatform))
			for j, branch := range doc.RawPlatform {
				platform := branch.Platform
				platform.Assets, err = decodeAssets(branch.RawAssets)
				if err != nil {
					return nil, fmt.Errorf("%s.platform[%d]: %w", field, j, err)
				}
				platform.Dependencies, platform.LocalDependencies, platform.LocalWholeArchive, err = decodeTargetDependencies(branch.RawDependencies)
				if err != nil {
					return nil, fmt.Errorf("%s.platform[%d]: %w", field, j, err)
				}
				target.Platform[j] = platform
			}
		}
		targets[i] = target
	}
	return targets, nil
}

// decodeTargetDependencies 保留所有依赖的原始次序，
// 并为表形式的本地依赖单独记录公开性和整库链接要求。
// 显式的 public = false 仍然要写入映射，否则会与字符串简写混淆。
// decodeTargetDependencies preserves the original order of all dependencies and separately tracks
// visibility and whole-archive requirements for table-form local dependencies.
// An explicit public = false must still be recorded to distinguish it from a string shorthand.
func decodeTargetDependencies(raw []any) ([]string, map[string]bool, map[string]bool, error) {
	if raw == nil {
		return nil, nil, nil, nil
	}
	names := make([]string, len(raw))
	var local, wholeArchive map[string]bool
	for i, item := range raw {
		switch item := item.(type) {
		case string:
			names[i] = item
		case map[string]any:
			var dep struct {
				// Name 为同包内被引用库目标的名称。
				// Name is the referenced library target name within the same package.
				Name string `toml:"name"`
				// Public 指示是否将该本地依赖的公开接口继续向上游传播。
				// Public indicates whether to re-export this local dependency's public interface.
				Public bool `toml:"public"`
				// WholeArchive 为 true 时要求链接器保留该库的全部符号。
				// WholeArchive instructs the linker to retain all symbols from this library when true.
				WholeArchive bool `toml:"whole-archive"`
			}
			if err := decodeTable(item, &dep); err != nil {
				return nil, nil, nil, fmt.Errorf("dependencies[%d]: %w", i, err)
			}
			names[i] = dep.Name
			// 惰性分配映射，仅在确实出现表形式依赖或 whole-archive 声明时占用内存；
			// 即使 Public 为 false 也须写入 local，以区分表形式本地依赖与字符串简写。
			// Lazily allocate maps only when table dependencies or whole-archive flags appear;
			// always write to local even when Public is false to distinguish table entries from string shorthands.
			if local == nil {
				local = make(map[string]bool)
			}
			local[dep.Name] = dep.Public
			if dep.WholeArchive {
				if wholeArchive == nil {
					wholeArchive = make(map[string]bool)
				}
				wholeArchive[dep.Name] = true
			}
		default:
			return nil, nil, nil, fmt.Errorf("dependencies[%d]: expected a name or a local dependency table", i)
		}
	}
	return names, local, wholeArchive, nil
}

// decodeProfiles 统一各配置的调试信息写法。错误带上配置名，便于定位具体的 profiles 表。
// decodeProfiles normalizes debug-info representations across profiles and includes the profile name in errors.
func decodeProfiles(raw map[string]profileDocument) (map[string]Profile, error) {
	if raw == nil {
		return nil, nil
	}
	profiles := make(map[string]Profile, len(raw))
	for _, name := range sortedKeys(raw) {
		doc := raw[name]
		debug, err := decodeDebugInfo(doc.RawDebugInfo)
		if err != nil {
			return nil, fmt.Errorf("profiles.%s: %w", name, err)
		}
		profile := doc.Profile
		profile.DebugInfo = debug
		profiles[name] = profile
	}
	return profiles, nil
}

// ValidateProfilesTOML 对内联文档复用工程配置的严格解码、兼容转换和语义校验。
// ValidateProfilesTOML validates inline profile TOML using strict decoding, compatibility conversion, and semantic checks.
func ValidateProfilesTOML(data []byte) error {
	var doc struct {
		// Profiles 为以配置名为键的构建配置表。
		// Profiles maps profile names to their raw TOML definitions.
		Profiles map[string]profileDocument `toml:"profiles"`
	}
	if err := decode(data, &doc); err != nil {
		return err
	}
	profiles, err := decodeProfiles(doc.Profiles)
	if err != nil {
		return err
	}
	return validateProfiles(profiles)
}

// decodeDebugInfo 把旧布尔值转换为 full 或 none，缺省保留空值供后续继承。
// 非空字符串的取值范围由配置校验阶段检查。
// decodeDebugInfo converts legacy booleans to "full" or "none" and keeps nil as empty for later inheritance.
// Allowed values for non-empty strings are validated during profile validation.
func decodeDebugInfo(raw any) (string, error) {
	switch value := raw.(type) {
	case nil:
		return "", nil
	case bool:
		if value {
			return "full", nil
		}
		return "none", nil
	case string:
		if value != "" {
			return value, nil
		}
	}
	return "", fmt.Errorf("debug-info must be a boolean or one of none, line-tables and full")
}
