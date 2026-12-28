// 本文件实现预编译（SDK）组件的身份绑定、依赖校验、头文件完整性复核、运行库放置与平台兼容性检查。
// This file implements identity binding, dependency checks, include integrity verification,
// runtime product placement, and platform compatibility checks for prebuilt (SDK) components.

package build

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/actioncache"
	"kaede/internal/model"
	"kaede/internal/toolchain"
)

// prebuiltUnit 将单个预编译组件与 SDK 文件清单、消费方要求的 C ABI 合约绑定。
// prebuiltUnit binds a single prebuilt component to its SDK file inventory
// and the consumer recipe's optional C ABI contract.
type prebuiltUnit struct {
	sdk       *model.PrebuiltPackage
	component model.PrebuiltComponent
	// contract 是可选的配方 C ABI 合约，非空时校验归档或动态库的导出函数集。
	// contract is the optional recipe C ABI contract; when non-nil, exported functions are verified against it.
	contract *model.CABIContract
}

// sdkModule 按完整源文件路径查找 SDK 模块声明，供扫描和编译阶段识别已预处理的接口。
// sdkModule looks up an SDK module declaration by full source path so scan and compile phases
// can recognize prebuilt module interfaces.
func (u *unit) sdkModule(source string) (model.PrebuiltModule, bool) {
	if u.prebuilt != nil {
		for _, module := range u.prebuilt.component.Modules {
			if u.prebuilt.file(module.Source) == source {
				return module, true
			}
		}
	}
	return model.PrebuiltModule{}, false
}

// cABIBoundary 同时识别从源码构建和预编译组件声明的 C ABI 边界，决定是否传递 C++ 运行库。
// cABIBoundary reports whether a unit declares a C ABI boundary (from source or via a prebuilt component),
// determining whether the C++ runtime is propagated.
func (u *unit) cABIBoundary() bool {
	return u.cABI != nil || u.prebuilt != nil && u.prebuilt.component.CABI
}

// file 将已校验的 SDK 相对路径转换为磁盘路径，空值保持为空以表示没有相应文件。
// file resolves a validated SDK-relative path on disk, keeping empty strings empty to represent absent files.
func (b *prebuiltUnit) file(name string) string {
	if name == "" {
		return ""
	}
	return filepath.Join(b.sdk.Root, filepath.FromSlash(name))
}

// logicalPath 用 SDK 摘要和包内路径代替本机安装位置，作为链接动作中的稳定文件身份。
// logicalPath replaces the local install prefix with the SDK digest and package-relative path
// to give link actions a portable file identity.
func (b *prebuiltUnit) logicalPath(filename string) string {
	name, _ := filepath.Rel(b.sdk.Root, filename)
	return path.Join(actioncache.DependencyPath, "sdk", b.sdk.SHA256, filepath.ToSlash(name))
}

// verifyIncludes 对可变 SDK 逐个核实包含目录中实际存在的文件，再反查清单，
// 避免漏掉被删除的头文件。
// verifyIncludes verifies every present file under include directories of mutable SDKs
// and cross-checks the inventory in reverse so deleted headers are caught.
func (b *prebuiltUnit) verifyIncludes(ctx context.Context) error {
	if b.sdk.Immutable || len(b.component.Includes) == 0 {
		return nil
	}
	root, err := os.OpenRoot(b.sdk.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, dir := range b.component.Includes {
		seen := make(map[string]bool)
		if !exportRelative(dir) {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: unsafe SDK include directory %q", dir)
		}
		err := fs.WalkDir(root.FS(), dir, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if _, err := b.verifiedFile(name); err != nil {
				return err
			}
			seen[name] = true
			return nil
		})
		if err != nil {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK include directory %q: %w", dir, err)
		}
		// 反向检查清单中的所有头文件项，捕获目录内已被删除的文件。
		// Reverse-check inventory entries under dir to detect headers removed from disk.
		for name := range b.sdk.Files {
			if strings.HasPrefix(name, dir+"/") && !seen[name] {
				return fmt.Errorf("ARTIFACT_UNTRUSTED: missing SDK include asset %q", name)
			}
		}
	}
	return nil
}

