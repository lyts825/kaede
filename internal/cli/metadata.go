// metadata.go 生成 `kaede metadata` 命令的结构化 JSON 输出（格式版本 1 与 2），
// 汇总工作区成员、依赖图、包级特性与目标编译接口，并在版本 2 中附带环境与运行权限信息。
//
// metadata.go produces the structured JSON output for `kaede metadata` (schema versions 1 and 2),
// combining workspace members, dependency graphs, package features, target compile interfaces,
// and (in v2) materialized environment and runtime permission declarations.

package cli

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"kaede/internal/build"
	"kaede/internal/env"
	"kaede/internal/envshim"
	"kaede/internal/model"
	"kaede/internal/toolchain"
	"kaede/internal/wasirun"
)

// metadataResult 为外部工具提供带版本号的工作区和依赖图数据。
// 环境与运行时字段仅在对应的格式版本中填充。
// metadataResult exposes versioned workspace and dependency-graph data to external tools.
// Environment and runtime fields are populated only when requested via schema version 2.
type metadataResult struct {
	Environment   *metadataEnvironment `json:"environment,omitempty"` // 仅格式版本 2 填充的当前环境状态。 / Current environment status (populated only for schema version 2).
	SchemaVersion int                  `json:"schema_version"`        // 输出格式版本（1 或 2）。 / Output schema version (1 or 2).
	Workspace     metadataWorkspace    `json:"workspace"`             // 工作区根、成员路径及命名环境。 / Workspace root, member paths, and declared named environments.
	Graphs        []metadataGraph      `json:"graphs"`                // 各目标的依赖图与包构建元数据。 / Per-target dependency graphs and package build metadata.
}

// metadataEnvironment 将当前环境选择与磁盘状态放在一起。
// 只有匹配且可用的已创建环境才附带安装索引和组件数据。
// metadataEnvironment pairs the active environment selection with its on-disk status.
// Installation index and component details are included only when the environment is materialized and matches.
type metadataEnvironment struct {
	Selection    *environmentSelection `json:"selection"`               // 当前命令行与清单合并得到的环境选择。 / Effective environment selection merged from CLI flags and manifest.
	Path         string                `json:"path"`                    // 对应项目环境的磁盘路径。 / On-disk path of the corresponding project environment.
	StaleReasons []string              `json:"stale_reasons,omitempty"` // State 为 "stale" 时的过期原因列表。 / Staleness reasons when State is "stale".
	State        string                `json:"state"`                   // 环境状态：absent、stale、different-selection 或 materialized。 / Environment state: absent, stale, different-selection, or materialized.
	Lock         string                `json:"lock_sha256,omitempty"`   // 环境创建时记录的锁文件摘要。 / Lock file SHA-256 digest recorded when the environment was created.
	Generation   string                `json:"generation,omitempty"`    // 已安装环境的代次标识。 / Generation identifier of the installed environment.
	Toolchain    *metadataToolchain    `json:"toolchain,omitempty"`     // 环境登记的工具链元数据。 / Toolchain metadata recorded by the environment.
	Index        string                `json:"index,omitempty"`         // 安装索引文件路径（仅 materialized 时填充）。 / Installation index file path (only when materialized).
	IndexSHA256  string                `json:"index_sha256,omitempty"`  // 安装索引摘要（仅 materialized 时填充）。 / Installation index digest (only when materialized).
	Direct       []string              `json:"direct,omitempty"`        // 直接安装进环境的组件列表。 / Components directly installed into the environment.
	Installation *envshim.Installation `json:"installation,omitempty"`  // 完整安装清单（仅 materialized 时填充）。 / Full installation manifest (only when materialized).
}

// metadataToolchain 以工具链类型、编译目标和内容摘要描述环境实际绑定的编译器。
// metadataToolchain describes the compiler bound to an environment by flavor, target triple, and content digest.
type metadataToolchain struct {
	Flavor string `json:"flavor"`          // 工具链风味（如 clang、gcc、msvc）。 / Toolchain flavor (e.g., clang, gcc, msvc).
	Target string `json:"compiler_target"` // 编译器的目标平台三元组。 / Compiler target triple.
	Digest string `json:"digest"`          // 工具链内容摘要。 / Toolchain content digest.
}

