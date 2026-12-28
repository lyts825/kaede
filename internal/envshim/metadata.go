// Package envshim 实现环境目录中的独立工具入口，
// 负责读取环境和组件索引、检查状态并转交编译、链接或包查询命令。
//
// Package envshim implements standalone tool entrypoints inside an environment directory,
// loading environment metadata and component indexes, verifying state, and forwarding
// compile, link, or package-query commands.
package envshim

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"kaede/internal/model"
	"kaede/internal/platform"
)

// MetadataFile 是环境的根元数据文件，也是发布事务最后切换的标记。
// MetadataFile is the root metadata file of an environment and the final marker swapped in a publish transaction.
const MetadataFile = "kaede-env.json"

// InstallFile 是安装清单的兼容路径，未使用代次索引的旧环境从这里读取。
// InstallFile is the legacy path of the install manifest used by older environments without generation indexes.
const InstallFile = "share/kaede/install.json"

// Tool 保存工具链根内的程序路径与默认参数，参数中的工具链占位符在启动前展开。
// Tool stores a program path relative to the toolchain root and its default arguments; toolchain placeholders are expanded before launch.
type Tool struct {
	Path string   `json:"path"`           // 工具链根目录内的相对可执行文件路径 / Executable path relative to the toolchain root.
	Args []string `json:"args,omitempty"` // 默认前置参数 / Default leading arguments.
}

// Toolchain 提供独立工具入口所需的工具身份、定位信息和每种驱动的调用方式。
// Toolchain provides the tool identity, location information, and per-driver invocation settings needed by standalone shims.
type Toolchain struct {
	Digest         string   `json:"digest"`          // 64 位十六进制工具链摘要。 / 64-character hex toolchain digest.
	Flavor         string   `json:"flavor"`          // 工具链类别（如 clang、zig、msvc）。 / Toolchain flavor (e.g., clang, zig, msvc).
	CompilerTarget string   `json:"compiler_target"` // 编译器目标三元组。 / Compiler target triple.
	CacheDir       string   `json:"cache_dir"`       // 创建环境时的缓存根目录，可被 KAEDE_CACHE_DIR 覆盖。 / Cache root at environment creation time; may be overridden by KAEDE_CACHE_DIR.
	Root           string   `json:"root,omitempty"`  // 非默认缓存位置时记录工具链绝对根目录；为空时按缓存布局推导。 / Explicit absolute toolchain root when outside the default cache layout.
	CC             Tool     `json:"cc"`              // C 编译器驱动配置 / C compiler driver specification.
	CXX            Tool     `json:"cxx"`             // C++ 编译器驱动配置 / C++ compiler driver specification.
	AR             Tool     `json:"ar"`              // 归档工具配置 / Archiver specification.
	Linker         Tool     `json:"linker"`          // 链接器配置 / Linker specification.
	RuntimeDirs    []string `json:"runtime_dirs"`    // 相对工具链根目录的运行库目录列表。 / Runtime library directories relative to the toolchain root.
}