// prebuiltIncompatible 保留不兼容字段、预期值和实际值，便于上层对具体组件给出诊断。
// prebuiltIncompatible constructs a structured PrebuiltMismatch error retaining the component,
// mismatched field, expected value, and actual value.
func prebuiltIncompatible(name, field string, expected, actual any) error {
	return &model.PrebuiltMismatch{Component: name, Field: field, Expected: expected, Actual: actual}
}

// prebuiltProfileDigest 对生效后的整份配置取摘要，供没有细粒度 ABI 信息的组件比对。
// prebuiltProfileDigest hashes the effective profile JSON for legacy components lacking granular BinaryABI metadata.
func prebuiltProfileDigest(profile model.Profile) string {
	data, _ := json.Marshal(profile)
	return digest(string(data))
}

// bindPrebuilt 核对组件身份、文件布局、特性与依赖，
// 再用 SDK 提供的包含目录、模块和系统库填充构建单元。
// bindPrebuilt validates component identity, asset layout, features, and dependencies,
// then populates the unit with the SDK's include dirs, modules, and system libraries.
func (u *unit) bindPrebuilt(sdk *model.PrebuiltPackage, selected *model.Target, features []string) error {
	key := u.pkg + "/" + u.name
	component, ok := sdk.Components[key]
	if !ok || sdk.Package != "" && sdk.Package != u.pkg {
		return fmt.Errorf("PREBUILT_INCOMPATIBLE: SDK %s has no component %s for this package", sdk.SHA256, key)
	}
	if component.Kind != u.kind {
		return prebuiltIncompatible(key, "linkage", u.kind, component.Kind)
	}
	// 先校验组件归属、链接类型及包身份；来自旧格式归档（Artifact 非空）时允许 Revision 为 0。
	// Validate component ownership, kind, and package identity; allow Revision 0 for legacy archive artifacts.
	if component.Package != u.pkg || component.Name != u.name ||
		component.Version != u.packageVersion || component.ABI != u.packageABI ||
		(component.Revision != u.packageRevision && (sdk.Artifact == nil || component.Revision != 0)) {
		return fmt.Errorf("PREBUILT_INCOMPATIBLE: SDK component %s differs from its resolved package identity or kind", key)
	}
	if !selected.MatchesPrebuiltFiles(component) {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s differs from the recipe's declared prebuilt assets", key)
	}
	if component.CABI && component.ABI != "c" {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s declares a C ABI boundary without ABI c", key)
	}
	if selected.CABI != nil && !component.CABI {
		return fmt.Errorf("RUNTIME_ABI_CONFLICT: SDK component %s lacks its recipe's declared C ABI boundary", key)
	}
	// SDK 清单中的特性名可能带包前缀，剥离后排序比较以消除顺序差异。
	// SDK feature names may carry a package prefix; strip prefixes and sort before comparing.
	wantFeatures := slices.Clone(features)
	haveFeatures := make([]string, 0, len(component.Features))
	for _, feature := range component.Features {
		if index := strings.LastIndexByte(feature, ':'); index >= 0 {
			feature = feature[index+1:]
		}
		haveFeatures = append(haveFeatures, feature)
	}
	slices.Sort(wantFeatures)
	slices.Sort(haveFeatures)
	if !slices.Equal(wantFeatures, haveFeatures) {
		return prebuiltIncompatible(key, "features", wantFeatures, haveFeatures)
	}
	if err := u.checkPrebuiltDependencies(component); err != nil {
		return err
	}
	// 组件已完成源码配置，后续从 SDK 根目录取文件，取消源码树摘要和原有配置、资源生成步骤。
	// The component is already built: read from the SDK root and clear source-tree digest, configure, and assets.
	u.dir = sdk.Root
	u.sourceTreeSHA256 = ""
	u.prebuilt = &prebuiltUnit{sdk: sdk, component: component, contract: selected.CABI}
	u.export = cmp.Or(selected.Export, component.Export)
	u.configure, u.assets = nil, nil
	u.cxx = component.CXX
	u.standard = selected.CXXStandard
	u.defaultExport = component.DefaultExport
	u.publicStandard = prebuiltPublicStandard(component.CXXStandard)
	if component.CXXStandard != 0 && u.publicStandard == "" {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: invalid C++ standard in %s", key)
	}
	u.publicDefines = slices.Clone(component.Defines)
	u.publicIncludes = make([]string, 0, len(component.Includes))
	for _, dir := range component.Includes {
		u.publicIncludes = append(u.publicIncludes, u.prebuilt.file(dir))
	}
	for _, module := range component.Modules {
		source, err := u.prebuilt.verifiedFile(module.Source)
		if err != nil || u.prebuilt.sdk.Files[module.Source].SHA256 != module.SHA256 {
			return fmt.Errorf("ARTIFACT_UNTRUSTED: unverified SDK module source %q", module.Source)
		}
		u.sources = append(u.sources, source)
	}
	if len(component.Modules) != 0 {
		u.standard = component.Options.CXXStandard
		if u.standard == "" {
			u.standard = "c++20"
		}
	}
	u.systemLibraries = slices.Clone(component.SystemLibraries)
	return nil
}

