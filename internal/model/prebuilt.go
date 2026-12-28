// prebuilt.go 定义已校验预编译 SDK 包及其组件、文件记录、C++ 模块接口、依赖与构建选项的数据模型。
// prebuilt.go defines data models for verified prebuilt SDK packages, components, file records,
// C++ module interfaces, dependencies, and compatibility-affecting build options.

package model

import "io/fs"

// PrebuiltPackage 描述已校验的 SDK 前缀及选中的包。组件中所有资源路径都相对于 Root，
// Files 保存核验单个文件所需的信息，便于搬迁后重新检查。
// PrebuiltPackage describes a verified SDK prefix and its selected package. Component asset paths
// are relative to Root, and Files records per-file metadata for re-verification after relocation.
type PrebuiltPackage struct {
	// Root 为已校验 SDK 前缀的根目录；SHA256 为对应归档或前缀内容的摘要。
	// Root is the verified SDK prefix root directory; SHA256 is the digest of the archive or prefix content.
	Root, SHA256 string
	// Target、Profile、Toolchain、CompilerTarget 分别标识产物目标、构建配置、工具链与编译器目标三元组。
	// Target, Profile, Toolchain, and CompilerTarget identify the output target, build profile, toolchain, and compiler triple.
	Target, Profile, Toolchain, CompilerTarget string
	// Package 为本预编译包对应的逻辑包名。
	// Package is the logical package name corresponding to this prebuilt package.
	Package string
	// Components 按目标名索引包内提供的各个预编译组件。
	// Components indexes the prebuilt components provided by this package by target name.
	Components map[string]PrebuiltComponent
	// Files 按相对于 Root 的路径记录包内全部受校验文件的摘要与权限模式。
	// Files maps paths relative to Root to the digest and mode of every verified file in the package.
	Files map[string]PrebuiltFile
	// Artifact 指向本次选中的注册表预编译产物记录（本地 prefix 来源时可为 nil）。
	// Artifact points to the selected registry prebuilt artifact record (nil for local prefix sources).
	Artifact *PrebuiltArtifact
	// Immutable 表示该 SDK 目录在当前构建生命周期内不可变，可安全缓存校验结果。
	// Immutable indicates that this SDK directory will not mutate during the build lifecycle and may be cached.
	Immutable bool
	// LocalPrefix 标记该包来自工程声明的本地 SDK prefix 路径而非下载产物。
	// LocalPrefix marks packages sourced from a project-declared local SDK prefix rather than a downloaded artifact.
	LocalPrefix bool
}

// PrebuiltFile 保存文件内容摘要和权限，恢复 SDK 文件时两者都需要保留。
// PrebuiltFile stores a file's content digest and permission bits, both required when restoring SDK files.
type PrebuiltFile struct {
	// SHA256 为文件原始字节的摘要。
	// SHA256 is the digest of the raw file bytes.
	SHA256 string
	// Mode 为需要保留的文件权限与类型位。
	// Mode is the file permission and type mode to preserve.
	Mode fs.FileMode
}