// Metadata 描述当前环境的绑定目标、依赖选择、隔离和布局策略。
// 代次与摘要把该记录绑定到组件索引和归属清单，项目环境还记录检查过期状态所需的输入身份。
//
// FilesSHA256 校验文件归属清单，InstallSHA256 校验组件索引，LockSHA256 对应依赖锁。
// ProjectRoot 记录从环境目录到工程根的相对路径。恢复工程选项时，
// FeaturesSelected 用来区分未指定特性与显式给出空列表。
//
// Metadata describes the target binding, dependency selection, isolation, and layout policy of an environment.
// Generation and digests bind this record to the component index and ownership manifest, and project environments
// also store input identities required for staleness checks. FilesSHA256 verifies the file ownership manifest,
// InstallSHA256 verifies the component index, LockSHA256 corresponds to the dependency lock, ProjectRoot stores
// the relative path from the environment directory to the project root, and FeaturesSelected distinguishes
// unspecified features from an explicitly empty feature list when restoring project options.
type Metadata struct {
	Generation        string            `json:"generation,omitempty"`         // 当前代次摘要；空串表示未启用代次布局的旧环境。 / Current generation digest; empty for legacy non-generational environments.
	FilesSHA256       string            `json:"files_sha256,omitempty"`       // share/kaede/files.json 的 SHA-256，与 Generation 成对出现。 / SHA-256 of share/kaede/files.json, paired with Generation.
	Environment       string            `json:"environment,omitempty"`        // 仅 project 环境：绑定的命名环境名。 / Project environments only: bound named environment name.
	WorkspaceSHA256   string            `json:"workspace_sha256,omitempty"`   // 仅 project 环境：工作区与配置摘要。 / Project environments only: workspace and profile digest.
	EnvironmentSHA256 string            `json:"environment_sha256,omitempty"` // 命名环境声明摘要，配合 Environment 校验。 / Named environment declaration digest paired with Environment.
	Origins           map[string]string `json:"origins,omitempty"`            // 组件或包的来源映射 / Mapping of component or package origins.
	FeaturesSelected  bool              `json:"features_selected,omitempty"`  // 是否显式选择了特性列表 / Whether a feature list was explicitly specified.
	AutoPrompt        bool              `json:"auto_prompt,omitempty"`        // 是否自动设置 Shell 提示符 / Whether the shell prompt is automatically configured.
	Format            int               `json:"format"`                       // 元数据格式版本，当前固定为 1。 / Metadata schema version, currently fixed at 1.
	Kind              string            `json:"kind"`                         // 取值："project"、"standalone" 或 "ephemeral"。 / Environment kind: "project", "standalone", or "ephemeral".
	Version           string            `json:"kaede_version"`                  // 创建该环境的 kaede 版本 / kaede version that created the environment.
	ProjectRoot       string            `json:"project_root,omitempty"`       // 必须为相对路径（空串或相对环境根目录）。 / Project root path; must be empty or relative to the environment root.
	Member            string            `json:"member"`                       // 选中的工作区成员名称 / Selected workspace member name.
	Target            string            `json:"target"`                       // 目标平台标识 / Target platform identifier.
	Profile           string            `json:"profile"`                      // 构建配置名称 / Build profile name.
	Prebuilt          string            `json:"prebuilt,omitempty"`           // 取值：""、"auto"、"never" 或 "only"。 / Prebuilt policy: "", "auto", "never", or "only".
	Features          []string          `json:"features"`                     // 启用的特性名称列表 / Enabled feature names.
	AllFeatures       bool              `json:"all_features"`                 // 是否启用全部特性 / Whether all features are enabled.
	NoDefaultFeatures bool              `json:"no_default_features"`          // 是否禁用默认特性 / Whether default features are disabled.
	Conditions        map[string]string `json:"conditions"`                   // 条件求值键值对 / Condition key-value pairs.
	Dev               bool              `json:"dev"`                          // 是否包含开发依赖 / Whether dev dependencies are included.
	IncludeSelf       bool              `json:"include_self"`                 // 是否包含自身目标 / Whether the root package itself is included.
	Toolchain         Toolchain         `json:"toolchain"`                    // 绑定的工具链信息 / Bound toolchain specification.
	LockSHA256        string            `json:"lock_sha256"`                  // 依赖锁文件 SHA-256 摘要 / SHA-256 digest of the dependency lockfile.
	InstallSHA256     string            `json:"install_sha256"`               // 组件索引文件 SHA-256 摘要 / SHA-256 digest of the component index file.
	CRT               string            `json:"crt,omitempty"`                // MSVC 运行库模式（MT、MD、MDd）。 / MSVC C runtime mode (MT, MD, MDd).
	CXXRuntime        string            `json:"cxx_runtime"`                  // C++ 运行库链接策略（如 static、shared）。 / C++ runtime link strategy (e.g., static, shared).
	Isolation         string            `json:"isolation"`                    // 取值："strict" 或 "inherit"。 / Environment isolation mode: "strict" or "inherit".
	Layout            string            `json:"layout"`                       // 取值："flat" 或 "isolated"。 / Environment directory layout: "flat" or "isolated".
	Prompt            string            `json:"prompt"`                       // Shell 提示符括号内展示的标签。 / Label shown inside parentheses in the shell prompt.
	DirectComponents  []string          `json:"direct_components"`            // 直接依赖的组件 ID 列表（<pkg>/<target>）。 / Direct component IDs (<pkg>/<target>).
	RegistryDir       string            `json:"registry_dir,omitempty"`       // 可选的包注册表目录路径 / Optional package registry directory path.
}

