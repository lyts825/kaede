// tree.go 实现依赖树的文本渲染与图遍历逻辑，支持正向依赖树、深度限制、
// 共享依赖去重标记以及反向依赖树（--invert）查询。
//
// tree.go implements dependency tree text rendering and graph traversal,
// supporting forward trees, depth limits, shared-dependency markers, and
// inverted dependency trees (--invert).

package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// treeOptions 控制依赖树的展开方向和深度。hasDepth 单独记录用户是否指定深度，
// 允许零表示只显示起点。
//
// treeOptions controls dependency tree traversal direction and depth. hasDepth
// tracks separately whether --depth was supplied so zero means "root only".
type treeOptions struct {
	maxDepth int  // 最大展开层数（根节点深度为 0），仅在 hasDepth 为 true 时生效。Maximum expansion depth (root is 0), applied only when hasDepth is true.
	hasDepth bool // 是否显式指定了 --depth，用于区分“不限深度”与“深度为 0”。Whether --depth was explicitly set, distinguishing unlimited depth from 0.
	invert   bool // 为 true 时改为沿反向依赖边向上展示引入方。When true, traverse reverse edges upward to show dependents.
}

// printTree 使用默认的正向、无限深度选项输出全部目标图。
//
// printTree renders all target graphs using default forward, unlimited-depth options.
func printTree(out io.Writer, graphs []model.Graph) error {
	return printTreeWithOptions(out, graphs, "", treeOptions{})
}

// printTreeWithOptions 根据查询和方向选择正向依赖树、引入路径或反向依赖树。
// 普通树先在内存中生成完整报告，图校验成功后才写入输出流。
//
// printTreeWithOptions dispatches between forward trees, why paths, and
// inverted trees based on query and direction. Standard trees buffer the full
// report in memory so output is written only after graph validation succeeds.
func printTreeWithOptions(out io.Writer, graphs []model.Graph, query string, opt treeOptions) error {
	if len(graphs) == 0 {
		return usageError("no dependency graph to display")
	}
	if opt.invert {
		return printInvertedTree(out, graphs, query, opt)
	}
	if query != "" {
		return printWhy(out, graphs, query, opt)
	}
	var report strings.Builder
	for i, graph := range orderedTrees(graphs) {
		if i != 0 {
			fmt.Fprintln(&report)
		}
		if err := writeTreeGraph(&report, graph, opt); err != nil {
			return err
		}
	}
	written, err := io.WriteString(out, report.String())
	if err == nil && written != report.Len() {
		return io.ErrShortWrite
	}
	return err
}

// orderedTrees 复制图列表后按根节点和解析范围稳定排序，
// 避免展示层改变调用方后续使用的顺序。
//
// orderedTrees clones the graph slice and stably sorts it by root ID and
// resolution scope so presentation does not mutate the caller's ordering.
func orderedTrees(graphs []model.Graph) []model.Graph {
	ordered := slices.Clone(graphs)
	slices.SortStableFunc(ordered, func(a, b model.Graph) int {
		if order := strings.Compare(a.Root, b.Root); order != 0 {
			return order
		}
		return strings.Compare(whyScope(a), whyScope(b))
	})
	return ordered
}

// writeTreeGraph 为单个目标图输出解析范围和树形分支，用星号标明已展开过的共享依赖。
//
// writeTreeGraph writes the resolution scope and tree branches for a single
// target graph, appending (*) to shared dependencies already expanded earlier.
func writeTreeGraph(out *strings.Builder, graph model.Graph, opt treeOptions) error {
	fmt.Fprintln(out, whyScope(graph))
	return walkTreeWithDepth(graph, opt, func(id, branch string, node *model.Node, repeated bool, _ []model.Edge) {
		label := treeNodeLabel(id, node)
		if repeated {
			label += " (*)"
		}
		fmt.Fprintf(out, "%s%s\n", branch, label)
	})
}

// walkTree 以默认深度遍历根节点可达的依赖，向回调传递树形缩进以及可继续展开的边。
//
// walkTree traverses dependencies reachable from the root with default depth,
// passing tree prefixes and expandable edges to the visitor callback.
func walkTree(graph model.Graph, visit func(id, branch string, node *model.Node, repeated bool, edges []model.Edge)) error {
	return walkTreeWithDepth(graph, treeOptions{}, visit)
}

