// tree_json.go 定义 tree 命令的 JSON 输出结构与构建逻辑，复用文本模式的排序、
// 深度限制和路径解释规则来生成正向整图、引入路径及反向依赖树 JSON。
//
// tree_json.go defines JSON output structures and builders for the tree command,
// reusing text-mode sorting, depth limits, and path explanation rules for full
// forward graphs, why-match paths, and inverted dependency trees.

package cli

import (
	"io"
	"strings"

	"kaede/internal/model"
)

// treeResult 封装 tree 查询条件和各目标图的 JSON 结果，
// Depth 指针用于保留显式指定的零深度。
//
// treeResult wraps the tree query parameters and per-graph JSON results. Depth
// is a pointer so an explicitly supplied zero depth is preserved.
type treeResult struct {
	Command string            `json:"command"`           // 固定为 "tree"。Always "tree".
	Package string            `json:"package,omitempty"` // 查询的包名或限定名；省略时输出整图。Queried package or qualified name; empty for full graphs.
	Depth   *int              `json:"depth,omitempty"`   // 显式指定的 --depth；未指定时为 nil。Explicitly supplied --depth; nil when omitted.
	Invert  bool              `json:"invert,omitempty"`  // 是否为反向依赖树查询。Whether this is an inverted dependency tree query.
	Graphs  []treeGraphResult `json:"graphs"`            // 按根和解析范围排序后的目标图结果。Target graphs sorted by root and resolution scope.
}

// treeGraphResult 将目标图的解析范围与正向节点、反向树或命中路径组合，
// 按实际查询模式填充相应字段。
//
// treeGraphResult pairs a graph's resolution scope with forward nodes, an
// inverted tree, or match paths, populating the field matching the query mode.
type treeGraphResult struct {
	Root       string               `json:"root"`                 // 图根包节点 ID。Root package node ID.
	TargetName string               `json:"target_name"`          // 对应的构建目标名。Associated build target name.
	Host       string               `json:"host"`                 // 解析宿主三元组。Resolution host triple.
	Target     string               `json:"target"`               // 编译目标三元组。Compilation target triple.
	Conditions map[string]string    `json:"conditions,omitempty"` // 生效的条件键值。Active condition key-value pairs.
	Nodes      []treeNodeResult     `json:"nodes,omitempty"`      // 仅正向整图模式填充，每个可达节点只出现一次。Full forward mode only; each reachable node appears once.
	Inverted   []invertedNodeResult `json:"inverted,omitempty"`   // 仅 --invert 模式填充的反向依赖树。Inverted dependency tree populated only for --invert.
	Matches    []treeMatchResult    `json:"matches,omitempty"`    // 仅正向指定包名模式填充的引入路径列表。Introduction paths populated only for forward package queries.
}

// invertedNodeResult 用嵌套的依赖方列表表示一次反向遍历。重复节点仅保留身份和标记，
// 不再展开上游。
//
// invertedNodeResult represents a reverse traversal as nested dependents.
// Repeated nodes retain only their identity and flag without expanding upstream.
type invertedNodeResult struct {
	ID         string               `json:"id"`                   // 节点完整身份 ID。Full node identity ID.
	Name       string               `json:"name,omitempty"`       // 包名（缺失时回退到配方名）。Package name (falls back to port name).
	Version    string               `json:"version,omitempty"`    // 版本号（缺失时回退到配方版本）。Version (falls back to port version).
	Repeated   bool                 `json:"repeated,omitempty"`   // 该节点已在当前树中出现或形成环，停止继续展开。True when already seen or cyclic; stops further expansion.
	Dependents []invertedNodeResult `json:"dependents,omitempty"` // 直接依赖此节点的上游节点列表。Direct upstream dependents of this node.
}

// treeMatchResult 将命中的节点与引入它的边序列配对。根包本身命中时路径为空数组。
//
// treeMatchResult pairs a matched node with the edge sequence that introduces
// it. Path is an empty slice when the root package itself matches.
type treeMatchResult struct {
	Node treeNodeResult   `json:"node"` // 命中节点摘要。Summary of the matched node.
	Path []treeEdgeResult `json:"path"` // 从根出发到达命中节点的依赖边序列。Dependency edges from the root to the matched node.
}

// treeNodeResult 记录图中节点的有效特性和补丁来源，依赖关系使用目标 ID 引用，
// 避免复制整棵子树。
//
// treeNodeResult records a node's effective features and patch provenance,
// referencing dependencies by target ID to avoid duplicating subtrees.
type treeNodeResult struct {
	ID           string           `json:"id"`                     // 节点完整身份 ID。Full node identity ID.
	Name         string           `json:"name,omitempty"`         // 包名（缺失时回退到配方名）。Package name (falls back to port name).
	Version      string           `json:"version,omitempty"`      // 版本号（缺失时回退到配方版本）。Version (falls back to port version).
	Features     []string         `json:"features,omitempty"`     // 解析合并后实际启用的特性。Effective features enabled after resolution merging.
	Dependencies []treeEdgeResult `json:"dependencies,omitempty"` // 整图模式下的出边列表。Outgoing edges in full-graph mode.
	Patches      *treePatches     `json:"patches,omitempty"`      // 配方 overlay 或补丁造成的源码树摘要变化。Source tree digest changes from port overlays or patches.
}

