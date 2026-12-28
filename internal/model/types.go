// Package model 定义工程清单、注册表配方和解析后的依赖图。
// 解析入口把多种 TOML 写法转为统一结构，求解和构建阶段只消费通过校验的字段。
// Package model defines project manifests, registry recipes, and resolved dependency graphs.
// Parsing normalizes multiple TOML forms into unified structs so resolution and build stages consume only validated fields.
package model

// Manifest 复用工程与配方共有的目标、依赖和特性声明。
// 具体允许哪些表由解析入口决定。部分字段只用于本地选择，序列化为 JSON 时会省略。
// 普通依赖面向目标平台，开发依赖用于开发场景，构建依赖提供在主机上运行的工具。
// PairedDependencies 以主机工具名为键，指向需要与它配套的目标库，供跨平台求解时检查。
// Manifest shares target, dependency, and feature declarations between projects and recipes.
// Allowed sections depend on the parser entry point; local-only fields are omitted from JSON output.
// dependencies target the output platform, dev-dependencies apply to tests/dev, and build-dependencies run on the host.
// PairedDependencies maps host tool names to companion target libraries verified during cross-platform resolution.
type Manifest struct {
	// Format 为清单格式版本：工程支持 1 与 2，配方仅支持 1。
	// Format is the manifest format version (1 or 2 for projects; 1 only for recipes).
	Format int `toml:"format"`
	// Environments 为格式 2 工程专属的本地环境策略表，不参与 JSON 输出。
	// Environments holds local environment policies for format-2 projects (omitted from JSON).
	Environments map[string]Environment `toml:"environments,omitempty" json:"-"`
	// Project 为工程专属的构建系统选择，配方禁止声明。
	// Project configures the project build system; forbidden in recipes.
	Project *Project `toml:"project,omitempty" json:"-"`
	// Package 为本地工程包元数据（纯组织工作区可省略）。
	// Package holds local project package metadata (optional for virtual workspaces).
	Package Package `toml:"package"`
	// Port 为注册表配方专属元数据，工程禁止声明。
	// Port holds registry recipe metadata; forbidden in project manifests.
	Port Port `toml:"port"`
	// Workspace 定义成员列表、求解矩阵与共享依赖。
	// Workspace defines workspace members, the resolution matrix, and shared dependencies.
	Workspace Workspace `toml:"workspace"`
	// Targets 列出包或配方内声明的全部构建目标。
	// Targets lists all build targets declared in the package or recipe.
	Targets []Target `toml:"targets"`
	// Dependencies 声明目标平台的常规依赖。
	// Dependencies declares regular dependencies for the target platform.
	Dependencies map[string]Dependency `toml:"dependencies"`
	// DevDependencies 声明仅对测试目标可见的开发依赖（配方禁止声明）。
	// DevDependencies declares dev/test-only dependencies (forbidden in recipes).
	DevDependencies map[string]Dependency `toml:"dev-dependencies" json:",omitempty"`
	// BuildDependencies 声明在宿主平台运行的构建工具依赖。
	// BuildDependencies declares build-tool dependencies executed on the host platform.
	BuildDependencies map[string]Dependency `toml:"build-dependencies"`
	// Overrides 为工程级依赖来源或版本覆盖表（配方禁止声明）。
	// Overrides specifies project-level dependency source or version overrides (forbidden in recipes).
	Overrides map[string]Dependency `toml:"overrides"`
	// Patches 按 "registry/name" 键保存工作区级补丁列表（配方禁止声明）。
	// Patches maps "registry/name" keys to workspace-level patch lists (forbidden in recipes).
	Patches map[string][]Patch `toml:"patches"`
	// Features 定义本包可选特性及其激活的依赖或子特性。
	// Features defines optional package features and the dependencies or sub-features they enable.
	Features map[string][]string `toml:"features"`
	// MutexFeatures 声明互斥特性组，每组至少包含两个本包特性。
	// MutexFeatures declares mutually exclusive feature groups (each containing at least two package features).
	MutexFeatures [][]string `toml:"mutex-features"`
	// Profiles 定义命名构建配置（debug/release 可省略默认声明）。
	// Profiles defines named build profiles (default debug/release declarations may be omitted).
	Profiles map[string]Profile `toml:"profiles"`
	// Source 描述配方源码的来源地址、摘要与补丁信息（工程禁止声明）。
	// Source describes recipe source URLs, digests, and patches (forbidden in project manifests).
	Source Source `toml:"source"`
	// Build 指定配方构建驱动（"native"、"header-only" 或 "prebuilt"）。
	// Build specifies the recipe build driver ("native", "header-only", or "prebuilt").
	Build Build `toml:"build"`
	// Artifacts 列出配方提供的预编译产物变体（仅 native 或 prebuilt 驱动允许）。
	// Artifacts lists prebuilt artifact variants provided by the recipe (native or prebuilt driver only).
	Artifacts []PrebuiltArtifact `toml:"artifacts,omitempty" json:",omitempty"`
	// Supports 列出配方声称支持的平台条件组合列表（任一项满足即视为支持）。
	// Supports lists platform condition sets claimed to be supported by the recipe (any match suffices).
	Supports []map[string]string `toml:"supports"`
	// PairedDependencies 以主机构建依赖名为键，指向需与其配对的目标侧常规依赖名。
	// PairedDependencies maps host build-dependency names to their paired target-side dependencies.
	PairedDependencies map[string]string `toml:"paired-dependencies"`
	// Registries 为工程级逻辑注册表名到稀疏索引地址的映射。
	// Registries maps logical registry names to sparse-index URLs for the project.
	Registries map[string]Registry `toml:"registries,omitempty" json:"-"`
	// Mirrors 为规范化注册表 URL 前缀到镜像基址的映射。
	// Mirrors maps normalized registry URL prefixes to mirror base URLs.
	Mirrors map[string]string `toml:"mirrors,omitempty" json:"-"`
}