// walkTreeWithDepth 按节点身份排序后深度优先遍历。根深度为零，
// 达到上限时仍核对直接依赖是否存在，但不再向下展示。
//
// walkTreeWithDepth performs a deterministic DFS sorted by edge ID. Root depth
// is zero; at the depth limit it still validates that direct dependency nodes
// exist without recursing further.
func walkTreeWithDepth(graph model.Graph, opt treeOptions, visit func(id, branch string, node *model.Node, repeated bool, edges []model.Edge)) error {
	scope := whyScope(graph)
	if graph.Root == "" || graph.Nodes[graph.Root] == nil {
		return fmt.Errorf("GRAPH_INVALID: %s is missing its root package", scope)
	}
	// 未登记的节点首次展开。再次遇到某个节点时，true 表示仍在当前路径上，形成依赖环。
	// false 表示已经访问完毕，只需标记共享依赖，无需再次展开。
	// Unseen nodes are expanded once. On revisit, true means the node is still on
	// the active recursion stack (a cycle), while false marks a finished shared node.
	visiting := make(map[string]bool)
	var writeNode func(id, branch, indent string, depth int) error
	writeNode = func(id, branch, indent string, depth int) error {
		node := graph.Nodes[id]
		if active, seen := visiting[id]; seen {
			if active {
				return fmt.Errorf("GRAPH_INVALID: %s contains a dependency cycle through %s", scope, id)
			}
			visit(id, branch, node, true, nil)
			return nil
		}
		visiting[id] = true
		edges := slices.SortedFunc(slices.Values(node.Deps), func(a, b model.Edge) int {
			return strings.Compare(a.ID, b.ID)
		})
		for _, edge := range edges {
			if edge.ID == "" || graph.Nodes[edge.ID] == nil {
				return fmt.Errorf("GRAPH_INVALID: %s is missing a dependency from %s to %s", scope, id, edge.ID)
			}
		}
		// 深度截断放在缺节点校验之后，确保即使 --depth 0 也能发现损坏的直接依赖引用。
		// Check depth cutoff after validating edges so even --depth 0 catches broken
		// direct dependency references.
		if opt.hasDepth && depth >= opt.maxDepth {
			visit(id, branch, node, false, nil)
			visiting[id] = false
			return nil
		}
		visit(id, branch, node, false, edges)
		// 最后一条出边改用拐角符和空白续行，保持兄弟节点间的树形连接线对齐。
		// Use corner and blank continuation characters on the last edge to keep
		// sibling tree connectors aligned.
		for i, edge := range edges {
			connector, continuation := "|-- ", "|   "
			if i == len(edges)-1 {
				connector, continuation = "+-- ", "    "
			}
			if err := writeNode(edge.ID, indent+connector, indent+continuation, depth+1); err != nil {
				return err
			}
		}
		visiting[id] = false
		return nil
	}
	return writeNode(graph.Root, "", "", 0)
}

// printInvertedTree 分别展示各目标图中依赖指定包的上游节点。
// 未提供查询时以所有叶节点为起点，未命中时报告检查过的范围。
//
// printInvertedTree displays upstream dependents for each target graph. Without
// a query it starts from all leaf nodes; when a query misses, it reports every
// scope that was inspected.
func printInvertedTree(out io.Writer, graphs []model.Graph, query string, opt treeOptions) error {
	var report strings.Builder
	matchedAny := false
	var checked []string
	for _, graph := range orderedTrees(graphs) {
		scope := whyScope(graph)
		checked = append(checked, scope)
		roots, parents, err := invertedGraphRoots(graph, query)
		if err != nil {
			return err
		}
		if len(roots) == 0 {
			continue
		}
		if matchedAny {
			fmt.Fprintln(&report)
		}
		matchedAny = true
		fmt.Fprintln(&report, scope)
		for _, rootID := range roots {
			writeInvertedSubtree(&report, graph, parents, rootID, opt)
		}
	}
	if !matchedAny && query != "" {
		return usageError("%q was not found in the resolved graph. Checked %s", query, strings.Join(checked, ", "))
	}
	written, err := io.WriteString(out, report.String())
	if err == nil && written != report.Len() {
		return io.ErrShortWrite
	}
	return err
}