// environmentMetadata 检查所选项目环境的归属、时效和配置。
// 不存在、已过期及与本次选择不同分别返回可区分的状态。
// environmentMetadata inspects ownership, freshness, and configuration of the selected project environment,
// returning distinct states for absent, stale, different-selection, and materialized environments.
func environmentMetadata(root string, o options) (*metadataEnvironment, error) {
	if o.selection == nil {
		if err := o.selectEnvironment(root); err != nil {
			return nil, err
		}
		if o.selection == nil {
			return nil, usageError("metadata requires a workspace")
		}
	}
	dest := o.selectedEnv(root)
	item := &metadataEnvironment{Path: dest, State: "absent", Selection: o.selection}
	if _, err := os.Stat(filepath.Join(dest, envshim.MetadataFile)); errors.Is(err, os.ErrNotExist) {
		return item, nil
	} else if err != nil {
		return nil, err
	}
	release, err := envshim.ReadLease(dest)
	if err != nil {
		return nil, err
	}
	defer release()
	info, err := env.Inspect(dest, toolchain.BundleDigest())
	if err != nil {
		return nil, err
	}
	if info.Kind != "project" || filepath.Clean(filepath.Join(dest, info.ProjectRoot)) != root {
		return nil, fmt.Errorf("ENV_MISMATCH: %s does not belong to this workspace", dest)
	}
	item.Lock = info.LockSHA256
	item.Generation = info.Generation
	item.Toolchain = &metadataToolchain{Flavor: info.Toolchain.Flavor, Target: info.Toolchain.CompilerTarget, Digest: info.Toolchain.Digest}
	s := o.selection.Settings
	// 先判断已登记环境本身是否过期，再比较本次命令的选择，
	// 避免把临时切换配置误报为已安装环境损坏。
	// Check whether the recorded environment is stale before comparing it against the current flags,
	// so temporary flag overrides are not misreported as environment staleness.
	switch {
	case info.Stale:
		item.State = "stale"
		item.StaleReasons = info.StaleReasons
		return item, nil
	case info.Target != s.Target || info.Profile != s.Profile || o.values["workspace-package"] != "" && info.Member != o.values["workspace-package"] ||
		!maps.Equal(info.Conditions, o.conditions) || !slices.Equal(info.Features, o.features) ||
		info.NoDefaultFeatures != (o.values["no-default-features"] != "") || info.AllFeatures != (o.values["all-features"] != ""):
		item.State = "different-selection"
		return item, nil
	}
	install, err := envshim.LoadInstallation(dest, info.Metadata)
	if err != nil {
		return nil, err
	}
	item.State = "materialized"
	item.Index, item.IndexSHA256 = info.IndexFile(), info.InstallSHA256
	item.Installation, item.Direct = &install, info.DirectComponents
	return item, nil
}

// metadataWorkspace 记录工程根、声明的成员路径和可选的命名环境列表。
// metadataWorkspace records the workspace root path, declared member paths, and optional named environments.
type metadataWorkspace struct {
	Root         string   `json:"root"`                   // 工作区根目录路径。 / Workspace root directory path.
	Members      []string `json:"members"`                // 声明的工作区成员相对路径列表。 / Declared workspace member relative paths.
	Environments []string `json:"environments,omitempty"` // 仅格式版本 2 填充的命名环境列表（已排序）。 / Sorted named environment identifiers (schema v2 only).
}

// metadataGraph 为依赖树的公共图字段补充生效配置和包级构建信息，
// 可通过节点 ID 关联两类数据。
// metadataGraph extends treeGraphResult with the effective profile and per-package build metadata,
// correlated via node IDs.
type metadataGraph struct {
	treeGraphResult
	Profile  string            `json:"profile"`  // 根包生效的构建配置名。 / Effective build profile name for the graph root.
	Packages []metadataPackage `json:"packages"` // 图内各节点的包级构建元数据。 / Per-package build metadata entries in the graph.
}

// metadataPackage 区分包声明的可选特性与节点实际启用的特性，
// 并给出工作区归属、目标及预编译状态。
// metadataPackage distinguishes declared optional features from resolved active features,
// along with workspace membership, targets, and prebuilt status.
type metadataPackage struct {
	ID                 string            `json:"id"`                            // 依赖图中的唯一节点 ID（宿主工具带 host: 前缀）。 / Unique node ID in the graph (host tools carry the host: prefix).
	PairedDependencies map[string]string `json:"paired_dependencies,omitempty"` // 包声明的配对依赖约束。 / Paired dependency constraints declared by the package.
	Directory          string            `json:"directory,omitempty"`           // 包源码或清单目录。 / Package source or manifest directory.
	WorkspaceMember    bool              `json:"workspace_member"`              // 是否属于当前工作区成员包。 / Whether this package is a member of the current workspace.
	DeclaredFeatures   []string          `json:"declared_features"`             // 清单中声明的全部特性名（已排序）。 / Sorted list of all features declared in the manifest.
	Targets            []metadataTarget  `json:"targets"`                       // 匹配当前平台和特性的目标列表。 / Targets matching the active platform and feature conditions.
	Prebuilt           metadataPrebuilt  `json:"prebuilt"`                      // 该包当前采用的预编译状态。 / Current prebuilt status for this package.
}