// 工程入口有三种选择。kaede 使用自身清单，cmake-native 在进程内读取受支持的 CMake 声明，
// cmake-external 使用外部配置流程。
// Project build-system entry points: kaede uses its native manifest, cmake-native parses supported CMake
// declarations in-process, and cmake-external delegates to an external configure flow.
const (
	BuildSystemKaede         = "kaede"
	BuildSystemCMakeNative   = "cmake-native"
	BuildSystemCMakeExternal = "cmake-external"
)

// Project 指定工程使用的构建系统和编译期检查。指针区分未设置和显式给出的空字符串。
// Project selects the build system and compile-time checks. A pointer distinguishes an unset value from an empty string.
type Project struct {
	// BuildSystem 为可选的构建系统标识（kaede、cmake-native 或 cmake-external）。
	// BuildSystem is the optional build system identifier (kaede, cmake-native, or cmake-external).
	BuildSystem *string `toml:"build-system,omitempty"`
	// MemorySafe 要求工作区源码通过 KCC 内存检查。
	// MemorySafe requires KCC memory checks for workspace sources.
	MemorySafe bool `toml:"memory-safe,omitempty"`
}

// Package 保存本地包身份及发布信息。Include 和 Exclude 控制打包范围，
// 与各构建目标的源文件匹配规则分开处理。
// Package holds local package identity and publication metadata. Include and Exclude control packaging scope
// separately from per-target source globs.
type Package struct {
	// Name 为包名；Version 为语义版本号。
	// Name is the package name; Version is its semantic version.
	Name    string `toml:"name"`
	Version string `toml:"version"`
	// Edition 为默认 C++ 标准版本标识；ABI 为包级 ABI 契约（c 或 c++）。
	// Edition is the default C++ edition; ABI is the package-level ABI contract (c or c++).
	Edition string `toml:"edition"`
	ABI     string `toml:"abi"`
	// License 与 LicenseFile 指定 SPDX 许可证标识和包内许可证文件路径。
	// License and LicenseFile specify the SPDX license identifier and package-relative license file path.
	License     string `toml:"license,omitempty" json:",omitempty"`
	LicenseFile string `toml:"license-file,omitempty" json:",omitempty"`
	// Description 与 Repository 为包简介和上游仓库地址。
	// Description and Repository hold the package summary and upstream repository URL.
	Description string `toml:"description,omitempty" json:",omitempty"`
	Repository  string `toml:"repository,omitempty" json:",omitempty"`
	// Include 与 Exclude 为发布打包时的文件包含和排除模式。
	// Include and Exclude are file inclusion and exclusion patterns for packaging.
	Include []string `toml:"include,omitempty" json:",omitempty"`
	Exclude []string `toml:"exclude,omitempty" json:",omitempty"`
}