// Edge 描述组件间的依赖关系，WholeArchive 表示该目标需要整库链接。
// Edge describes a dependency relationship between components; WholeArchive indicates the target must be linked with whole-archive semantics.
type Edge struct {
	Package, Target string // 被依赖的包名与目标名 / Dependent package and target names.
	WholeArchive    bool   // 是否强制整库链接 / Whether to force whole-archive linking.
}

// ID 将依赖边转换为与组件索引一致的包名和目标名组合。
// ID converts the dependency edge into the package/target key format used by the component index.
func (e Edge) ID() string { return e.Package + "/" + e.Target }

// Interface 汇总一个组件提供的编译和链接接口，保留公开与私有依赖的区别及各自顺序。
// Interface summarizes the compile and link interface exported by a component, preserving the distinction and ordering of public and private dependencies.
type Interface struct {
	Name, Kind, Library, ImportLibrary    string   // 目标名、组件类型、主库及导入库路径 / Target name, component kind, primary library, and import library path.
	IncludeDirs, Defines, SystemLibraries []string // 头文件目录、预定义宏与系统库名 / Include directories, preprocessor defines, and system library names.
	Public, Private                       []Edge   // 公开与私有依赖边列表 / Public and private dependency edges.
	CXXStandard                           int      // 最低 C++ 标准年份（如 2020） / Minimum C++ standard year (e.g., 2020).
	CXX                                   bool     // 是否使用 C++ 接口/链接 / Whether the component uses C++.
	CABI                                  bool `json:",omitempty"` // 是否导出 C ABI 接口 / Whether the component exports a C ABI.
}

// Component 将组件来源、构建身份和产物摘要与消费接口关联，
// 供工具入口解析实际头文件及库路径。
//
// Component associates provenance, build identity, and artifact digests with a consumer interface
// so tool shims can resolve actual header and library paths.
type Component struct {
	BuildID         string                 `json:"build_id,omitempty"`                 // 构建标识摘要 / Build identifier digest.
	ArtifactDigest  string                 `json:"artifact_sha256,omitempty"`          // 构建产物 SHA-256 摘要 / Artifact SHA-256 digest.
	Receipt         string                 `json:"receipt,omitempty"`                  // 构建收据相对路径 / Relative path to the build receipt.
	Origin          string                 `json:"source_id,omitempty"`                // 组件来源标识（用于撤销校验） / Source origin ID (used for revocation checks).
	Revision        int                    `json:"revision,omitempty"`                 // 配方或构建修订号 / Recipe or build revision number.
	Features        []string               `json:"features,omitempty"`                 // 构建该组件时启用的特性 / Features enabled when building the component.
	ABI             string                 `json:"abi,omitempty"`                      // ABI 字符串标识 / ABI string identifier.
	BinaryABI       *model.BinaryABI       `json:"binary_abi,omitempty"`               // 结构化二进制 ABI 描述 / Structured binary ABI descriptor.
	Runtime         string                 `json:"cxx_runtime,omitempty"`              // 使用的 C++ 运行库策略 / C++ runtime strategy used by the component.
	RuntimeFiles    []string               `json:"runtime_files,omitempty"`            // 需要随行的运行时文件列表 / Accompanying runtime files.
	Licenses        []string               `json:"licenses,omitempty"`                 // 许可证标识列表 / License identifiers.
	CompilerOptions json.RawMessage        `json:"compiler_options,omitempty"`         // 原始编译器选项 JSON / Raw compiler options JSON.
	DefaultExport   *bool                  `json:"default_export,omitempty"`           // 是否为包默认导出目标 / Whether this is the package's default exported target.
	ProfileSHA      string                 `json:"profile_settings_sha256,omitempty"`  // 构建配置设置摘要 / Digest of profile settings.
	Modules         []model.PrebuiltModule `json:"modules,omitempty"`                  // 预编译 C++ 模块信息 / Prebuilt C++ module descriptors.
	Export          *model.TargetExport    `json:"export,omitempty"`                   // 目标导出元数据 / Target export metadata.
	Package         string                 `json:"package"`                            // 所属包名 / Owning package name.
	Version         string                 `json:"version"`                            // 包版本号 / Package version string.
	Interface       Interface              `json:"interface"`                          // 编译与链接消费接口 / Compile and link interface.
}

