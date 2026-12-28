// paths.hpp 计算多源最短路、DAG 路径和含负环判定的全源最短路。
// paths.hpp computes multi-source shortest paths, DAG paths, and all-pairs shortest paths with
// negative-cycle detection.

#pragma once

#include <kaede/ds.hpp>
#include <kaede/graph.hpp>
#include <kaede/result.hpp>
#include <kaede/totals.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <optional>
#include <utility>
#include <vector>

namespace kaede::paths {

// 多源最短路结果结构，记录每个顶点的最短距离 distance、归属源点 owner 与前驱 parent。
// Multi-source shortest path result storing distance, owning source, and parent pointers.
struct nearest_map {
    std::vector<std::optional<std::int64_t>> distance;
    std::vector<std::optional<std::size_t>> owner;
    std::vector<std::size_t> parent;

    // 沿着 parent 从顶点 v 逆向回溯至 owner[v] 并反转返回路径（含成环/长度防卫）。
    // Reconstructs the path from the owning source to vertex v.
    result<std::vector<std::size_t>> path_to(std::size_t v) const {
        if (v >= owner.size()) return errc::invalid_argument;
        if (!owner[v]) return errc::not_found;
        const auto root = *owner[v];
        std::vector<std::size_t> path;
        for (;;) {
            if (v >= parent.size() || path.size() >= parent.size()) return errc::invalid_data;
            path.push_back(v);
            if (v == root) break;
            v = parent[v];
        }
        std::reverse(path.begin(), path.end());
        return path;
    }
};

// 基于 ds::indexed_heap<std::pair<uint64_t, size_t>> 的多源 Dijkstra（拒绝空源集、
// 越界源点与负权边，距离达 2^63 返回 too_large）。
// Multi-source Dijkstra over ds::indexed_heap<std::pair<uint64_t, size_t>> (rejects empty source
// set, out-of-range sources, and negative weights. Distances reaching 2^63 return too_large).
//
// Distance and source ID form a single priority. This settles ties correctly
// even when a smaller source reaches another source along zero-cost edges.
inline result<nearest_map> multi_source(const graph::adjacency_list& g,
                                        const std::vector<std::size_t>& sources) {
    if (sources.empty()) return errc::invalid_argument;
    for (auto s : sources) if (s >= g.size()) return errc::invalid_argument;
    for (const auto& e : g.edges()) if (e.weight < 0) return errc::invalid_argument;
    using key = std::pair<std::uint64_t, std::size_t>;
    constexpr auto overflow = std::uint64_t{1} << 63;
    std::vector<key> best(g.size(), key{overflow + 1, g.size()});
    ds::indexed_heap<key> pending(g.size());
    nearest_map out;
    out.distance.resize(g.size());
    out.owner.resize(g.size());
    out.parent.resize(g.size(), g.size());
    for (auto s : sources) {
        best[s] = {0, s};
        out.parent[s] = s;
        (void)pending.set(s, best[s]);
    }
    while (auto item = pending.pop()) {
        const auto v = item->id;
        const auto [cost, root] = best[v];
        if (cost == overflow) return errc::too_large;
        out.distance[v] = static_cast<std::int64_t>(cost);
        out.owner[v] = root;
        for (auto arc : g.outgoing()[v]) {
            const auto w = static_cast<std::uint64_t>(g.edges()[arc.edge_id].weight);
            const key candidate{(std::min)(overflow, cost + w), root};
            if (candidate < best[arc.to]) {
                best[arc.to] = candidate;
                out.parent[arc.to] = v;
                (void)pending.set(arc.to, candidate);
            }
        }
    }
    return out;
}

namespace detail {

// 按拓扑顺序松弛边。shortest 和 longest 共用累加器来比较可能超过 int64_t 的候选距离。
// Relaxes edges in topological order and uses a wide accumulator to compare candidate distances for
// both shortest and longest paths.
inline result<graph::shortest_paths> dag(const graph::adjacency_list& g,
                                         std::size_t source, bool longest) {
    if (source >= g.size()) return errc::invalid_argument;
    auto order = graph::topological_sort(g);
    if (!order) return order.error();
    graph::shortest_paths out{source, {}, {}};
    out.distance.resize(g.size());
    out.parent.resize(g.size(), g.size());
    out.parent[source] = source;
    std::vector<totals::accumulator> best(g.size());
    for (auto u : *order) {
        if (out.parent[u] == g.size()) continue;
        auto d = best[u].value();
        if (!d) return d.error();
        out.distance[u] = *d;
        for (auto arc : g.outgoing()[u]) {
            const auto v = arc.to;
            auto next = best[u];
            (void)next.add(g.edges()[arc.edge_id].weight);
            if (out.parent[v] == g.size() || (longest ? best[v] < next : next < best[v])) {
                best[v] = next;
                out.parent[v] = u;
            }
        }
    }
    return out;
}

} // namespace detail

// 基于拓扑序与 totals::accumulator（防 64 位溢出）求解有向无环图单源最短路径。
// Single-source shortest paths on a DAG using topological order.
inline result<graph::shortest_paths> dag_shortest(const graph::adjacency_list& g, std::size_t source) {
    return detail::dag(g, source, false);
}
// 基于拓扑序求解 DAG 单源最长路径（关键路径）。
// Single-source longest paths on a DAG.
inline result<graph::shortest_paths> dag_longest(const graph::adjacency_list& g, std::size_t source) {
    return detail::dag(g, source, true);
}

// Floyd-Warshall 全源最短路矩阵，每对顶点维护 missing/finite/unbounded
// 三态——负环仅污染真正经由该环可达的点对，不影响无关子图查询。
// All-pairs shortest-path table with 3-state negative-cycle propagation.
//
// Floyd-Warshall with three states per ordered pair. A negative cycle only
// invalidates queries that can reach it and then continue to the destination.
class all_pairs {
    // 点对连通性状态：不可达、有限最短距离、经负环无界可达。
    // Pairwise distance state.
    enum class state { missing, finite, unbounded };
    // 矩阵单元格：精确累加代价 cost、后继顶点 next 与状态 status。
    // Matrix cell storing cost accumulator, next hop, and state.
    struct entry {
        totals::accumulator cost;
        std::size_t next = 0;
        state status = state::missing;
    };
    std::size_t n_;
    std::vector<entry> map_;