// Port 描述注册表配方。Version 对应上游版本，Revision 允许同一版本保留多次配方修订。
// Port describes a registry recipe. Version tracks the upstream version while Revision indexes recipe revisions for the same version.
type Port struct {
	// Description、License、LicenseFile 和 Repository 为配方的发布元数据。
	// Description, License, LicenseFile, and Repository hold publication metadata for the recipe.
	Description string `toml:"description,omitempty" json:",omitempty"`
	License     string `toml:"license,omitempty" json:",omitempty"`
	LicenseFile string `toml:"license-file,omitempty" json:",omitempty"`
	Repository  string `toml:"repository,omitempty" json:",omitempty"`
	// Name、Version 与 ABI 为配方标识、上游语义版本与 ABI 契约。
	// Name, Version, and ABI specify the recipe name, upstream semantic version, and ABI contract.
	Name    string `toml:"name"`
	Version string `toml:"version"`
	ABI     string `toml:"abi"`
	// Revision 为正整数配方修订号；Edition 为默认 C++ 标准标识。
	// Revision is the positive recipe revision number; Edition is the default C++ edition.
	Revision int    `toml:"revision"`
	Edition  string `toml:"edition"`
}

// Dependency 表示一条尚未求解的依赖请求。来源和版本用于筛选候选，
// When 和 Optional 控制是否启用，Public 控制依赖如何向下游传播。
// 特性参与包级求解，组件选择该依赖提供的具体库目标。
//
// Path 指向本地包目录，Prefix 指向已安装的 SDK。直接下载时用 URL 定位归档，
// 用 SHA256 核对原始字节。可选的 Port 指向工作区中的配方目录。
// Dependency represents an unresolved dependency request. Source and version constrain candidates,
// When and Optional govern activation, and Public controls downstream propagation.
// Features participate in package-level resolution; Components select specific library targets.
//
// Path points to a local package directory, Prefix to an installed SDK, URL/SHA256 to a direct archive download,
// and optional Port to a workspace recipe directory.
type Dependency struct {
	// Registry 指定逻辑注册表名；Version 为语义版本请求或精确版本。
	// Registry names the logical registry; Version specifies the version requirement or exact version.
	Registry string `toml:"registry"`
	Version  string `toml:"version"`
	// Path 为本地源码包目录，Prefix 为已安装 SDK 目录。
	// Path locates a local source package; Prefix locates an installed SDK prefix.
	Path   string `toml:"path,omitempty"`
	Prefix string `toml:"prefix,omitempty" json:",omitempty"`
	// URL 与 SHA256 用于直接归档来源定位与原始字节校验。
	// URL and SHA256 locate and verify direct archive downloads.
	URL    string `toml:"url,omitempty" json:"-"`
	SHA256 string `toml:"sha256,omitempty" json:",omitempty"`
	// Port 指向工作区内的自定义配方目录。
	// Port points to a custom recipe directory within the workspace.
	Port string `toml:"port,omitempty" json:",omitempty"`
	// Features 与 Components 分别指定启用的包特性与选取的组件目标。
	// Features and Components select package features and specific component targets respectively.
	Features   []string `toml:"features"`
	Components []string `toml:"components,omitempty" json:",omitempty"`
	// Public 控制传递暴露；Optional 表示仅在特性激活时引入。
	// Public controls transitive exposure; Optional marks dependencies activated only by features.
	Public   bool `toml:"public"`
	Optional bool `toml:"optional"`
	// When 为启用该依赖的平台/矩阵条件。
	// When specifies platform or matrix conditions under which this dependency applies.
	When map[string]string `toml:"when"`
	// WholeArchive 要求以整库方式链接；Workspace 表示继承工作区共享依赖声明。
	// WholeArchive requests whole-archive linking; Workspace inherits from workspace.dependencies.
	WholeArchive bool `toml:"whole-archive" json:"-"`
	Workspace    bool `toml:"workspace,omitempty" json:",omitempty"`
}

