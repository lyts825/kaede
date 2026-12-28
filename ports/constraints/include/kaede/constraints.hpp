// constraints.hpp 求解奇偶约束、二元布尔可满足性和差分约束。
// constraints.hpp solves parity constraints, 2-SAT, and difference constraints.

#pragma once

#include <kaede/graph.hpp>
#include <kaede/result.hpp>
#include <kaede/totals.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <numeric>
#include <utility>
#include <vector>

namespace kaede::constraints {

// 带奇偶边权的并查集，维护变量间相等或相反约束。
// Weighted union-by-size DSU encoding equality/inequality constraints.
//
// Each edge to a parent says whether the two vertices must differ.
// Union by size bounds the path length even for read-only queries.
class parity_set {
    std::vector<std::size_t> parent_, size_;
    std::vector<bool> opposite_;

    // 私有只读追踪：返回 v 所在根及相对根的奇偶位。
    // Private helper returning (root, parity_to_root).
    std::pair<std::size_t, bool> trace(std::size_t v) const {
        bool bit = false;
        while (parent_[v] != v) {
            bit = bit != opposite_[v];
            v = parent_[v];
        }
        return {v, bit};
    }

public:
    // 构造含 n 个独立变量的约束集。
    // Initializes n unconstrained variables.
    explicit parity_set(std::size_t n) : parent_(n), size_(n, 1), opposite_(n) {
        std::iota(parent_.begin(), parent_.end(), std::size_t{0});
    }
    std::size_t size() const noexcept { return parent_.size(); }

    // 查询 a 与 b 是否已知必须不同。
    // Queries whether a and b are constrained to differ.
    result<bool> different(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        const auto x = trace(a), y = trace(b);
        if (x.first != y.first) return errc::not_found;
        return x.second != y.second;
    }
    // 施加 a == b 或 a != b 约束。
    // Adds an equality or inequality constraint between a and b.
    //
    // True means a merge, false means already implied. A contradiction
    // leaves the accepted constraints unchanged.
    result<bool> require(std::size_t a, std::size_t b, bool different) {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        auto [u, x] = trace(a);
        auto [v, y] = trace(b);
        const bool opposite = (x != y) != different;
        if (u == v) {
            if (opposite) return errc::invalid_data;
            return false;
        }
        if (size_[u] < size_[v]) std::swap(u, v);
        parent_[v] = u;
        opposite_[v] = opposite;
        size_[u] += size_[v];
        return true;
    }
};

// 2-SAT 文字：assignment[variable] == value 时为真。
// 2-SAT literal satisfied iff assignment[variable] == value.
struct literal {
    std::size_t variable;
    bool value;
};
// 2-SAT 析取子句 first OR second。
// 2-SAT disjunction clause (first OR second).
struct clause {
    literal first, second;
};

// 求解 2-SAT 可满足性并返回一组布尔赋值。
// Solves 2-SAT via implication graph SCCs.
//
// A literal is true when assignment[variable] == value. Each pair is an OR.
inline result<std::vector<bool>> two_sat(std::size_t variables, const std::vector<clause>& clauses) {
    for (auto c : clauses)
        if (c.first.variable >= variables || c.second.variable >= variables)
            return errc::invalid_argument;
    if (variables > std::vector<std::vector<graph::arc>>{}.max_size() / 2 ||
        clauses.size() > std::vector<graph::edge>{}.max_size() / 2)
        return errc::too_large;
    graph::adjacency_list implications(variables * 2);
    auto id = [](literal l) { return l.variable * 2 + l.value; };
    for (auto c : clauses) {
        const auto x = id(c.first), y = id(c.second);
        (void)implications.add_edge(x ^ 1, y);
        (void)implications.add_edge(y ^ 1, x);
    }
    // graph's Kosaraju pass numbers components from sources to sinks.
    const auto parts = graph::strongly_connected_components(implications);
    std::vector<bool> assignment(variables);
    for (std::size_t i = 0; i < variables; ++i) {
        const auto no = parts.label[2 * i], yes = parts.label[2 * i + 1];
        if (no == yes) return errc::not_found;
        assignment[i] = yes > no;
    }
    return assignment;
}

// 差分约束规则 x[to] - x[from] <= maximum。
// Difference constraint x[to] - x[from] <= maximum.
struct bound {
    std::size_t from, to;
    std::int64_t maximum;
};

// 求解差分约束不等式组的一组可行 int64_t 解。
// Solves a system of difference constraints using wide accumulators.
//
// Solve x[to] - x[from] <= maximum. All vertices start at zero, equivalent
// to adding one virtual source. An improvement in round n proves infeasibility.
inline result<std::vector<std::int64_t>> differences(std::size_t n, const std::vector<bound>& rules) {
    for (auto rule : rules)
        if (rule.from >= n || rule.to >= n) return errc::invalid_argument;
    if (n > std::vector<totals::accumulator>{}.max_size()) return errc::too_large;
    std::vector<totals::accumulator> values(n);
    for (std::size_t round = 0; round < n; ++round) {
        bool changed = false;
        for (auto rule : rules) {
            auto next = values[rule.from];
            if (!next.add(rule.maximum)) return errc::too_large;
            if (next < values[rule.to]) {
                if (round == n - 1) return errc::not_found;
                values[rule.to] = next;
                changed = true;
            }
        }
        if (!changed) break;
    }

    // A common translation preserves every difference. Use the full signed
    // range when a feasible lower endpoint falls below INT64_MIN.
    totals::accumulator shift;
    if (!values.empty()) {
        auto low = *std::min_element(values.begin(), values.end());
        totals::accumulator floor((std::numeric_limits<std::int64_t>::min)());
        if (low < floor) {
            shift = floor;
            if (!shift.subtract(low)) return errc::too_large;
        }
    }
    std::vector<std::int64_t> out;
    out.reserve(n);
    for (auto x : values) {
        if (!x.add(shift)) return errc::too_large;
        auto value = x.value();
        if (!value) return value.error();
        out.push_back(*value);
    }
    return out;
}

} // namespace kaede::constraints