// ID 返回组件在当前安装索引中的键，区分同一包的多个目标。
// ID returns the lookup key for this component within an installation index, distinguishing multiple targets in the same package.
func (c Component) ID() string { return c.Package + "/" + c.Interface.Name }

// Installation 保存同一代次的全部组件和共同的构建身份，既可从 SDK 清单读取，
// 也可从环境索引读取。
//
// Installation stores all components belonging to the same generation along with their shared build identity;
// it may be loaded from either an SDK manifest or an environment index.
type Installation struct {
	Generation     string      `json:"generation,omitempty"`      // 所属代次摘要 / Generation digest.
	Target         string      `json:"target,omitempty"`          // 目标平台标识 / Target platform identifier.
	Profile        string      `json:"profile,omitempty"`         // 构建配置名称 / Build profile name.
	Toolchain      string      `json:"toolchain,omitempty"`       // 工具链摘要标识 / Toolchain digest identifier.
	CompilerTarget string      `json:"compiler_target,omitempty"` // 编译器目标三元组 / Compiler target triple.
	Format         int         `json:"format"`                    // 清单格式版本 / Manifest schema version.
	Components     []Component `json:"components"`                // 已安装组件列表 / Installed components.
}

// Digest 计算原始字节的 SHA-256，使用与环境元数据一致的小写十六进制格式。
// Digest computes the SHA-256 of raw bytes as a lowercase hex string matching the environment metadata format.
func Digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// isDigest 检查代次和组件摘要是否为完整的小写十六进制值。
// isDigest reports whether a generation or component digest is a full 64-character lowercase hexadecimal SHA-256 string.
func isDigest(value string) bool {
	_, err := hex.DecodeString(value)
	return len(value) == 64 && err == nil && value == strings.ToLower(value)
}

// IndexFile 为已校验的代次选择组件索引路径，旧环境没有代次字段时回退到安装清单。
// IndexFile selects the component index path for a validated generation, falling back to the legacy install manifest when Generation is empty.
func (m Metadata) IndexFile() string {
	if m.Generation == "" {
		return InstallFile
	}
	return path.Join("generations", m.Generation[:20], "components.json")
}

// relative 验证记录中的文件名为规范的本地相对路径，禁止卷名和上级目录越界。
// relative checks that a recorded filename is a canonical local relative path without volume names or parent-directory traversal.
func relative(name string) bool {
	return name != "." && filepath.IsLocal(filepath.FromSlash(name)) &&
		!strings.ContainsAny(name, "\\:\x00") && path.Clean(name) == name
}