// Workspace 汇总成员目录、共享依赖和求解矩阵。成员通过 workspace 显式继承共享声明。
// Workspace groups member directories, shared dependencies, and the resolution matrix.
// Members opt into shared declarations explicitly via workspace = true.
type Workspace struct {
	// Members 为成员包相对目录列表。
	// Members lists workspace member subdirectories.
	Members []string `toml:"members"`
	// ResolveTargets 为跨平台求解矩阵行列表。
	// ResolveTargets defines rows of the multi-target resolution matrix.
	ResolveTargets []ResolveTarget `toml:"resolve-targets"`
	// DefaultTarget 为未显式指定目标时的默认产物平台。
	// DefaultTarget is the default output platform when none is specified.
	DefaultTarget string `toml:"default-target"`
	// Dependencies 为供工作区成员继承的共享依赖声明表。
	// Dependencies holds shared dependency declarations inheritable by members.
	Dependencies map[string]Dependency `toml:"dependencies" json:",omitempty"`
}

// ResolveTarget 定义一次求解的输入组合。Host 负责运行构建工具，Target 是最终产物的平台，
// 同一平台组合还可按根特性和自定义条件区分。
// ResolveTarget defines one input row for dependency resolution: Host runs build tools, Target is the output platform,
// and identical platform pairs may be differentiated by root features and custom conditions.
type ResolveTarget struct {
	// Host 为运行构建工具的宿主平台；Target 为最终产物目标平台。
	// Host runs build tools; Target is the final output platform.
	Host   string `toml:"host"`
	Target string `toml:"target"`
	// RootFeatures 为本次求解激活的根包特性列表。
	// RootFeatures lists root package features enabled for this resolution row.
	RootFeatures []string `toml:"root-features"`
	// Conditions 为本次求解附加的自定义条件键值映射。
	// Conditions provides custom condition key-value pairs for this resolution row.
	Conditions map[string]string `toml:"conditions"`
}