// treeEdgeResult 保留依赖声明的版本请求、覆盖、可见性和组件选择。
// 路径模式额外指明每条边从哪个节点出发。
//
// treeEdgeResult preserves a dependency's version request, override, visibility,
// and component selection. Path mode also records each edge's source node.
type treeEdgeResult struct {
	From       string   `json:"from,omitempty"`       // 边起点节点 ID；仅在引入路径中填写。Source node ID; set only in match paths.
	To         string   `json:"to"`                   // 边终点节点 ID。Destination node ID.
	Name       string   `json:"name,omitempty"`       // 依赖声明名。Declared dependency name.
	Context    string   `json:"context,omitempty"`    // 依赖上下文（如宿主或目标）。Dependency context (e.g. host or target).
	Request    string   `json:"request,omitempty"`    // 声明的版本约束。Declared version constraint.
	Override   string   `json:"override,omitempty"`   // 生效的版本或来源覆盖说明。Effective version or source override description.
	Public     bool     `json:"public,omitempty"`     // 是否为 public 传递依赖。Whether this is a public transitive dependency.
	Dev        bool     `json:"dev,omitempty"`        // 是否为 dev 依赖。Whether this is a development dependency.
	Features   []string `json:"features,omitempty"`   // 该边请求的特性。Features requested by this edge.
	Components []string `json:"components,omitempty"` // 该边请求的组件。Components requested by this edge.
}

// treePatches 按应用顺序保存补丁摘要，并关联覆盖层及变更前后的源码树身份。
//
// treePatches stores patch digests in application order together with overlay
// and before/after source tree digests.
type treePatches struct {
	SHA256              []string `json:"sha256"`                   // 各补丁文件的 SHA-256（按应用顺序）。SHA-256 of each patch file in application order.
	OverlaySHA256       string   `json:"overlay_sha256,omitempty"` // 配方 overlay 摘要。Port overlay digest.
	OriginalTreeSHA256  string   `json:"original_tree_sha256"`     // 打补丁前的源码树 SHA-256。Source tree SHA-256 before patching.
	EffectiveTreeSHA256 string   `json:"effective_tree_sha256"`    // 应用 overlay 和补丁后的有效源码树 SHA-256。Effective source tree SHA-256 after overlays and patches.
}

// printTreeJSON 以默认深度和正向模式输出全部依赖节点或指定名称的引入路径。
//
// printTreeJSON emits JSON for all dependency nodes or introduction paths for
// name using default forward, unlimited-depth options.
func printTreeJSON(out io.Writer, graphs []model.Graph, name string) error {
	return printTreeJSONWithOptions(out, graphs, name, treeOptions{})
}

// printTreeJSONWithOptions 根据查询模式构造一种 JSON 图表示。
// 与文本模式复用排序、路径查找和深度规则，完成整份报告后统一编码。
//
// printTreeJSONWithOptions constructs the JSON graph representation matching
// the query mode, reusing text-mode sorting, path finding, and depth rules.
func printTreeJSONWithOptions(out io.Writer, graphs []model.Graph, name string, opt treeOptions) error {
	report := treeResult{Command: "tree", Package: name, Invert: opt.invert}
	if opt.hasDepth {
		d := opt.maxDepth
		report.Depth = &d
	}
	ordered := orderedTrees(graphs)
	if len(ordered) == 0 {
		return usageError("no dependency graph to display")
	}
	if opt.invert {
		var checked []string
		for _, graph := range ordered {
			checked = append(checked, whyScope(graph))
			roots, parents, err := invertedGraphRoots(graph, name)
			if err != nil {
				return err
			}
			if len(roots) == 0 {
				continue
			}
			entry := treeGraph(graph)
			for _, rootID := range roots {
				entry.Inverted = append(entry.Inverted, buildInvertedNodeResult(graph, parents, rootID, opt))
			}
			report.Graphs = append(report.Graphs, entry)
		}
		if len(report.Graphs) == 0 && name != "" {
			return usageError("%q was not found in the resolved graph. Checked %s", name, strings.Join(checked, ", "))
		}
		return writeJSON(out, report)
	}
	if name == "" {
		// 正向整图模式：输出去重后的节点定义数组，依赖通过 ID 互相引用。
		// Forward full-graph mode: emit a deduplicated node list whose edges reference target IDs.
		for _, graph := range ordered {
			result := treeGraph(graph)
			if err := walkTreeWithDepth(graph, opt, func(id, _ string, node *model.Node, repeated bool, edges []model.Edge) {
				// 共享节点只写一条定义，其他节点通过边的目标 ID 引用它，保留多条依赖关系。
				// Emit shared nodes only once; other nodes reference them by edge target ID.
				if repeated {
					return
				}
				entry := treeNode(id, node)
				for _, edge := range edges {
					entry.Dependencies = append(entry.Dependencies, treeEdge("", edge))
				}
				result.Nodes = append(result.Nodes, entry)
			}); err != nil {
				return err
			}
			report.Graphs = append(report.Graphs, result)
		}
	} else {
		// 正向查询模式：沿每条命中路径从根推进到终边，以确定命中节点的 ID。
		// Forward query mode: walk each matched path from the root to resolve the matched node ID.
		results, err := explainWhy(ordered, name, opt)
		if err != nil {
			return err
		}
		for _, result := range results {
			graph := treeGraph(result.graph)
			for _, match := range result.matches {
				id := result.graph.Root
				path := make([]treeEdgeResult, 0, len(match.path))
				for _, step := range match.path {
					path = append(path, treeEdge(step.from, step.edge))
					id = step.edge.ID
				}
				graph.Matches = append(graph.Matches, treeMatchResult{Node: treeNode(id, match.node), Path: path})
			}
			report.Graphs = append(report.Graphs, graph)
		}
	}
	return writeJSON(out, report)
}

