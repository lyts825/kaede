// forest.hpp 在森林上查询祖先和路径，并计算树的重心和各点距离和。
// forest.hpp queries ancestors and paths in forests and computes tree centroids and distance sums.

#pragma once

#include <kaede/graph.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <utility>
#include <vector>

namespace kaede::forest {

// order() 序列上的半开区间段及方向标志。
// Half-open [first, last) interval in order() with reversed flag.
struct segment {
    std::size_t first, last;
    bool reversed;
};

// 无向森林的只读重链剖分索引对象。
// Immutable HLD index over an undirected forest.
//
// Index an undirected forest without recursion. All intervals refer to
// order(), which visits each heavy child immediately after its parent.
class heavy_light {
    using indices = std::vector<std::size_t>;
    indices parent_, root_, depth_, count_, head_, pos_, order_;

    // 私有构造函数，分配各索引数组。
    // Private constructor allocating HLD arrays.
    explicit heavy_light(std::size_t n)
        : parent_(n, n), root_(n), depth_(n), count_(n, 1), head_(n), pos_(n) {}

public:
    // 迭代式 BFS 校验无环并定根、逆序统计子树大小找重儿子、显式栈按重链序铺平。支持可选首选根列表
    // roots，有向图或重复分量根返 invalid_argument，含环返 invalid_data，O(n+m)。
    // Iterative HLD builder with BFS acyclicity check, heavy-child pass, and explicit-stack
    // flattening. Directed/duplicate root returns invalid_argument, cycle returns invalid_data.
    // O(n+m).
    //
    // At most one preferred root per component. Otherwise choose the
    // smallest vertex ID. Only topology matters, regardless of edge weights.
    static result<heavy_light> build(const graph::adjacency_list& g,
                                      const indices& roots = {}) {
        if (g.directed()) return errc::invalid_argument;
        const auto n = g.size();
        if (roots.size() > n) return errc::invalid_argument;
        heavy_light out(n);
        indices visit, incoming(n, g.edges().size()), heavy(n, n);
        for (std::size_t i = 0; i < roots.size() + n; ++i) {
            const bool preferred = i < roots.size();
            const auto root = preferred ? roots[i] : i - roots.size();
            if (root >= n) return errc::invalid_argument;
            if (out.parent_[root] != n) {
                if (preferred) return errc::invalid_argument;
                continue;
            }
            auto first = visit.size();
            out.parent_[root] = out.root_[root] = root;
            visit.push_back(root);
            for (auto k = first; k < visit.size(); ++k) {
                const auto v = visit[k];
                for (auto a : g.outgoing()[v]) {
                    if (a.edge_id == incoming[v]) continue;
                    if (out.parent_[a.to] != n) return errc::invalid_data;
                    incoming[a.to] = a.edge_id;
                    out.parent_[a.to] = v;
                    out.root_[a.to] = root;
                    out.depth_[a.to] = out.depth_[v] + 1;
                    visit.push_back(a.to);
                }
            }
        }
        for (auto it = visit.rbegin(); it != visit.rend(); ++it) {
            const auto v = *it, p = out.parent_[v];
            if (p == v) continue;
            out.count_[p] += out.count_[v];
            if (heavy[p] == n || out.count_[v] > out.count_[heavy[p]]) heavy[p] = v;
        }
        indices pending;
        for (auto root : visit) {
            if (out.parent_[root] != root) continue;
            pending.push_back(root);
            while (!pending.empty()) {
                const auto start = pending.back();
                pending.pop_back();
                for (auto v = start; v != n; v = heavy[v]) {
                    out.head_[v] = start;
                    out.pos_[v] = out.order_.size();
                    out.order_.push_back(v);
                    for (auto a : g.outgoing()[v])
                        if (a.to != out.parent_[v] && a.to != heavy[v]) pending.push_back(a.to);
                }
            }
        }
        return out;
    }