// Target 描述包内一个构建目标。名称用于包内依赖和导出，Kind 决定产物类型。
// 可选布尔值用指针区分沿用配置与显式关闭。
// Dependencies 保留声明顺序。LocalDependencies 用键是否存在标识表形式的本地依赖，
// 对应的布尔值表示该依赖是否公开。
//
// When 决定整个目标是否可用，Platform 中匹配的分支再补充源码、宏和依赖。
// IncludeDirs 仅供自身编译，PublicHeaders 中的目录还会提供给使用方。
// Assets 随产物分发，Embedded 在编译期嵌入数据。
// Target describes one build target within a package. Name identifies it for local links and exports; Kind sets the output type.
// Optional booleans use pointers to distinguish inheritance from explicit false.
// Dependencies preserves declaration order; LocalDependencies keys mark table-form local dependencies and values record publicness.
//
// When gates the entire target, matching Platform branches add sources/defines/deps,
// IncludeDirs are private, PublicHeaders are exported, Assets are bundled, and Embedded embeds data at compile time.
type Target struct {
	// WASI 声明 WASI 目标可执行或测试目标所需的权限集合。
	// WASI declares capability permissions for WASI bin or test targets.
	WASI *WASIPermissions `toml:"wasi,omitempty" json:",omitempty"`
	// Export 为库目标对外导出的 CMake 和 pkg-config 命名元数据。
	// Export holds CMake and pkg-config export naming metadata for library targets.
	Export *TargetExport `toml:"export,omitempty" json:",omitempty"`
	// ConsumerTest 标记仅用于工程测试目标的消费方集成测试。
	// ConsumerTest marks a project test target as a consumer integration test.
	ConsumerTest bool   `toml:"consumer-test,omitempty" json:",omitempty"`
	Name         string `toml:"name"`
	// PCH 为原生编译目标可选的单个包内相对预编译头文件。
	// PCH is an optional single package-relative precompiled header for native compiling targets.
	PCH string `toml:"pch,omitempty" json:",omitempty"`
	// Kind 为目标类型："bin"、"test"、"staticlib"、"sharedlib"、"header-only" 或 "lib"。
	// Kind is the target type: "bin", "test", "staticlib", "sharedlib", "header-only", or "lib".
	Kind string `toml:"kind"`
	// DefaultExport 用指针区分未设置（库目标默认导出）与显式 false。
	// DefaultExport uses a pointer to distinguish unset (exported by default) from explicit false.
	DefaultExport    *bool             `toml:"default-export,omitempty" json:",omitempty"`
	When             map[string]string `toml:"when"`
	Sources          []string          `toml:"sources"`
	Exclude          []string          `toml:"exclude"`
	CStandard        string            `toml:"c-standard"`
	CXXStandard      string            `toml:"cxx-standard"`
	Optimization     string            `toml:"optimization"`
	Warnings         string            `toml:"warnings"`
	WarningsAsErrors *bool             `toml:"warnings-as-errors"`
	Exceptions       *bool             `toml:"exceptions"`
	RTTI             *bool             `toml:"rtti"`
	Visibility       string            `toml:"visibility"`
	Subsystem        string            `toml:"subsystem"`
	DebugInfo        string            `toml:"debug-info"`
	PublicHeaders    []string          `toml:"public-headers"`
	PublicHeaderMap  map[string]string `toml:"public-header-map" json:",omitempty"`
	Synthesize       []Synthesis       `toml:"synthesize" json:",omitempty"`
	Generate         []Generator       `toml:"generate" json:",omitempty"`
	IncludeDirs      []string          `toml:"includes"`
	Defines          []string          `toml:"defines"`
	PublicDefines    []string          `toml:"public-defines"`
	SystemLibraries  []string          `toml:"system-libraries"`
	Dependencies     []string          `toml:"dependencies"`
	// LocalDependencies 由解码阶段填充，仅收录表形式本地依赖（值为其 public 标志）。
	// LocalDependencies is populated during decoding with table-form local dependencies (value is public flag).
	LocalDependencies map[string]bool `toml:"-"`
	// LocalWholeArchive 由解码阶段填充，记录声明了 whole-archive = true 的本地依赖名。
	// LocalWholeArchive is populated during decoding with local dependencies declaring whole-archive = true.
	LocalWholeArchive map[string]bool `toml:"-"`
	Assets            []Asset         `toml:"assets"`
	// Embedded 由解码阶段从表形式的 assets 字段还原，仅限非预编译的 bin/test 目标。
	// Embedded is decoded from table-form assets and allowed only on non-prebuilt bin/test targets.
	Embedded *EmbeddedAssets `toml:"-" json:",omitempty"`
	Platform []Platform      `toml:"platform"`
	CABI     *CABIContract   `toml:"c-abi"`
	// Configure 在解码前经 AST 改写统一支持单表和数组表写法。
	// Configure accepts both single-table and array-table syntax via AST rewriting before decoding.
	Configure             []Configure `toml:"configure" json:",omitempty"`
	PrebuiltLibrary       string      `toml:"prebuilt-library,omitempty" json:",omitempty"`
	PrebuiltImportLibrary string      `toml:"prebuilt-import-library,omitempty" json:",omitempty"`
	// PrebuiltRuntimeFiles 区分 nil（由 SDK 决定）与显式空切片（要求无运行时文件）。
	// PrebuiltRuntimeFiles distinguishes nil (determined by SDK) from explicit empty slice (require no runtime files).
	PrebuiltRuntimeFiles []string `toml:"prebuilt-runtime-files,omitempty" json:",omitempty"`
}

// Platform 保存命中 When 后要应用的目标增量，便于共用主体配置并按平台补充源码与链接项。
// Platform holds target deltas applied when When matches, allowing shared base config with per-platform additions.
type Platform struct {
	// When 为激活该平台分支的条件集合（必须非空）。
	// When holds conditions activating this branch (must be non-empty).
	When              map[string]string `toml:"when"`
	Assets            []Asset           `toml:"assets"`
	Sources           []string          `toml:"sources"`
	Exclude           []string          `toml:"exclude"`
	SystemLibraries   []string          `toml:"system-libraries"`
	IncludeDirs       []string          `toml:"includes"`
	Defines           []string          `toml:"defines"`
	PublicDefines     []string          `toml:"public-defines"`
	Dependencies      []string          `toml:"dependencies"`
	LocalDependencies map[string]bool   `toml:"-"`
	LocalWholeArchive map[string]bool   `toml:"-"`
}