// buildInvertedNodeResult 从一个反查起点构建嵌套的依赖方列表。
// 遇到已见节点或深度上限时停止继续递归。
//
// buildInvertedNodeResult builds a nested dependent tree from one starting node,
// stopping recursion when a node is revisited or the depth limit is reached.
func buildInvertedNodeResult(graph model.Graph, parents map[string][]string, start string, opt treeOptions) invertedNodeResult {
	visiting := make(map[string]bool)
	var walk func(id string, depth int) invertedNodeResult
	walk = func(id string, depth int) invertedNodeResult {
		node := graph.Nodes[id]
		item := invertedNodeResult{ID: id}
		if node.Manifest != nil {
			item.Name, item.Version = node.Manifest.Package.Name, node.Manifest.Package.Version
			if item.Name == "" {
				item.Name, item.Version = node.Manifest.Port.Name, node.Manifest.Port.Version
			}
		}
		// 无论节点处于当前递归栈（环）还是此前已展开过，JSON 输出统一标记 Repeated 并终止递归。
		// Whether the node is on the active stack (cycle) or already expanded earlier,
		// JSON marks Repeated and stops recursion.
		if _, seen := visiting[id]; seen {
			item.Repeated = true
			return item
		}
		visiting[id] = true
		if !opt.hasDepth || depth < opt.maxDepth {
			for _, parentID := range parents[id] {
				item.Dependents = append(item.Dependents, walk(parentID, depth+1))
			}
		}
		visiting[id] = false
		return item
	}
	return walk(start, 0)
}

// treeGraph 提取根、目标、宿主及条件等公共字段，供 tree 与 metadata 共享同一套图标识。
//
// treeGraph extracts common root, target, host, and condition fields shared by
// tree and metadata JSON outputs.
func treeGraph(graph model.Graph) treeGraphResult {
	return treeGraphResult{Root: graph.Root, TargetName: graph.TargetName, Host: graph.Host, Target: graph.Target, Conditions: graph.Conditions}
}

// treeNode 优先使用包清单中的名称和版本，缺失时回退到配方信息，
// 并附上当前节点实际使用的特性与补丁。
//
// treeNode populates name and version from the package manifest (falling back
// to port metadata), along with effective features and patch information.
func treeNode(id string, node *model.Node) treeNodeResult {
	entry := treeNodeResult{ID: id, Features: node.Features}
	if node.Manifest != nil {
		entry.Name, entry.Version = node.Manifest.Package.Name, node.Manifest.Package.Version
		if entry.Name == "" {
			entry.Name, entry.Version = node.Manifest.Port.Name, node.Manifest.Port.Version
		}
	}
	if p := node.SourcePatches; p != nil {
		entry.Patches = &treePatches{SHA256: p.SHA256, OverlaySHA256: p.OverlaySHA256, OriginalTreeSHA256: p.OriginalTreeSHA256, EffectiveTreeSHA256: p.EffectiveTreeSHA256}
	}
	return entry
}

// treeEdge 将解析边转换为对外数据结构。节点内嵌的依赖可省略来源，
// 独立的引入路径则保留来源。
//
// treeEdge converts a model edge to its JSON representation. Embedded node
// dependencies may omit from, while standalone match paths retain it.
func treeEdge(from string, edge model.Edge) treeEdgeResult {
	return treeEdgeResult{From: from, To: edge.ID, Name: edge.Name, Context: edge.Context, Request: edge.Request,
		Override: edge.Override, Public: edge.Public, Dev: edge.Dev, Features: edge.Features, Components: edge.Components}
}