// metadataTarget 描述应用平台条件与配置后的目标接口，
// 区分公开和私有编译选项、链接输入、运行文件及导出声明。
// metadataTarget describes a target's effective compile interface after platform and profile filtering,
// separating public/private includes and defines, link outputs, runtime files, and export metadata.
type metadataTarget struct {
	Name            string              `json:"name"`                     // 目标名称。 / Target name.
	Kind            string              `json:"kind"`                     // 展开后的目标类型（如 bin、test、staticlib、sharedlib、header-only）。 / Resolved target kind (bin, test, staticlib, sharedlib, header-only).
	PublicIncludes  []string            `json:"public_includes"`          // 对外暴露的头文件目录。 / Include directories exported to dependents.
	PrivateIncludes []string            `json:"private_includes"`         // 目标内部使用的头文件目录。 / Include directories used only while building this target.
	PublicDefines   []string            `json:"public_defines"`           // 传播给下游使用方的宏定义。 / Preprocessor defines propagated to dependents.
	PrivateDefines  []string            `json:"private_defines"`          // 仅用于构建该目标本身的宏定义。 / Preprocessor defines used only while building this target.
	CXXStandard     string              `json:"cxx_standard,omitempty"`   // 目标指定的 C++ 标准。 / C++ language standard configured for the target.
	Output          string              `json:"output,omitempty"`         // 当前构建视图下的主产物路径（宿主工具与预编译组件留空）。 / Primary artifact path in the active build view (empty for host tools and prebuilts).
	Library         string              `json:"library,omitempty"`        // 库目标的归档或共享库路径。 / Archive or shared library path for library targets.
	ImportLibrary   string              `json:"import_library,omitempty"` // Windows 共享库对应的导入库路径。 / Import library path for Windows shared libraries.
	RuntimeFiles    []string            `json:"runtime_files,omitempty"`  // 预编译组件附带的运行期文件（如 DLL/SO）。 / Runtime files bundled with a prebuilt component (e.g., DLL/SO).
	Export          *model.TargetExport `json:"export,omitempty"`         // 目标的 CMake/pkg-config 等导出配置。 / CMake/pkg-config export settings declared for the target.
	Runtime         *metadataRuntime    `json:"runtime,omitempty"`        // 仅格式版本 2 为 bin/test 目标填充的运行环境元数据。 / Runtime execution metadata populated for bin/test targets in schema v2.
}

// metadataRuntime 说明应用可以请求的运行能力。这里只展示声明，不授予实际访问权限，
// 也不包含用户授权的宿主路径或环境变量值。
// metadataRuntime reports the runtime capabilities an app may request. It exposes declarations only,
// granting no access and omitting any user-authorized host paths or environment values.
type metadataRuntime struct {
	Runner      string                 `json:"runner"`                // 执行器类型："native" 或 "kaede-vm"。 / Runner kind: "native" or "kaede-vm".
	ABI         string                 `json:"abi,omitempty"`         // WASI 目标对应的运行期 ABI 版本。 / Runtime ABI version for WASI targets.
	Threads     bool                   `json:"threads,omitempty"`     // 是否为 wasm32-wasip1-threads 多线程目标。 / Whether this targets wasm32-wasip1-threads.
	Permissions *model.WASIPermissions `json:"permissions,omitempty"` // 清单声明的可请求 WASI 权限。 / Requestable WASI permissions declared in the manifest.
	Descriptor  string                 `json:"descriptor,omitempty"`  // 若产物旁存在 <output>.json，则记录该描述文件路径。 / Sidecar <output>.json descriptor path when present as a regular file.
}

// runtimeMetadata 仅为程序和测试目标提供运行方式。
// WASI 目标还列出 ABI、线程模式、权限声明和已经存在的描述文件。
// runtimeMetadata produces execution metadata only for bin and test targets.
// For WASI targets it includes the ABI, thread mode, permission declarations, and sidecar descriptor if present.
func runtimeMetadata(triple string, t metadataTarget, permissions *model.WASIPermissions) *metadataRuntime {
	if t.Kind != "bin" && t.Kind != "test" {
		return nil
	}
	if !model.IsWASI(triple) {
		return &metadataRuntime{Runner: "native"}
	}
	if permissions == nil {
		permissions = &model.WASIPermissions{}
	}
	r := &metadataRuntime{Runner: "kaede-vm", ABI: wasirun.ABI, Permissions: permissions, Threads: triple == model.WASIThreadsTarget}
	if t.Output != "" {
		if st, err := os.Lstat(t.Output + ".json"); err == nil && st.Mode().IsRegular() {
			r.Descriptor = t.Output + ".json"
		}
	}
	return r
}