// LoadMetadata 限量读取环境元数据（上限 1 MiB），检查格式、环境类型、工具路径和各组摘要。
// 缺少环境返回 ENV_NOT_FOUND:，内容损坏返回 ENV_CORRUPT:。
//
// LoadMetadata reads environment metadata with a 1 MiB limit and validates its format, kind, tool paths, and digest fields.
// Missing environments return ENV_NOT_FOUND:, while invalid or corrupted records return ENV_CORRUPT:.
func LoadMetadata(root string) (Metadata, error) {
	var m Metadata
	data, err := readLimit(filepath.Join(root, MetadataFile), 1<<20)
	if os.IsNotExist(err) {
		return m, fmt.Errorf("ENV_NOT_FOUND: %s", root)
	}
	if err != nil {
		return m, fmt.Errorf("ENV_CORRUPT: %w", err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("ENV_CORRUPT: %w", err)
	}
	_, digestErr := hex.DecodeString(m.Toolchain.Digest)
	// 联合校验字段枚举、摘要成对约束以及路径相对性：
	// Generation 与 FilesSHA256 必须同时为空或同时为合法小写 SHA-256；
	// WorkspaceSHA256 与 Environment 仅允许出现在 project 环境中；
	// Toolchain.Root 若指定必须是绝对路径，ProjectRoot 若指定必须是相对路径。
	// Jointly validate enum fields, paired digest constraints, and path relativity:
	// Generation and FilesSHA256 must both be empty or both be valid lowercase SHA-256 digests;
	// WorkspaceSHA256 and Environment are only permitted in project environments;
	// Toolchain.Root, if set, must be absolute, and ProjectRoot, if set, must be relative.
	if m.Format != 1 || !slices.Contains([]string{"project", "standalone", "ephemeral"}, m.Kind) ||
		(m.Generation != "" || m.FilesSHA256 != "") && (!isDigest(m.Generation) || !isDigest(m.FilesSHA256)) ||
		m.WorkspaceSHA256 != "" && (m.Kind != "project" || !isDigest(m.WorkspaceSHA256)) ||
		m.Environment != "" && (m.Kind != "project" || !model.ValidEnvironmentName(m.Environment) || len(m.EnvironmentSHA256) != 64) ||
		!slices.Contains([]string{"strict", "inherit"}, m.Isolation) ||
		!slices.Contains([]string{"flat", "isolated"}, m.Layout) ||
		!slices.Contains([]string{"", "auto", "never", "only"}, m.Prebuilt) ||
		m.Target == "" || m.Profile == "" || digestErr != nil || len(m.Toolchain.Digest) != 64 ||
		m.Toolchain.Root != "" && !filepath.IsAbs(m.Toolchain.Root) ||
		m.ProjectRoot != "" && filepath.IsAbs(m.ProjectRoot) {
		return m, fmt.Errorf("ENV_CORRUPT: invalid environment metadata")
	}
	for _, tool := range []Tool{m.Toolchain.CC, m.Toolchain.CXX, m.Toolchain.AR, m.Toolchain.Linker} {
		if !relative(tool.Path) {
			return m, fmt.Errorf("ENV_CORRUPT: invalid tool path %q", tool.Path)
		}
	}
	return m, nil
}

// LoadInstallation 限量读取（上限 32 MiB）并验证组件索引的字节摘要和代次，
// 再核对组件唯一性、目录范围、依赖边及直接组件。
//
// LoadInstallation reads the component index with a 32 MiB limit, verifies its byte digest and generation,
// and validates component uniqueness, directory containment, dependency edges, and direct component references.
func LoadInstallation(root string, m Metadata) (Installation, error) {
	var install Installation
	if m.Generation != "" && !isDigest(m.Generation) {
		return install, fmt.Errorf("ENV_CORRUPT: invalid generation")
	}
	data, err := readLimit(filepath.Join(root, filepath.FromSlash(m.IndexFile())), 32<<20)
	if err != nil {
		return install, fmt.Errorf("ENV_CORRUPT: %w", err)
	}
	if Digest(data) != m.InstallSHA256 {
		return install, fmt.Errorf("ENV_CORRUPT: installation manifest digest does not match the environment record")
	}
	if err := json.Unmarshal(data, &install); err != nil || install.Format != 1 || install.Generation != m.Generation {
		return install, fmt.Errorf("ENV_CORRUPT: invalid installation manifest format (%v)", err)
	}
	components := Index(install)
	if len(components) != len(install.Components) {
		return install, fmt.Errorf("ENV_CORRUPT: installation manifest contains duplicate components")
	}
	for _, c := range install.Components {
		i := c.Interface
		prefix := ""
		// 新布局中每个组件只引用本次构建记录所在目录内的头文件和库，不能串用其他组件或代次的路径。
		// In the generational layout, each component may only reference headers and libraries inside its own build receipt directory, preventing cross-component or cross-generation path access.
		if m.Generation != "" {
			if !isDigest(c.BuildID) || !isDigest(c.ArtifactDigest) || !relative(c.Receipt) || !strings.HasPrefix(c.Receipt, path.Dir(m.IndexFile())+"/pkgs/") ||
				!strings.HasSuffix(c.Receipt, "/"+c.BuildID[:20]+"/receipt.json") {
				return install, fmt.Errorf("ENV_CORRUPT: invalid component receipt %s", c.ID())
			}
			prefix = path.Dir(c.Receipt) + "/"
		}
		for _, dir := range i.IncludeDirs {
			if !relative(dir) || prefix == "" && !strings.HasPrefix(dir, "pkgs/") || prefix != "" && !strings.HasPrefix(dir, prefix+"include/") {
				return install, fmt.Errorf("ENV_CORRUPT: invalid header directory %q", dir)
			}
		}
		for _, file := range []string{i.Library, i.ImportLibrary} {
			if file != "" && (!relative(file) || !(strings.HasPrefix(file, prefix+"lib/") || strings.HasPrefix(file, prefix+"bin/"))) {
				return install, fmt.Errorf("ENV_CORRUPT: invalid library path %q", file)
			}
		}
		for _, e := range slices.Concat(i.Public, i.Private) {
			if _, ok := components[e.ID()]; !ok {
				return install, fmt.Errorf("ENV_CORRUPT: missing component %q", e.ID())
			}
		}
	}
	for _, id := range m.DirectComponents {
		if _, ok := components[id]; !ok {
			return install, fmt.Errorf("ENV_CORRUPT: missing direct component %q", id)
		}
	}
	return install, nil
}

// readLimit 要求普通文件且读取量不超过上限，避免检查文件大小之后内容增长导致超量读取。
// readLimit requires a regular file and caps the bytes read, guarding against concurrent file growth after the size check.
func readLimit(file string, limit int64) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// 通过打开后的句柄 Stat 而非按路径预检，再用 LimitReader 多读 1 字节防止检查后文件被并发追加。
	// Stat the opened handle instead of the path, then read up to limit+1 bytes via LimitReader to catch concurrent appends.
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("invalid or oversized file %s", file)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file is too large: %s", file)
	}
	return data, err
}