// PrebuiltComponent 描述已安装目标的编译与链接接口。公开和私有依赖分开保留，
// 以便消费方按实际链接关系传播包含目录、宏和库。
// PrebuiltComponent describes the compile and link interface of an installed target.
// Public and private dependencies are kept separate so consumers propagate includes, defines, and libraries accurately.
type PrebuiltComponent struct {
	// BinaryABI 记录该组件编译时的 ABI 兼容属性。
	// BinaryABI records the ABI compatibility attributes used when compiling this component.
	BinaryABI *BinaryABI
	// Export 保存供 CMake 和 pkg-config 消费方使用的导出元数据。
	// Export stores export metadata consumed by CMake and pkg-config integrations.
	Export *TargetExport
	// Package、Name、Version、ABI、Kind 依次为所属包名、目标名、版本、ABI 声明和目标类型。
	// Package, Name, Version, ABI, and Kind specify the owning package, target name, version, ABI declaration, and target kind.
	Package, Name, Version, ABI, Kind string
	// Revision 为配方修订号，CXXStandard 为编译该组件采用的 C++ 标准年份。
	// Revision is the recipe revision number; CXXStandard is the C++ standard year used to build this component.
	Revision, CXXStandard int
	// CXX 表示组件依赖 C++ 编译/运行环境；CABI 表示仅暴露 C ABI 边界。
	// CXX indicates a C++ compile/runtime dependency; CABI indicates a C-only ABI boundary.
	CXX, CABI bool
	// Library 为主库文件路径，ImportLibrary 为动态库导入库路径，Runtime 为运行库链接方式。
	// Library is the primary library path, ImportLibrary is the DLL import library path, and Runtime is the runtime linkage mode.
	Library, ImportLibrary, Runtime string
	// Includes 与 Defines 为传递给消费方的公开包含目录和公开宏定义。
	// Includes and Defines are public include directories and preprocessor definitions propagated to consumers.
	Includes, Defines []string
	// SystemLibraries 为链接该组件所需的系统库列表。
	// SystemLibraries lists system libraries required when linking against this component.
	SystemLibraries []string
	// RuntimeFiles 为随动态库分发的运行时文件；Licenses 为随包许可证路径；Features 为启用的特性集合。
	// RuntimeFiles lists runtime files redistributed with shared libraries; Licenses lists bundled license paths; Features lists enabled features.
	RuntimeFiles, Licenses, Features []string
	// Public 与 Private 分别记录公开传递依赖和仅用于静态链接闭包传递的私有依赖。
	// Public and Private list public transitive dependencies and private dependencies needed for static link closure.
	Public, Private []PrebuiltDependency
	// Options 保存影响接口兼容性的编译选项摘要。
	// Options records build option summaries that affect interface compatibility.
	Options PrebuiltOptions
	// DefaultExport 为 nil 或 true 表示默认导出该组件；false 表示需通过 components 显式选取。
	// DefaultExport nil or true exports the component by default; false requires explicit selection via components.
	DefaultExport *bool
	// ProfileSettingsSHA256 为生成该组件时的配置摘要，用于比对构建选项一致性。
	// ProfileSettingsSHA256 is the profile settings digest used to produce this component for option consistency checks.
	ProfileSettingsSHA256 string
	// Modules 列出随组件分发的 C++ 模块接口源码清单。
	// Modules lists C++ module interface source files shipped with this component.
	Modules []PrebuiltModule
}

// PrebuiltModule 标识随组件提供的 C++ 模块接口源码。其原生目标文件已在库内，
// 消费方构建模块接口时需要避免重复链接同一份实现。
// PrebuiltModule identifies a C++ module interface source bundled with a component.
// Its native object code is already in the library, so consumers must avoid duplicate linking when compiling interfaces.
type PrebuiltModule struct {
	// Name 为 C++ 模块名称。
	// Name is the C++ module name.
	Name string `json:"name"`
	// Source 为相对于包根目录的模块接口源码路径。
	// Source is the module interface source path relative to the package root.
	Source string `json:"source"`
	// SHA256 为模块接口源码文件的摘要。
	// SHA256 is the SHA-256 digest of the module interface source file.
	SHA256 string `json:"sha256"`
	// Public 指示该模块是否对外公开导出。
	// Public indicates whether this module is publicly exported.
	Public bool `json:"public"`
	// Preprocessed 标记 Source 是否为已预处理过的模块接口文件。
	// Preprocessed marks whether Source is already a preprocessed module interface file.
	Preprocessed bool `json:"preprocessed,omitempty"`
}

// PrebuiltDependency 将依赖定位到包内的具体目标，同时保留整库链接的要求。
// PrebuiltDependency resolves a dependency to a specific target within a package while preserving whole-archive semantics.
type PrebuiltDependency struct {
	// Package 与 Target 定位被依赖的包名和目标名。
	// Package and Target identify the depended-on package and target names.
	Package, Target string
	// WholeArchive 为 true 时要求链接器以整库方式保留该目标的全部符号。
	// WholeArchive requires the linker to retain all symbols from the target when true.
	WholeArchive bool
}

// PrebuiltOptions 保存参与安装接口兼容性判断的构建选项，指针字段区分未声明和显式关闭。
// PrebuiltOptions stores build options relevant to installed-interface compatibility; pointer fields distinguish unset from explicit false.
type PrebuiltOptions struct {
	// CStandard、CXXStandard、CPU、LTO 分别记录语言标准、目标微架构及链接时优化策略。
	// CStandard, CXXStandard, CPU, and LTO record language standards, target CPU architecture, and link-time optimization mode.
	CStandard, CXXStandard, CPU, LTO string
	// Exceptions、RTTI、Assertions 使用指针区分"未声明"与"显式开启/关闭"。
	// Exceptions, RTTI, and Assertions use pointers to distinguish unset from explicit true/false.
	Exceptions, RTTI, Assertions *bool
	// Sanitize 为启用的检测器列表。
	// Sanitize lists enabled sanitizer flags.
	Sanitize []string
}