// metadataPrebuilt 区分源码构建、存在可选预编译产物和已选中具体变体。
// 仅选中时提供其根路径和摘要。
// metadataPrebuilt distinguishes source builds, available prebuilts, and selected prebuilt variants.
// Root and SHA256 are populated only when a prebuilt variant is selected.
type metadataPrebuilt struct {
	Status string `json:"status"`           // 状态："source"（源码构建）、"available"（存在可选预编译）或 "selected"（已选用）。 / Status: "source", "available", or "selected".
	Root   string `json:"root,omitempty"`   // 已选用预编译包的根目录。 / Root directory of the selected prebuilt package.
	SHA256 string `json:"sha256,omitempty"` // 已选用预编译包的摘要。 / SHA-256 digest of the selected prebuilt package.
}

// printMetadata 按目标图收集依赖与构建元数据。格式 2 在原有图结构上增加环境和运行时信息，
// 格式 1 保持原输出边界。
// printMetadata collects dependency and build metadata per target graph. Schema v2 adds environment
// and runtime information while v1 preserves its original output shape.
func printMetadata(out io.Writer, root, profileName string, graphs []model.Graph, o options) error {
	report := metadataResult{SchemaVersion: 1,
		Workspace: metadataWorkspace{Root: root, Members: []string{}},
		Graphs:    []metadataGraph{}}
	manifest, err := model.LoadManifest(root)
	if err != nil {
		return err
	}
	if o.values["format-version"] == "2" {
		report.SchemaVersion = 2
		report.Workspace.Environments = slices.Sorted(maps.Keys(manifest.Environments))
		report.Environment, err = environmentMetadata(root, o)
		if err != nil {
			return err
		}
	}
	report.Workspace.Members = append(report.Workspace.Members, manifest.Workspace.Members...)
	for _, graph := range orderedTrees(graphs) {
		profile, err := model.EffectiveWorkspaceProfile(profileName, manifest.Profiles, graph.Nodes[graph.Root].Manifest.Profiles)
		if err != nil {
			return err
		}
		result := metadataGraph{treeGraphResult: treeGraph(graph), Profile: profile.Name, Packages: []metadataPackage{}}
		profiles := map[string]model.Profile{graph.Root: profile}
		var profileErr error
		err = walkTreeWithDepth(graph, treeOptions{}, func(id, _ string, node *model.Node, repeated bool, edges []model.Edge) {
			if repeated || profileErr != nil {
				return
			}
			nodeProfile := profiles[id]
			entry := treeNode(id, node)
			for _, edge := range edges {
				entry.Dependencies = append(entry.Dependencies, treeEdge("", edge))
				if _, seen := profiles[edge.ID]; seen {
					continue
				}
				// 普通依赖沿用引入方的配置。原生生成器另起宿主构建，其依赖库也继承生成器的配置，
				// 与构建计划保持一致。
				// Regular dependencies inherit the requester's profile. Build-only native generators resolve
				// their own effective profile so their transitive libraries match the build plan.
				profiles[edge.ID] = nodeProfile
				if edge.BuildOnly {
					profiles[edge.ID], profileErr = model.EffectiveWorkspaceProfile(profileName, manifest.Profiles, graph.Nodes[edge.ID].Manifest.Profiles)
					if profileErr != nil {
						return
					}
				}
			}
			result.Nodes = append(result.Nodes, entry)
			pkg := metadataPackage{ID: id, PairedDependencies: node.Manifest.PairedDependencies, Directory: node.Dir, WorkspaceMember: node.WorkspaceMember,
				DeclaredFeatures: append([]string{}, slices.Sorted(maps.Keys(node.Manifest.Features))...),
				Targets:          []metadataTarget{}, Prebuilt: metadataPrebuilt{Status: "source"}}
			if node.Prebuilt != nil {
				pkg.Prebuilt = metadataPrebuilt{Status: "selected", Root: node.Prebuilt.Root, SHA256: node.Prebuilt.SHA256}
			} else if node.Manifest.Build.Driver == "prebuilt" || len(node.Manifest.Artifacts) != 0 {
				pkg.Prebuilt.Status = "available"
			}
			nodeGraph := graph
			// 宿主工具按宿主平台筛选条件和目标。使用图的副本，避免影响后续目标平台节点的计算。
			// Evaluate host tool conditions against the host target on a copy of graph so subsequent target nodes are unaffected.
			if strings.HasPrefix(id, "host:") {
				nodeGraph.Target = graph.Host
			}
			for _, target := range node.Manifest.Targets {
				if model.MatchesFeatureConditions(target.When, nodeGraph.Host, nodeGraph.Target, nodeGraph.Conditions, node.Features) {
					item := metadataTargetFor(root, nodeGraph, node, entry.Name, target, nodeProfile)
					if report.SchemaVersion == 2 {
						item.Runtime = runtimeMetadata(nodeGraph.Target, item, target.WASI)
					}
					pkg.Targets = append(pkg.Targets, item)
				}
			}
			result.Packages = append(result.Packages, pkg)
		})
		if err != nil {
			return err
		}
		if profileErr != nil {
			return profileErr
		}
		report.Graphs = append(report.Graphs, result)
	}
	return writeJSON(out, report)
}