// Asset 从包根目录按文件名或模式选择分发资源。To 为空时保留各文件相对包根的路径。
// Asset selects distributable bundle files relative to the package root; an empty To preserves relative paths.
type Asset struct {
	// From 为源文件路径或通配模式；To 为输出相对路径。
	// From is the source file path or glob; To is the destination relative path.
	From string `toml:"from"`
	To   string `toml:"to"`
}

// Synthesis 列出合成一个翻译单元所需的头文件和私有宏，宏的作用域限于该单元。
// Synthesis describes a synthesized translation unit, including its headers and unit-scoped private defines.
type Synthesis struct {
	// Name 为合成单元名；Language 指定源语言（如 c 或 c++）。
	// Name is the synthesized unit name; Language selects the source language.
	Name     string   `toml:"name"`
	Language string   `toml:"language"`
	Defines  []string `toml:"defines"`
	Includes []string `toml:"includes"`
}

// Profile 汇总编译、链接和运行库选项。Name 取自配置表的键，
// 不作为独立字段读写，合并前保留尚未指定的开关。
// Linkage 决定通用 lib 目标生成静态库还是共享库。
// CXXRuntime 单独控制 C++ 运行库的链接方式，CRT 指定 MSVC 运行库选项。
// Profile aggregates compiler, linker, and runtime options. Name comes from the map key and is not serialized.
// Unset switches remain empty/nil before merging. Linkage selects static or shared output for generic lib targets;
// CXXRuntime controls C++ runtime linkage and CRT selects the MSVC runtime library mode.
type Profile struct {
	CStandard        string   `toml:"c-standard"`
	CXXStandard      string   `toml:"cxx-standard"`
	DebugInfo        string   `toml:"debug-info"`
	Optimization     string   `toml:"optimization"`
	Linkage          string   `toml:"linkage"`
	CXXRuntime       string   `toml:"cxx-runtime"`
	CRT              string   `toml:"crt,omitempty" json:",omitempty"`
	CPU              string   `toml:"cpu"`
	Exceptions       *bool    `toml:"exceptions"`
	RTTI             *bool    `toml:"rtti"`
	Warnings         string   `toml:"warnings"`
	WarningsAsErrors *bool    `toml:"warnings-as-errors"`
	Sanitize         []string `toml:"sanitize"`
	LTO              string   `toml:"lto"`
	Strip            string   `toml:"strip"`
	GCSections       *bool    `toml:"gc-sections"`
	Defines          []string `toml:"defines"`
	Assertions       *bool    `toml:"assertions"`
	Name             string   `toml:"-" json:"-"`
}

// Source 描述取回和还原源码所需的输入。SHA256 校验下载内容，TreeSHA256 校验展开后的树，
// 有补丁时再用 PatchedTreeSHA256 校验应用补丁后的结果。
// Source describes inputs for fetching and materializing upstream source code.
// SHA256 pins the download, TreeSHA256 pins the unpacked tree, and PatchedTreeSHA256 pins the post-patch tree.
type Source struct {
	Kind              string       `toml:"kind"`
	SHA256            string       `toml:"sha256"`
	TreeSHA256        string       `toml:"tree-sha256"`
	PatchedTreeSHA256 string       `toml:"patched-tree-sha256"`
	Patches           []string     `toml:"patches"`
	StripComponents   int          `toml:"strip-components"`
	URLs              []string     `toml:"urls"`
	IncludeFiles      []string     `toml:"include-files"`
	Files             []SourceFile `toml:"files"`
}

// SourceFile 为多文件来源中的单个文件固定相对路径和摘要，多个地址可提供同一份内容。
// SourceFile pins a single file's relative path and digest within a multi-file source; multiple URLs may mirror it.
type SourceFile struct {
	// Path 为源码树内的规范化相对路径；SHA256 为文件内容摘要；URLs 为候选镜像地址。
	// Path is the normalized relative path in the source tree; SHA256 is its digest; URLs are mirror download URLs.
	Path   string   `toml:"path"`
	SHA256 string   `toml:"sha256"`
	URLs   []string `toml:"urls"`
}

