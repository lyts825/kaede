// assignment.hpp 求二分图最大匹配和最小代价的行列分配。
// assignment.hpp computes maximum bipartite matchings and minimum-cost row-to-column assignments.

#pragma once

#include <kaede/number.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <optional>
#include <vector>

namespace kaede::assignment {

// 承载最大匹配规模、两侧配对关系及最小点覆盖顶点列表。
// Stores matching cardinality, paired IDs on both sides, and minimum vertex cover.
struct matching {
    std::size_t count = 0;
    std::vector<std::optional<std::size_t>> left, right;
    std::vector<std::size_t> cover_left, cover_right;
};

// 迭代式分层 Hopcroft-Karp 最大匹配并附带最小点覆盖，O(E√V)。右端 ID 越界返 invalid_argument，
// 过大返 too_large。
// Iterative Hopcroft-Karp with König cover extraction. O(E√V). Out-of-range right ID returns
// invalid_argument, oversized returns too_large.
//
// Hopcroft-Karp. The rows list the allowed right IDs for each left ID.
// The last unsuccessful BFS also gives a minimum vertex cover.
inline result<matching> maximum_matching(const std::vector<std::vector<std::size_t>>& allowed,
                                          std::size_t right_count) {
    const auto n = allowed.size(), unreachable = n + 1;
    for (const auto& row : allowed)
        for (auto v : row)
            if (v >= right_count) return errc::invalid_argument;

    matching out;
    out.left.resize(n);
    if (right_count > out.right.max_size()) return errc::too_large;
    out.right.resize(right_count);
    std::vector<std::size_t> depth(n), cursor(n), queue, path;
    for (;;) {
        queue.clear();
        std::fill(depth.begin(), depth.end(), unreachable);
        for (std::size_t u = 0; u < n; ++u) {
            if (out.left[u]) continue;
            depth[u] = 0;
            queue.push_back(u);
        }

        auto shortest = unreachable;
        for (std::size_t i = 0; i < queue.size(); ++i) {
            const auto u = queue[i];
            if (depth[u] >= shortest) break;
            for (auto v : allowed[u]) {
                const auto next = out.right[v];
                if (!next) shortest = depth[u] + 1;
                else if (depth[*next] == unreachable) {
                    depth[*next] = depth[u] + 1;
                    queue.push_back(*next);
                }
            }
        }
        if (shortest == unreachable) break;

        // Follow the layered graph iteratively. A failed row is exhausted for
        // this phase. At a free right vertex, reverse the entire matched path.
        std::fill(cursor.begin(), cursor.end(), 0);
        for (std::size_t root = 0; root < n; ++root) {
            if (out.left[root]) continue;
            path.push_back(root);
            while (!path.empty()) {
                const auto u = path.back();
                auto& i = cursor[u];
                if (i == allowed[u].size()) {
                    depth[u] = unreachable;
                    path.pop_back();
                    continue;
                }
                auto v = allowed[u][i++];
                if (auto next = out.right[v]) {
                    if (depth[u] + 1 < shortest && depth[*next] == depth[u] + 1)
                        path.push_back(*next);
                    continue;
                }
                if (depth[u] + 1 != shortest) continue;
                while (!path.empty()) {
                    const auto row = path.back();
                    path.pop_back();
                    const auto old = out.left[row];
                    out.left[row] = v;
                    out.right[v] = row;
                    if (old) v = *old;
                }
                ++out.count;
            }
        }
    }
    for (std::size_t u = 0; u < n; ++u)
        if (depth[u] == unreachable) out.cover_left.push_back(u);
    for (std::size_t v = 0; v < right_count; ++v)
        if (out.right[v] && depth[*out.right[v]] != unreachable) out.cover_right.push_back(v);
    return out;
}

// 承载最小权指派的总代价与每行分配的列下标。
// Stores total assignment cost and chosen column per row.
struct allocation {
    std::int64_t cost = 0;
    std::vector<std::size_t> column;
};

// 在 n × m 代价矩阵上为每行分配互不相同的列，使总代价最小。
// Assigns every row a distinct column minimizing total int64_t cost.
//
// Rectangular Hungarian algorithm. Every row gets a different column.
// Reduced costs, potentials and the running total must fit in int64_t.
inline result<allocation> minimum_cost(const std::vector<std::vector<std::int64_t>>& cost) {
    if (cost.empty()) return allocation{};
    const auto n = cost.size(), m = cost.front().size();
    for (const auto& row : cost)
        if (row.size() != m) return errc::invalid_argument;
    if (n > m) return errc::not_found;

    using i64 = std::int64_t;
    // Index zero is a temporary unmatched column, never a cost-matrix index.
    std::vector<i64> u(n + 1), v(m + 1);
    std::vector<std::size_t> row(m + 1), parent(m + 1);
    std::vector<std::optional<i64>> slack(m + 1);
    std::vector<bool> used(m + 1);
    for (std::size_t i = 1; i <= n; ++i) {
        u[i] = *std::min_element(cost[i - 1].begin(), cost[i - 1].end());
        row[0] = i;
        std::fill(slack.begin(), slack.end(), std::nullopt);
        std::fill(used.begin(), used.end(), false);
        std::size_t col = 0;
        do {
            used[col] = true;
            const auto r = row[col];
            std::size_t best = 0;
            for (std::size_t j = 1; j <= m; ++j) {
                if (used[j]) continue;
                auto adjusted = number::checked_sub(cost[r - 1][j - 1], u[r]);
                if (!adjusted) return adjusted.error();
                auto reduced = number::checked_sub(*adjusted, v[j]);
                if (!reduced) return reduced.error();
                if (!slack[j] || *reduced < *slack[j]) {
                    slack[j] = *reduced;
                    parent[j] = col;
                }
                if (!best || *slack[j] < *slack[best]) best = j;
            }
            const auto delta = *slack[best];
            for (std::size_t j = 0; j <= m; ++j) {
                if (!used[j]) {
                    *slack[j] -= delta;
                    continue;
                }
                auto next = number::checked_add(u[row[j]], delta);
                if (!next) return next.error();
                u[row[j]] = *next;
                if (j) {
                    auto offset = number::checked_sub(v[j], delta);
                    if (!offset) return offset.error();
                    v[j] = *offset;
                }
            }
            col = best;
        } while (row[col]);

        while (col) {
            row[col] = row[parent[col]];
            col = parent[col];
        }
    }

    allocation out;
    out.column.resize(n);
    for (std::size_t j = 1; j <= m; ++j)
        if (row[j]) out.column[row[j] - 1] = j - 1;
    for (std::size_t i = 0; i < n; ++i) {
        auto total = number::checked_add(out.cost, cost[i][out.column[i]]);
        if (!total) return total.error();
        out.cost = *total;
    }
    return out;
}

} // namespace kaede::assignment