// metadataTargetFor 将目标声明、构建配置和匹配的平台行合并为实际编译接口，
// 再按预编译组件或当前构建视图补全产物位置。
// metadataTargetFor merges a target declaration, effective profile, and matching platform rows
// into its resolved compile interface, then fills artifact paths from either the prebuilt component or active build view.
func metadataTargetFor(root string, graph model.Graph, node *model.Node, name string, target model.Target, profile model.Profile) metadataTarget {
	t := metadataTarget{Name: target.Name, Kind: target.Kind, CXXStandard: target.CXXStandard, Export: target.Export,
		PublicIncludes: append([]string{}, target.PublicHeaders...), PrivateIncludes: append([]string{}, target.IncludeDirs...),
		PublicDefines: append([]string{}, target.PublicDefines...), PrivateDefines: append([]string{}, target.Defines...)}
	// 将抽象的 "lib" 目标类型按当前配置链接方式展开为 staticlib 或 sharedlib。
	// Expand generic "lib" targets to staticlib or sharedlib based on the profile's linkage setting.
	if t.Kind == "lib" {
		t.Kind = profile.Linkage + "lib"
	}
	conditions := model.TargetPlatformConditions(graph.Conditions, target, profile)
	for _, row := range target.Platform {
		if model.MatchesFeatureConditions(row.When, graph.Host, graph.Target, conditions, node.Features) {
			t.PrivateIncludes = append(t.PrivateIncludes, row.IncludeDirs...)
			t.PublicDefines = append(t.PublicDefines, row.PublicDefines...)
			t.PrivateDefines = append(t.PrivateDefines, row.Defines...)
		}
	}
	t.PrivateDefines = profile.PrivateDefines(t.PrivateDefines, t.PublicDefines)
	if node.Prebuilt != nil {
		// 选中的预编译组件提供实际安装的公开头文件、宏与库路径。声明里已有的导出设置仍优先保留。
		// Selected prebuilt components supply the installed public headers, defines, and library paths; declared export settings take precedence.
		if component, ok := node.Prebuilt.Components[name+"/"+target.Name]; ok {
			file := func(name string) string {
				if name == "" {
					return ""
				}
				return filepath.Join(node.Prebuilt.Root, filepath.FromSlash(name))
			}
			t.Kind, t.Library, t.ImportLibrary = component.Kind, file(component.Library), file(component.ImportLibrary)
			t.PublicIncludes = t.PublicIncludes[:0]
			for _, dir := range component.Includes {
				t.PublicIncludes = append(t.PublicIncludes, file(dir))
			}
			t.PublicDefines = append(t.PublicDefines[:0], component.Defines...)
			for _, runtime := range component.RuntimeFiles {
				t.RuntimeFiles = append(t.RuntimeFiles, file(runtime))
			}
			if t.Export == nil {
				t.Export = component.Export
			}
		}
	}
	// 宿主工具和预编译组件不使用目标平台的普通构建视图，不能按该视图推断它们的输出路径。
	// Host tools and prebuilt components do not reside in the target's active build view, so skip path inference for them.
	if node.Prebuilt == nil && !strings.HasPrefix(node.ID, "host:") {
		t.Output, t.ImportLibrary = build.ActiveArtifactPaths(root, graph, node.ID, t.Name, t.Kind, profile.Name)
		if model.LibraryTarget(t.Kind) {
			t.Library = t.Output
		}
	}
	return t
}