// checkPrebuiltDependencies 分别按顺序核对公开与私有依赖，包括目标名和整库链接属性，
// 防止复用改变链接语义的组件。
// checkPrebuiltDependencies compares public and private dependencies in exact order,
// including target names and whole-archive flags, to prevent reusing components with altered link semantics.
func (u *unit) checkPrebuiltDependencies(component model.PrebuiltComponent) error {
	var public, private []model.PrebuiltDependency
	for _, edge := range u.dependencies {
		dep := model.PrebuiltDependency{Package: edge.unit.pkg, Target: edge.unit.name, WholeArchive: edge.wholeArchive}
		if edge.public {
			public = append(public, dep)
		} else {
			private = append(private, dep)
		}
	}
	if !slices.Equal(public, component.Public) || !slices.Equal(private, component.Private) {
		return fmt.Errorf("PREBUILT_INCOMPATIBLE: %s link dependencies differ from the resolved component graph", u.key)
	}
	return nil
}

// localPrebuiltDependencies 从本地 SDK 的组件清单还原依赖边。为每个依赖构造包视图，
// 再交给同一规划器处理嵌套依赖。
// localPrebuiltDependencies reconstructs dependency edges from a local SDK component manifest,
// projecting each dependency as a package node and reusing visitNode for nested dependencies.
func (b *planner) localPrebuiltDependencies(sdk *model.PrebuiltPackage, pkg, name string) ([]dependency, error) {
	component := sdk.Components[pkg+"/"+name]
	var result []dependency
	for _, group := range []struct {
		deps   []model.PrebuiltDependency
		public bool
	}{{component.Public, true}, {component.Private, false}} {
		for _, edge := range group.deps {
			dependencyID := edge.Package + "/" + edge.Target
			dep, ok := sdk.Components[dependencyID]
			if !ok {
				return nil, fmt.Errorf("ARTIFACT_UNTRUSTED: SDK component %s/%s requires missing %s", pkg, name, dependencyID)
			}
			selected := model.Target{Name: dep.Name, Kind: dep.Kind}
			// 复制 SDK 元数据并把 Package 改写为当前依赖包名，使递归 visitNode 按同一校验路径处理嵌套组件。
			// Copy SDK metadata and set Package to the dependency package so recursive visitNode validates it identically.
			projection := *sdk
			projection.Package = dep.Package
			node := &model.Node{Dir: projection.Root, Prebuilt: &projection, Manifest: &model.Manifest{
				Port: model.Port{Name: dep.Package, Version: dep.Version, ABI: dep.ABI, Revision: dep.Revision},
			}}
			for _, feature := range dep.Features {
				if index := strings.LastIndexByte(feature, ':'); index >= 0 {
					feature = feature[index+1:]
				}
				node.Features = append(node.Features, feature)
			}
			u, err := b.visitNode("sdk/"+projection.SHA256+"/"+dep.Package, node, &selected)
			if err != nil {
				return nil, err
			}
			if edge.WholeArchive && u.kind != "staticlib" {
				return nil, fmt.Errorf("LINK_SEMANTICS_UNAVAILABLE: whole-archive requires a static library, but %s has kind %s", u.key, u.kind)
			}
			result = append(result, dependency{unit: u, public: group.public, wholeArchive: edge.WholeArchive})
		}
	}
	return result, nil
}

// prebuiltPublicStandard 将 SDK 的整数标准等级还原为项目使用的 C++ 标准名，
// 未知等级返回空串交由调用方拒绝。
// prebuiltPublicStandard maps an integer C++ standard level from an SDK back to its canonical name,
// returning empty string for unknown levels so callers reject them.
func prebuiltPublicStandard(level int) string {
	for _, standard := range []string{"c++98", "c++03", "c++11", "c++14", "c++17", "c++20", "c++23", "c++26"} {
		if model.CXXLevel(standard) == level {
			return standard
		}
	}
	return ""
}