// CacheDir 按环境变量、记录的缓存位置和平台默认目录的顺序定位缓存。
// CacheDir resolves the cache directory in order: KAEDE_CACHE_DIR env var, recorded cache location, and platform default cache directory.
func (m Metadata) CacheDir() string {
	if dir := os.Getenv("KAEDE_CACHE_DIR"); dir != "" {
		return dir
	}
	if m.Toolchain.CacheDir != "" {
		return m.Toolchain.CacheDir
	}
	dir, err := platform.DefaultCacheDir()
	if err != nil {
		return "kaede"
	}
	return dir
}

// ToolRoot 显式工具目录优先，否则按工具链摘要定位缓存。MSVC 使用独立目录。
// ToolRoot prefers an explicit toolchain root directory and otherwise resolves it by toolchain digest under the cache, using a dedicated folder for MSVC.
func (m Metadata) ToolRoot() string {
	if m.Toolchain.Root != "" {
		return m.Toolchain.Root
	}
	if m.Target == model.MSVCTarget {
		return filepath.Join(m.CacheDir(), "msvc-toolchains", m.Toolchain.Digest)
	}
	return filepath.Join(m.CacheDir(), "toolchains", m.Toolchain.Digest)
}

// Program 按宿主平台生成环境 bin 目录下的程序路径，在 Windows 上补齐可执行后缀。
// Program constructs the executable path inside the environment bin directory for the host platform, appending .exe on Windows.
func Program(root, name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(root, "bin", name)
}

// Index 以组件标识建立查找表。加载时还会比较表长与原列表长度以发现重复项。
// Index builds a lookup map keyed by component ID; callers compare the map length with the slice length to detect duplicates.
func Index(install Installation) map[string]Component {
	index := make(map[string]Component, len(install.Components))
	for _, c := range install.Components {
		index[c.ID()] = c
	}
	return index
}

// PublicClosure 从直接组件按声明顺序广度优先遍历公开依赖，每个组件只贡献一次编译接口。
// PublicClosure performs a breadth-first traversal of public dependencies starting from roots in declaration order so each component contributes its compile interface once.
func PublicClosure(index map[string]Component, roots []string) []Component {
	var result []Component
	seen := make(map[string]bool)
	queue := slices.Clone(roots)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		c := index[id]
		result = append(result, c)
		for _, dep := range c.Interface.Public {
			queue = append(queue, dep.ID())
		}
	}
	return result
}
