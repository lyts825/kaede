// Package sdkglue 根据安装清单生成可迁移的 pkg-config 和 CMake 配置，供外部构建系统使用。
// Package sdkglue generates relocatable pkg-config and CMake configuration files from install
// manifests for consumption by external build systems.
package sdkglue

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"kaede/internal/envshim"
	"kaede/internal/model"
)

// legacyJSON 保存未显式声明导出元数据的旧包所使用的兼容名称。
// legacyJSON embeds compatibility export names for legacy packages lacking explicit export metadata.
//
//go:embed legacy.json
var legacyJSON []byte

// Generate 为组件分配主名称、检查别名冲突，再以相对于 lib 的路径回调写出配置文件。
// Generate assigns primary pkg-config names, checks alias conflicts, and invokes write with paths
// relative to lib for all generated pkg-config and CMake files.
func Generate(components []envshim.Component, write func(name, content string) error) error {
	var legacy map[string]model.TargetExport
	if err := json.Unmarshal(legacyJSON, &legacy); err != nil {
		return err
	}
	// 第一阶段：按包内组件数和同名目标规则分配唯一的主 pkg-config 名称。
	// Phase 1: assign unique primary pkg-config names based on component count and target-name matching.
	names := make(map[string]string)
	counts := make(map[string]int)
	targetCounts := make(map[string]int)
	for _, c := range components {
		counts[c.Package]++
		targetCounts[c.Interface.Name]++
	}
	// 单组件包使用包名。多组件包只有同名目标保留包名，其余目标附加自身名称。
	// Single-component packages use the package name; in multi-component packages only the matching target keeps it.
	for _, c := range components {
		name := c.Package
		if counts[c.Package] != 1 && c.Interface.Name != name {
			name += "-" + c.Interface.Name
		}
		names[c.ID()] = name
	}
	// 第二阶段：使用小写键检查大小写不敏感的文件名冲突（兼容 Windows 文件系统）。
	// Phase 2: detect case-insensitive filename collisions using lowercased keys for Windows compatibility.
	claimed := make(map[string]string)
	cmakeTargets := make(map[string]string)
	cmakePackages := make(map[string]string)
	configs := make(map[string]*strings.Builder)
	versions := make(map[string]string)
	for id, name := range names {
		if claimed[strings.ToLower(name)] != "" {
			return fmt.Errorf("ENV_CORRUPT: conflicting pkg-config filename %s", name)
		}
		claimed[strings.ToLower(name)] = id
	}
	// 先登记显式别名，再生成便捷别名，避免组件的遍历顺序决定名称归属。
	// Claim explicit aliases before generating convenience aliases so iteration order cannot steal names.
	for _, c := range components {
		if err := model.ValidateTargetExport(c.Export); err != nil {
			return fmt.Errorf("%s: %w", c.ID(), err)
		}
		if c.Export == nil {
			continue
		}
		for _, alias := range c.Export.PkgConfig {
			key := strings.ToLower(alias)
			// 同一组件自身重复声明或与自身主名重叠不视为冲突。
			// Repeating an alias or matching the component's own primary name is not a conflict.
			if id := claimed[key]; id != "" && id != c.ID() {
				return fmt.Errorf("pkg-config alias %q conflicts between %s and %s", alias, id, c.ID())
			}
			claimed[key] = c.ID()
		}
	}
	// 第三阶段：写出主 .pc、不冲突的便捷/显式/旧版别名，并按包聚合 CMake Config 内容。
	// Phase 3: write primary .pc files, non-conflicting aliases, and aggregate per-package CMake configs.
	written := make(map[string]bool)
	for _, name := range names {
		written[strings.ToLower(name)] = true
	}
	for _, c := range components {
		name := names[c.ID()]
		if err := write("pkgconfig/"+name+".pc", pcText(c, names)); err != nil {
			return err
		}
		aliases := []string{}
		// 仅当目标名在全量组件中唯一时，才自动生成不带包名前缀的便捷别名。
		// Emit an unprefixed convenience alias only when the target name is unique across all components.
		if targetCounts[c.Interface.Name] == 1 {
			aliases = append(aliases, c.Interface.Name)
		}
		metadata := c.Export
		// 仅在包级名称能指向明确组件时才采用旧映射，防止把同一套别名赋给整个多组件包。
		// Apply legacy fallbacks only when the package name identifies an unambiguous component.
		if metadata == nil && (counts[c.Package] == 1 || c.Package == c.Interface.Name) {
			if fallback, ok := legacy[c.Package]; ok {
				metadata = &fallback
			}
		}
		if metadata != nil {
			aliases = append(aliases, metadata.PkgConfig...)
		}
		for _, alias := range aliases {
			key := strings.ToLower(alias)
			// 跳过已被写出或被其他组件显式占用的别名，确保显式声明优先。
			// Skip aliases already emitted or explicitly claimed by another component so explicit exports win.
			if alias != "" && !written[key] && (claimed[key] == "" || claimed[key] == c.ID()) {
				if err := write("pkgconfig/"+alias+".pc", pcText(c, names)); err != nil {
					return err
				}
				written[key] = true
			}
		}
		pkg, aliases := cmakeAliases(c, metadata)
		// 跳过保留名 kaede，避免覆盖安装前缀自带的主 Config 包。
		// Skip the reserved name kaede so the prefix's primary CMake Config package is not overwritten.
		if strings.EqualFold(pkg, "kaede") {
			continue
		}
		key := strings.ToLower(pkg)
		if name := cmakePackages[key]; name != "" && name != pkg {
			return fmt.Errorf("CMake package names %q and %q differ only by case", name, pkg)
		}
		cmakePackages[key] = pkg
		// 同一 CMake 包的目标共用配置文件和版本信息，按包合并时必须核对版本一致性。
		// 首行以 NO_DEFAULT_PATH 定位同级 ../kaede，保证整棵安装前缀可整体迁移。
		// Targets sharing a CMake package share one config and version, so versions must match.
		// Using NO_DEFAULT_PATH against sibling ../kaede keeps the entire install prefix relocatable.
		b := configs[pkg]
		if b == nil {
			b = new(strings.Builder)
			b.WriteString("find_package(kaede CONFIG REQUIRED NO_DEFAULT_PATH PATHS \"${CMAKE_CURRENT_LIST_DIR}/../kaede\")\n")
			configs[pkg] = b
			versions[pkg] = c.Version
		} else if versions[pkg] != c.Version {
			return fmt.Errorf("conflicting versions for CMake package %q", pkg)
		}
		target := "kaede::" + c.Package + "::" + c.Interface.Name
		for _, alias := range aliases {
			if id := cmakeTargets[alias]; id != "" && id != c.ID() {
				return fmt.Errorf("CMake alias %q conflicts between %s and %s", alias, id, c.ID())
			}
			cmakeTargets[alias] = c.ID()
			fmt.Fprintf(b, "if(NOT TARGET %s)\n  add_library(%s ALIAS %s)\nendif()\n", alias, alias, target)
		}
		// 兼容旧式 Find<Pkg> 变量约定，统一指向首个导出别名。
		// Populate legacy Find<Pkg> variables pointing at the first exported alias.
		if metadata != nil && metadata.CMakeLegacyVars != "" {
			prefix, alias := metadata.CMakeLegacyVars, aliases[0]
			fmt.Fprintf(b, "set(%s_FOUND TRUE)\nset(%s_LIBRARIES %s)\nset(%s_VERSION_STRING %q)\nget_target_property(%s_INCLUDE_DIRS %s INTERFACE_INCLUDE_DIRECTORIES)\n", prefix, prefix, alias, prefix, c.Version, prefix, alias)
		}
	}
	// 第四阶段：按包名排序写出 Config 与 ConfigVersion，确保输出顺序确定。
	// Phase 4: emit Config and ConfigVersion files in sorted package order for deterministic output.
	packages := make([]string, 0, len(configs))
	for pkg := range configs {
		packages = append(packages, pkg)
	}
	slices.Sort(packages)
	for _, pkg := range packages {
		cfg := configs[pkg]
		if err := write("cmake/"+pkg+"/"+pkg+"Config.cmake", cfg.String()); err != nil {
			return err
		}
		// 请求版本不超过当前包版本即视为兼容，完全相等时额外置位 EXACT。
		// Treat requested versions <= PACKAGE_VERSION as compatible and set EXACT on equality.
		version := fmt.Sprintf(`set(PACKAGE_VERSION %q)
if(PACKAGE_FIND_VERSION VERSION_EQUAL PACKAGE_VERSION)
  set(PACKAGE_VERSION_EXACT TRUE)
endif()
if(NOT PACKAGE_FIND_VERSION VERSION_GREATER PACKAGE_VERSION)
  set(PACKAGE_VERSION_COMPATIBLE TRUE)
endif()
`, versions[pkg])
		if err := write("cmake/"+pkg+"/"+pkg+"ConfigVersion.cmake", version); err != nil {
			return err
		}
	}
	return nil
}