// placePrebuiltUnit 为预编译主库、导入库和运行时文件安排发布路径，
// 将清单摘要带到最终产物检查。
// placePrebuiltUnit assigns destination view paths for a prebuilt unit's library, import library,
// and runtime files, carrying expected SHA-256 digests into final product verification.
func placePrebuiltUnit(p *plan, u *unit, domain, main, importLib, target string, destinations map[string]string) ([]pendingProduct, string, string, error) {
	b := u.prebuilt
	u.output, u.importLibrary = b.file(b.component.Library), b.file(b.component.ImportLibrary)
	if main == "" {
		return nil, "", "", nil
	}
	// 依赖静态库放入 archive/<stem>/ 隔离同名归档，与源码构建布局保持一致。
	// Place dependency static archives under archive/<stem>/ to prevent collisions, matching source builds.
	if u.kind == "staticlib" && u != p.root {
		main = filepath.Join("archive", storageStem(u), filepath.Base(main))
	}
	output, implib := filepath.Join(domain, main), ""
	if importLib != "" {
		implib = filepath.Join(domain, importLib)
	}
	var files []pendingProduct
	add := func(name, dest string) error {
		expected := b.sdk.Files[name]
		key := "prebuilt:" + expected.SHA256
		// 同一目的路径只有内容一致时才能合并。若已由工具链运行库占用，还需读取该文件进行比较。
		// Merge duplicate destinations only when content digests match, including against toolchain runtime libraries.
		if existing := destinations[dest]; existing != "" {
			if existing == key {
				return nil
			}
			if p.runtimeLibrary != "" && existing == "runtime:"+p.runtimeLibrary {
				actual, _, err := readProduct(p.runtimeLibrary)
				if err == nil && actual == expected.SHA256 {
					return nil
				}
			}
			return fmt.Errorf("RUNTIME_NAME_CONFLICT: %s conflicts at %s", u.key, filepath.Base(dest))
		}
		destinations[dest] = key
		files = append(files, pendingProduct{source: b.file(name), destination: dest, mode: expected.Mode, expectedSHA256: expected.SHA256})
		return nil
	}
	if err := add(b.component.Library, output); err != nil {
		return nil, "", "", err
	}
	if implib != "" {
		if err := add(b.component.ImportLibrary, implib); err != nil {
			return nil, "", "", err
		}
	}
	for _, name := range b.component.RuntimeFiles {
		dir := "lib"
		if model.OSForTarget(target) == "windows" {
			dir = "bin"
		}
		dest := filepath.Join(domain, dir, path.Base(name))
		if err := add(name, dest); err != nil {
			return nil, "", "", err
		}
		u.runtimeFiles = append(u.runtimeFiles, dest)
	}
	return files, output, implib, nil
}

// checkPrebuiltPlatform 核对 SDK 根目录、内容身份、目标与工具链信息。
// 缺少组件级 ABI 时还要求配置名称一致。
// checkPrebuiltPlatform verifies the SDK root, content digest, target, and toolchain metadata;
// legacy components without BinaryABI must also match the profile name.
func checkPrebuiltPlatform(sdk *model.PrebuiltPackage, tools *toolchain.Tools, profile model.Profile, hasABI bool) error {
	if sdk == nil || tools == nil || !filepath.IsAbs(sdk.Root) || !exportDigestName(sdk.SHA256) {
		return fmt.Errorf("ARTIFACT_UNTRUSTED: incomplete verified SDK input")
	}
	for _, field := range []struct {
		name, expected, actual string
	}{
		{"target", tools.Target, sdk.Target},
		{"toolchain", tools.ID, sdk.Toolchain},
		{"compiler target", tools.CompilerTarget, cmp.Or(sdk.CompilerTarget, tools.CompilerTarget)},
	} {
		if field.expected != field.actual {
			return prebuiltIncompatible(sdk.Package, field.name, field.expected, field.actual)
		}
	}
	if !hasABI && profile.Name != sdk.Profile {
		return prebuiltIncompatible(sdk.Package, "profile", profile.Name, sdk.Profile)
	}
	return nil
}
