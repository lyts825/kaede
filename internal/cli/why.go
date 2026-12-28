// why.go 实现依赖引入路径（why / tree <pkg>）的广度优先搜索与文本渲染，
// 展示每条匹配路径上的版本要求、特性、组件、覆盖及源码补丁摘要。
//
// why.go implements BFS path search and text rendering for dependency
// introduction queries (why / tree <pkg>), showing version requests, features,
// components, overrides, and source patch digests along each match.

package cli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"kaede/internal/model"
)

// whyStep 描述引入路径上的一步，保留来源节点和完整依赖边，以便追溯每一层声明的要求。
//
// whyStep describes one hop along an introduction path, keeping the source node
// ID and full dependency edge so each layer's requirements can be traced.
type whyStep struct {
	from string     // 该依赖边的起点节点 ID。Source node ID for this edge.
	edge model.Edge // 完整依赖边（包含目标 ID、名称、版本约束及特性等）。Full dependency edge (target ID, name, request, features, etc.).
}

// whyMatch 保存一个匹配节点及其从根出发的引入路径。
// 同一节点经不同依赖边引入时可以有多次命中。
//
// whyMatch pairs a matching node with its introduction path from the root. A
// single node may produce multiple matches when reached via different edges.
type whyMatch struct {
	node *model.Node // 命中的依赖图节点（或根包节点）。Matched graph node (or the root package node).
	path []whyStep   // 从根到命中节点的正向边序列；根包自身命中时为空。Forward edge sequence from root to match; empty when root matches.
}

// whyResult 将命中结果保留在原目标图的范围内，防止把不同宿主、目标或条件下的依赖混在一起。
//
// whyResult groups matches within their originating target graph so dependencies
// from different hosts, targets, or conditions are never conflated.
type whyResult struct {
	graph   model.Graph // 所属目标图。Owning target graph.
	matches []whyMatch  // 该图内的全部匹配路径。All matched paths within this graph.
}

// printWhy 按图逐条展示包的引入路径及最终启用的特性和补丁。命中根节点时直接标出根包。
//
// printWhy prints every introduction path for name per graph, along with final
// enabled features and patches, marking root matches directly.
func printWhy(out io.Writer, graphs []model.Graph, name string, opt treeOptions) error {
	results, err := explainWhy(graphs, name, opt)
	if err != nil {
		return err
	}
	var report strings.Builder
	for _, result := range results {
		fmt.Fprintln(&report, whyScope(result.graph))
		for i, match := range result.matches {
			if i > 0 {
				fmt.Fprintln(&report)
			}
			if len(match.path) == 0 {
				fmt.Fprintf(&report, "  Root package %s\n", result.graph.Root)
			}
			for _, step := range match.path {
				writeWhyStep(&report, step)
			}
			writeWhyDetails(&report, match.node)
		}
	}
	_, err = io.WriteString(out, report.String())
	return err
}

// explainWhy 广度优先搜索每张图，为每个引入方保留一条最短路径，再拼上匹配的入边。
// 深度限制作用于拼接后的完整路径。
//
// explainWhy runs BFS over each graph, retaining one shortest path per dependent
// and appending each matching incoming edge. Depth limits apply to the full
// assembled path length.
func explainWhy(graphs []model.Graph, name string, opt treeOptions) ([]whyResult, error) {
	if name == "" {
		return nil, usageError("tree requires a package name")
	}
	var results []whyResult
	var checked []string
	for _, graph := range graphs {
		scope := whyScope(graph)
		checked = append(checked, scope)
		root := graph.Nodes[graph.Root]
		if root == nil {
			return nil, fmt.Errorf("GRAPH_INVALID: %s is missing its root package", scope)
		}
		rootMatch := matchesWhyName(name, root)
		var matching []whyStep
		// 入队去重与命中记录分开处理。包只需展开一次，但每一条指向该包的匹配边都要保留，
		// 才能解释不同依赖方的要求。
		// Deduplicate BFS queue enqueues separately from match recording: each node
		// expands once, while every matching incoming edge is kept to explain all dependents.
		queue := []string{graph.Root}
		parents := map[string]whyStep{graph.Root: {}}
		for i := 0; i < len(queue); i++ {
			id := queue[i]
			for _, edge := range graph.Nodes[id].Deps {
				node := graph.Nodes[edge.ID]
				if node == nil {
					return nil, fmt.Errorf("GRAPH_INVALID: %s is missing a dependency from %s to %s", scope, id, edge.ID)
				}
				step := whyStep{from: id, edge: edge}
				if edge.Name == name || matchesWhyName(name, node) {
					matching = append(matching, step)
				}
				if _, seen := parents[edge.ID]; !seen {
					parents[edge.ID] = step
					queue = append(queue, edge.ID)
				}
			}
		}
		if !rootMatch && len(matching) == 0 {
			continue
		}
		result := whyResult{graph: graph}
		if rootMatch {
			result.matches = append(result.matches, whyMatch{node: root})
		}
		for _, arrival := range matching {
			chain := []whyStep{arrival}
			// 从引入方沿首次访问时记录的父边回溯到根，再反转为用户阅读时的依赖方向。
			// Walk parent pointers back to the root, then reverse to root->target order.
			for parent := arrival.from; parent != graph.Root; parent = parents[parent].from {
				chain = append(chain, parents[parent])
			}
			// 深度限制作用于从根到命中节点的完整路径边数（根自身长度为 0）。
			// Depth limits count edges from root to the matched node (root itself is 0).
			if opt.hasDepth && len(chain) > opt.maxDepth {
				continue
			}
			slices.Reverse(chain)
			result.matches = append(result.matches, whyMatch{node: graph.Nodes[arrival.edge.ID], path: chain})
		}
		if len(result.matches) != 0 {
			results = append(results, result)
		}
	}
	// 无结果时区分深度截断、输入图为空以及遍历完仍未命中三种情况。
	// Distinguish depth cutoff, empty graph list, and full-traversal miss.
	if len(results) == 0 {
		if opt.hasDepth {
			return nil, usageError("No match within depth %d for %q", opt.maxDepth, name)
		}
		if len(checked) == 0 {
			return nil, usageError("no resolved graph contains %q", name)
		}
		return nil, usageError("%q was not found in the resolved graph. Checked %s", name, strings.Join(checked, ", "))
	}
	return results, nil
}