    // 私有构造，分配 n * n 展平矩阵。
    // Private constructor allocating the flat n×n matrix.
    explicit all_pairs(std::size_t n) : n_(n), map_(n * n) {}
    // 内部可写索引 map_[i * n_ + j]。
    // Mutable matrix cell accessor.
    entry& at(std::size_t i, std::size_t j) { return map_[i * n_ + j]; }
    // 内部只读索引。
    // Const matrix cell accessor.
    const entry& at(std::size_t i, std::size_t j) const { return map_[i * n_ + j]; }

public:
    // 执行 O(V^3) Floyd-Warshall。预检 max_vertices 与 n*n 乘法溢出，
    // 并在松弛阶段识别对角负权或无界态向上传播 unbounded。
    // Builds the table with overflow checks and exact negative-cycle propagation.
    static result<all_pairs> build(const graph::adjacency_list& g, std::size_t max_vertices = 512) {
        const auto n = g.size();
        if (n > max_vertices || (n && n > std::vector<entry>{}.max_size() / n))
            return errc::too_large;
        all_pairs out(n);
        for (std::size_t i = 0; i < n; ++i) {
            out.at(i, i) = {totals::accumulator{}, i, state::finite};
            for (auto arc : g.outgoing()[i]) {
                auto& target = out.at(i, arc.to);
                totals::accumulator cost(g.edges()[arc.edge_id].weight);
                if (target.status == state::missing || cost < target.cost)
                    target = {cost, arc.to, state::finite};
            }
        }
        for (std::size_t k = 0; k < n; ++k) {
            const auto& diagonal = out.at(k, k);
            const bool cycle = diagonal.status == state::unbounded ||
                               diagonal.cost < totals::accumulator{};
            for (std::size_t i = 0; i < n; ++i) {
                const auto& a = out.at(i, k);
                if (a.status == state::missing) continue;
                for (std::size_t j = 0; j < n; ++j) {
                    const auto& b = out.at(k, j);
                    auto& dest = out.at(i, j);
                    if (b.status == state::missing || dest.status == state::unbounded) continue;
                    if (cycle || a.status == state::unbounded || b.status == state::unbounded) {
                        dest.status = state::unbounded;
                        continue;
                    }
                    auto candidate = a.cost;
                    if (!candidate.add(b.cost)) return errc::too_large;
                    if (dest.status == state::missing || candidate < dest.cost)
                        dest = {candidate, a.next, state::finite};
                }
            }
        }
        return out;
    }

    std::size_t size() const noexcept { return map_.empty() ? 0 : n_; }
    // 查询点对最短距离。
    // Queries shortest distance from from to to.
    result<std::int64_t> distance(std::size_t from, std::size_t to) const {
        if (from >= size() || to >= size()) return errc::invalid_argument;
        const auto& e = at(from, to);
        if (e.status == state::missing) return errc::not_found;
        if (e.status == state::unbounded) return errc::invalid_data;
        return e.cost.value();
    }
    // 沿 next 指针重建最短路径（先调 distance 校验可达性与有限性）。
    // Reconstructs a finite shortest path via next hops.
    result<std::vector<std::size_t>> path(std::size_t from, std::size_t to) const {
        auto cost = distance(from, to);
        if (!cost) return cost.error();
        std::vector<std::size_t> route{from};
        while (from != to) {
            if (route.size() >= size()) return errc::invalid_data;
            from = at(from, to).next;
            route.push_back(from);
        }
        return route;
    }
};

} // namespace kaede::paths