    std::size_t size() const noexcept { return order_.size(); }
    const indices& order() const noexcept { return order_; }
    // 返回顶点 v 在 DFS 重链序 order() 中的下标。
    // Returns vertex v's index in order().
    result<std::size_t> position(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return pos_[v];
    }
    // 返回 v 所在连通树分量的根。
    // Returns root ID of v's tree component.
    result<std::size_t> root(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return root_[v];
    }
    // 返回 v 的父节点（根的父节点为自身）。
    // Returns parent of v (self for roots).
    result<std::size_t> parent(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return parent_[v];
    }
    // 返回 v 子树在 order() 中对应的连续半开区间。
    // Returns contiguous half-open range covering v's subtree.
    result<segment> subtree(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return segment{pos_[v], pos_[v] + count_[v], false};
    }
    // 求两顶点最近公共祖先。
    // Computes lowest common ancestor of a and b.
    result<std::size_t> lca(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        if (root_[a] != root_[b]) return errc::not_found;
        while (head_[a] != head_[b]) {
            if (depth_[head_[a]] < depth_[head_[b]]) std::swap(a, b);
            a = parent_[head_[a]];
        }
        return depth_[a] < depth_[b] ? a : b;
    }

    // 将 a → b 路径拆分为按行进顺序排列的若干重链段。
    // Decomposes path a -> b into ordered order() segments.
    //
    // Concatenate the segments in the returned order. For edge queries,
    // store each parent edge at its child and skip the common ancestor.
    result<std::vector<segment>> path(std::size_t a, std::size_t b, bool edges_only = false) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        if (root_[a] != root_[b]) return errc::not_found;
        std::vector<segment> up, down;
        while (head_[a] != head_[b]) {
            if (depth_[head_[a]] >= depth_[head_[b]]) {
                up.push_back({pos_[head_[a]], pos_[a] + 1, true});
                a = parent_[head_[a]];
            } else {
                down.push_back({pos_[head_[b]], pos_[b] + 1, false});
                b = parent_[head_[b]];
            }
        }
        const auto first = (std::min)(pos_[a], pos_[b]) + edges_only;
        const auto last = (std::max)(pos_[a], pos_[b]) + 1;
        if (first < last) up.push_back({first, last, pos_[a] > pos_[b]});
        up.insert(up.end(), down.rbegin(), down.rend());
        return up;
    }

    // 找出森林中每棵树的全部重心（每棵树 1 或 2 个）。
    // Returns all centroids across every tree in the forest (1–2 per tree).
    indices centroids() const {
        indices largest(size()), result;
        for (auto v : order_) {
            const auto p = parent_[v];
            if (v != p) largest[p] = (std::max)(largest[p], count_[v]);
        }
        for (std::size_t v = 0; v < size(); ++v) {
            const auto n = count_[root_[v]];
            if ((std::max)(largest[v], n - count_[v]) <= n / 2) result.push_back(v);
        }
        return result;
    }

    // 计算每个顶点到所在树所有其他顶点的边数距离之和。
    // Computes sum of hop distances from each vertex to all vertices in its tree.
    //
    // Re-rooting from parent to child makes each vertex in the child's
    // subtree one hop closer and every other vertex one hop farther away.
    result<std::vector<std::uint64_t>> distance_sums() const {
        constexpr auto limit = (std::numeric_limits<std::uint64_t>::max)();
        std::vector<std::uint64_t> sums(size());
        for (auto v : order_) {
            auto& total = sums[root_[v]];
            if (depth_[v] > limit - total) return errc::too_large;
            total += depth_[v];
        }
        for (auto v : order_) {
            if (v == root_[v]) continue;
            const auto base = sums[parent_[v]] - count_[v];
            const auto outside = count_[root_[v]] - count_[v];
            if (outside > limit - base) return errc::too_large;
            sums[v] = base + outside;
        }
        return sums;
    }
};

} // namespace kaede::forest