// whyScope 用根目标、宿主、编译目标和排序后的条件描述解析范围，供展示和图排序使用。
//
// whyScope formats the resolution scope from root, target name, host, target
// triple, and sorted conditions for display and deterministic graph sorting.
func whyScope(graph model.Graph) string {
	scope := fmt.Sprintf("%s/%s  host=%s target=%s", graph.Root, graph.TargetName, graph.Host, graph.Target)
	for _, key := range slices.Sorted(maps.Keys(graph.Conditions)) {
		scope += fmt.Sprintf(" %s=%q", key, graph.Conditions[key])
	}
	return scope
}

// matchesWhyName 允许按完整节点 ID、包名、配方名或去掉宿主前缀及版本的限定名查找节点。
//
// matchesWhyName matches a node by full ID, package name, port name, or
// qualified name with any "host:" prefix and "@version" suffix stripped.
func matchesWhyName(name string, node *model.Node) bool {
	if name == node.ID {
		return true
	}
	if node.Manifest != nil && (name == node.Manifest.Port.Name || name == node.Manifest.Package.Name) {
		return true
	}
	qualified, _, versioned := strings.Cut(strings.TrimPrefix(node.ID, "host:"), "@")
	return versioned && name == qualified
}

// writeWhyStep 展示一条边上的请求和覆盖信息，用于解释某个依赖方为何引入该包。
//
// writeWhyStep formats an edge's request and override metadata to explain why
// a dependent pulled in the target package.
func writeWhyStep(out *strings.Builder, step whyStep) {
	edge := step.edge
	fmt.Fprintf(out, "  %s -> %s", step.from, edge.ID)
	if edge.Name != "" {
		fmt.Fprintf(out, "  Dependency %s", edge.Name)
	}
	if edge.Context != "" {
		fmt.Fprintf(out, "  Context %s", edge.Context)
	}
	if edge.Request != "" {
		fmt.Fprintf(out, "  Version requirement %s", edge.Request)
	}
	if len(edge.Features) != 0 {
		fmt.Fprintf(out, "  Requested features %s", strings.Join(edge.Features, ", "))
	}
	if len(edge.Components) != 0 {
		fmt.Fprintf(out, "  Requested components %s", strings.Join(edge.Components, ", "))
	}
	if edge.Override != "" {
		fmt.Fprintf(out, "  Override %s", edge.Override)
	}
	fmt.Fprintln(out)
}

// writeWhyDetails 展示解析合并后的特性及源码变更，
// 按实际应用顺序输出补丁摘要和源码树身份变化。
//
// writeWhyDetails prints merged effective features and source mutations,
// listing patch digests in application order and before/after tree hashes.
func writeWhyDetails(out *strings.Builder, node *model.Node) {
	if len(node.Features) != 0 {
		fmt.Fprintf(out, "    Enabled features %s\n", strings.Join(node.Features, ", "))
	}
	if p := node.SourcePatches; p != nil {
		if p.OverlaySHA256 != "" {
			fmt.Fprintf(out, "    Recipe overlay SHA-256 %s\n", p.OverlaySHA256)
		}
		if len(p.SHA256) != 0 {
			fmt.Fprintf(out, "    Applied patch SHA-256 (in application order) %s\n", strings.Join(p.SHA256, " -> "))
		}
		fmt.Fprintf(out, "    Source tree SHA-256 %s -> %s\n", p.OriginalTreeSHA256, p.EffectiveTreeSHA256)
	}
}