// Build 指定配方采用的构建驱动，决定是否需要源码、预编译产物或两者。
// Build selects the recipe build driver, determining whether source, prebuilt artifacts, or both are required.
type Build struct {
	// Driver 为驱动名称："native"、"header-only" 或 "prebuilt"。
	// Driver is the build driver name: "native", "header-only", or "prebuilt".
	Driver string `toml:"driver"`
}

// Graph 表示选定主机、目标和条件后得到的依赖图。Root 与边上的 ID 都指向 Nodes 的键，
// TargetName 是请求构建的目标名，Target 是平台标识。
// Graph represents the resolved dependency graph for a specific host, target, and condition set.
// Root and edge IDs index into Nodes; TargetName is the requested build target and Target is the platform triple.
type Graph struct {
	Root       string
	TargetName string
	Nodes      map[string]*Node
	Host       string
	Target     string
	Conditions map[string]string
	// 继承工作区的内存检查设置。该设置不影响依赖求解。
	// The inherited workspace checks do not affect dependency resolution.
	MemorySafe bool `json:"-"`
}

// Node 保存求解选中的包及构建时可用的输入。
// 同名包可能分别用于主机和目标，沿边查找时应使用 ID。
// NativeSourcePinned 表示已有锁记录固定了原生配方的源码归档和源码树。
// 预编译组件无法使用时，自动回退到源码构建需要这项保证。
// Node holds a resolved package and its build-time inputs. Because the same package name may exist for both
// host and target contexts, always follow edges by ID. NativeSourcePinned indicates that a lock record pins
// the native recipe's source archive and tree, which is required to fall back to building from source.
type Node struct {
	ID              string
	Dir             string
	Manifest        *Manifest
	Deps            []Edge
	Features        []string
	SourcePatches   *SourcePatches
	WorkspaceMember bool `json:"-"`
	// 指向已验证的 SDK 及为当前节点选中的包。
	// Prebuilt points to the verified SDK and selected package for this node.
	Prebuilt           *PrebuiltPackage
	NativeSourcePinned bool

	// 只有在本次求解中已把注册表源码还原到 Dir 并校验后，才能记录此摘要。
	// SourceTreeSHA256 is set only after registry sources have been materialized and verified in Dir.
	SourceTreeSHA256 string
	// 仅当依赖图存活期间已验证的源码始终不可变时，才可复用上述结果。
	// SourceTreeImmutable permits reusing SourceTreeSHA256 only when the verified directory cannot mutate.
	SourceTreeImmutable bool
}

// Edge 保留从请求到实际选择的映射。Context 区分主机和目标，
// Request、Override 留给锁文件和诊断解释选择依据。
// Edge maps a dependency request to the chosen node. Context distinguishes host from target,
// while Request and Override explain selection provenance for lockfiles and diagnostics.
type Edge struct {
	// ID 指向 Graph.Nodes 中被依赖节点的键。
	// ID references the depended-on node key in Graph.Nodes.
	ID string
	// Name 为请求方清单中声明的依赖别名。
	// Name is the dependency alias declared in the requesting manifest.
	Name string
	// Context 区分该边属于宿主构建工具（host）还是目标产物（target）上下文。
	// Context distinguishes host build-tool edges from target artifact edges.
	Context string
	// Request 为原始版本或来源请求，Override 记录生效的覆盖来源（用于锁文件与诊断）。
	// Request records the original requirement; Override records any active override for lockfiles and diagnostics.
	Request  string
	Override string
	// Public 为 true 时将依赖的公开接口继续向下游传递。
	// Public re-exports the dependency's public interface to downstream consumers when true.
	Public bool
	// Dev 标记仅用于开发/测试阶段的依赖边。
	// Dev marks development/test-only dependency edges.
	Dev bool `json:",omitempty"`
	// BuildOnly 标记仅用于构建期执行的主机依赖边，不序列化到 JSON。
	// BuildOnly marks build-time-only host tool edges (omitted from JSON).
	BuildOnly bool `json:"-"`
	// Features 为本条边请求激活的依赖特性集合。
	// Features lists dependency features activated by this edge.
	Features []string
	// Components 为本条边显式选用的依赖库/工具目标名列表。
	// Components lists explicit component target names selected by this edge.
	Components []string `json:",omitempty"`
}