// invertedGraphRoots 将原图的每条依赖边反向登记为去重的直接依赖方列表，
// 按查询名称或叶节点规则选取反查起点。
//
// invertedGraphRoots reverses every dependency edge into a deduplicated list of
// direct dependents and selects traversal starting points by query or leaf status.
func invertedGraphRoots(graph model.Graph, query string) ([]string, map[string][]string, error) {
	scope := whyScope(graph)
	if graph.Root == "" || graph.Nodes[graph.Root] == nil {
		return nil, nil, fmt.Errorf("GRAPH_INVALID: %s is missing its root package", scope)
	}
	// 第一阶段先校验全部边并构建反向邻接表（被依赖方 -> 去重后的直接依赖方）。
	// Phase 1: validate all edges and build reverse adjacency (dependency -> unique direct dependents).
	parents := make(map[string][]string)
	for _, id := range slices.Sorted(maps.Keys(graph.Nodes)) {
		node := graph.Nodes[id]
		for _, edge := range node.Deps {
			if edge.ID == "" || graph.Nodes[edge.ID] == nil {
				return nil, nil, fmt.Errorf("GRAPH_INVALID: %s is missing a dependency from %s to %s", scope, id, edge.ID)
			}
			if !slices.Contains(parents[edge.ID], id) {
				parents[edge.ID] = append(parents[edge.ID], id)
			}
		}
	}
	for id := range parents {
		slices.Sort(parents[id])
	}
	// 第二阶段按排序后的节点 ID 选取反查起点：有查询时取匹配节点，否则取所有无出边的叶节点。
	// Phase 2: pick starting nodes in sorted ID order—matching nodes for a query, or all leaf nodes otherwise.
	var roots []string
	for _, id := range slices.Sorted(maps.Keys(graph.Nodes)) {
		node := graph.Nodes[id]
		if query != "" {
			if matchesWhyName(query, node) {
				roots = append(roots, id)
			}
			continue
		}
		if len(node.Deps) == 0 {
			roots = append(roots, id)
		}
	}
	return roots, parents, nil
}

// writeInvertedSubtree 沿反向边递归显示依赖方。每个起点独立跟踪已访问节点，
// 分别标记当前路径上的环和其他分支中的重复节点。
//
// writeInvertedSubtree recursively prints upstream dependents along reverse
// edges, tracking visited state per root to distinguish cycles from repeats.
func writeInvertedSubtree(out *strings.Builder, graph model.Graph, parents map[string][]string, start string, opt treeOptions) {
	visiting := make(map[string]bool)
	var walk func(id, branch, indent string, depth int)
	walk = func(id, branch, indent string, depth int) {
		node := graph.Nodes[id]
		// 与正向遍历报错不同，反向树把当前栈上的回边标为 (cycle)，把已展开完毕的节点标为 (*)。
		// Unlike forward traversal which errors on cycles, inverted trees annotate
		// active-stack back-edges as (cycle) and completed shared nodes as (*).
		if active, seen := visiting[id]; seen {
			suffix := " (*)"
			if active {
				suffix = " (cycle)"
			}
			fmt.Fprintf(out, "%s%s%s\n", branch, treeNodeLabel(id, node), suffix)
			return
		}
		visiting[id] = true
		fmt.Fprintf(out, "%s%s\n", branch, treeNodeLabel(id, node))
		if !opt.hasDepth || depth < opt.maxDepth {
			dependents := parents[id]
			for i, parentID := range dependents {
				connector, continuation := "|-- ", "|   "
				if i == len(dependents)-1 {
					connector, continuation = "+-- ", "    "
				}
				walk(parentID, indent+connector, indent+continuation, depth+1)
			}
		}
		visiting[id] = false
	}
	walk(start, "", "", 0)
}

// treeNodeLabel 同时展示清单中的包名、版本和节点身份，信息不全时直接使用解析图中的身份。
//
// treeNodeLabel formats a node with its manifest name, version, and graph ID,
// falling back to the raw graph ID when manifest metadata is incomplete.
func treeNodeLabel(id string, node *model.Node) string {
	if node.Manifest != nil {
		pkg := node.Manifest.Package
		if pkg.Name != "" && pkg.Version != "" {
			return fmt.Sprintf("%s@%s (%s)", pkg.Name, pkg.Version, id)
		}
	}
	return id
}