// cmakeAliases 解析 CMake 包名与目标别名，将链接类型占位符替换成当前库类型，
// 缺省时使用包名限定的目标名。
// cmakeAliases resolves the CMake package name and target aliases, expanding {linkage} placeholders
// and defaulting to <pkg>::<target>.
func cmakeAliases(c envshim.Component, metadata *model.TargetExport) (string, []string) {
	pkg := c.Package
	if metadata != nil {
		pkg = cmp.Or(metadata.CMakePackage, pkg)
		if len(metadata.CMakeTargets) != 0 {
			// staticlib/sharedlib 去掉 "lib" 后缀得到 static/shared；其余类型保留原值。
			// Strip the "lib" suffix from staticlib/sharedlib to produce static/shared; keep other kinds as-is.
			linkage := strings.TrimSuffix(c.Interface.Kind, "lib")
			names := make([]string, 0, len(metadata.CMakeTargets))
			for _, name := range metadata.CMakeTargets {
				names = append(names, strings.ReplaceAll(name, "{linkage}", linkage))
			}
			return pkg, names
		}
	}
	return pkg, []string{pkg + "::" + c.Interface.Name}
}

// pcText 用 .pc 文件所在位置反推安装前缀。公开依赖传给所有消费方，
// 共享库的私有依赖不再向外展开。
// pcText renders a relocatable .pc file relative to ${pcfiledir}; public dependencies propagate
// to all consumers while shared libraries omit private dependencies.
func pcText(c envshim.Component, names map[string]string) string {
	i := c.Interface
	var public, private, cflags, privateLibs []string
	for _, edge := range i.Public {
		public = append(public, names[edge.ID()])
	}
	if i.Kind != "sharedlib" {
		for _, edge := range i.Private {
			private = append(private, names[edge.ID()])
		}
	}
	for _, dir := range i.IncludeDirs {
		cflags = append(cflags, `-I"${prefix}/`+dir+`"`)
	}
	// 通过 %q 引号转义保护含空格或特殊字符的宏值。
	// Quote defines with %q to protect macro values containing spaces or special characters.
	for _, define := range i.Defines {
		cflags = append(cflags, fmt.Sprintf("%q", "-D"+define))
	}
	for _, lib := range i.SystemLibraries {
		privateLibs = append(privateLibs, "-l"+lib)
	}
	lib := ""
	// 有导入库时应链接导入库，而运行时加载的动态库仍保留在安装目录中。
	// Link against the import library when present while leaving the runtime DLL in the prefix.
	if file := cmp.Or(i.ImportLibrary, i.Library); file != "" {
		lib = `"${prefix}/` + file + `"`
	}
	// .pc 位于 <prefix>/lib/pkgconfig/，因此通过 ${pcfiledir}/../.. 反推安装前缀。
	// Because .pc files live under <prefix>/lib/pkgconfig/, derive prefix via ${pcfiledir}/../..
	return fmt.Sprintf("prefix=${pcfiledir}/../..\nName: %s\nDescription: kaede %s\nVersion: %s\nRequires: %s\nRequires.private: %s\nCflags: %s\nLibs: %s\nLibs.private: %s\n",
		c.Package, c.ID(), c.Version, strings.Join(public, " "), strings.Join(private, " "),
		strings.Join(cflags, " "), lib, strings.Join(privateLibs, " "))
}
