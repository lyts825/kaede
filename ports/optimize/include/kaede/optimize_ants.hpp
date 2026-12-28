// optimize_ants.hpp 用精英蚁群算法搜索有向或无向代价矩阵上的旅行商回路。
// optimize_ants.hpp uses elitist ant colony optimization to search for tours on symmetric or
// asymmetric cost matrices.

#pragma once

#include <kaede/optimize_common.hpp>

namespace kaede::optimize {

using cost_matrix = std::vector<point>;

// 精英蚁群优化（ACO）求解 TSP/哈密顿回路的配置。
// Configuration for the elitist Ant Colony Optimization (ACO) TSP solver.
struct ant_options : options {
    std::size_t ants = 24;
    std::size_t start = 0;
    double evaporation = 0.25;
    double trail_weight = 1;
    double heuristic_weight = 2;
    std::optional<double> exploration; // Per step. Default adapts to the tour length.
};

// 校验哈密顿回路排列合法性并计算闭合回路总代价（被 ant_colony 与 two_opt 共用）。
// Validates a Hamiltonian tour permutation and sums its closed-loop edge costs (shared by
// ant_colony and two_opt).
//
// The starting vertex occurs once. The final edge closes the tour.
inline result<double> tour_cost(const cost_matrix& costs, const permutation& order) {
    const auto n = costs.size();
    if (!n || order.size() != n) return errc::invalid_argument;
    std::vector<bool> seen(n);
    for (auto v : order) {
        if (v >= n || seen[v] || costs[v].size() != n) return errc::invalid_argument;
        seen[v] = true;
    }
    if (n == 1) return 0.0;
    double total = 0;
    auto from = order.back();
    for (auto to : order) {
        const double w = costs[from][to];
        if (w < 0 || !std::isfinite(w)) return errc::invalid_argument;
        total += w;
        if (!std::isfinite(total)) return errc::too_large;
        from = to;
    }
    return total;
}

namespace detail {

// 代价矩阵预检查摘要，记录最大非对角边权尺度与是否对称。
// Summary produced by cost matrix validation: maximum off-diagonal edge cost and symmetry flag.
struct cost_info {
    double scale;
    bool symmetric;
};

// 校验代价矩阵为非空方阵、元素非负有限且符合 max_cells 预算，同时推断尺度与对称性。
// Validates that costs is a non-empty, finite, non-negative square matrix within o.max_cells,
// returning scale and symmetry metadata.
inline result<cost_info> inspect_costs(const cost_matrix& costs, const options& o) {
    const auto n = costs.size();
    if (!n) return errc::invalid_argument;
    if (!fits(n, n, o)) return errc::too_large;
    double scale = 0;
    bool symmetric = true;
    for (std::size_t i = 0; i < n; ++i) {
        if (costs[i].size() != n) return errc::invalid_argument;
        for (std::size_t j = 0; j < n; ++j) {
            const double c = costs[i][j];
            if (c < 0 || !std::isfinite(c)) return errc::invalid_argument;
            if (i != j) scale = (std::max)(scale, c);
            if (j < i && costs[j][i] != c) symmetric = false;
        }
    }
    return cost_info{scale, symmetric};
}

// 在对数权重空间减去行最大值后再指数化做轮盘赌无放回抽样（保证至少一个候选权重为 1，
// 防止全下溢/上溢）。
// Subtracts the row maximum in log-weight space before exponentiating for roulette sampling without
// replacement (guaranteeing at least one weight equals 1, preventing total underflow/overflow).
//
// Draw one Hamiltonian tour without replacement. Subtract the largest
// log weight before exponentiation so at least one candidate has weight 1.
inline permutation draw_tour(const cost_matrix& log_weight, std::size_t start, double exploration,
                             random_stream& rng) {
    const auto n = log_weight.size();
    permutation remaining, path;
    remaining.reserve(n - 1);
    path.reserve(n);
    path.push_back(start);
    for (std::size_t i = 0; i < n; ++i) if (i != start) remaining.push_back(i);
    point weights(n);
    auto choose = [&]() {
        if (exploration > 0 && rng.unit() < exploration) return rng.index(remaining.size());
        const auto& row = log_weight[path.back()];
        double highest = row[remaining.front()];
        for (auto i : remaining) highest = (std::max)(highest, row[i]);
        double total = 0;
        for (std::size_t i = 0; i < remaining.size(); ++i) {
            weights[i] = std::exp(row[remaining[i]] - highest);
            total += weights[i];
        }
        double choice = rng.unit() * total;
        std::size_t selected = 0;
        while (selected + 1 < remaining.size() && choice >= weights[selected])
            choice -= weights[selected++];
        return selected;
    };
    while (remaining.size() > 1) {
        const auto selected = choose();
        path.push_back(remaining[selected]);
        remaining[selected] = remaining.back();
        remaining.pop_back();
    }
    path.push_back(remaining.back());
    return path;
}

} // namespace detail

// 精英蚁群系统。信息素强化采用固定增量 0.5 * evaporation（不除以回路总代价，
// 因此零代价回路同样合法）。每轮挥发保底 1e-12 并同时强化当轮冠军与全局冠军。
// Elitist ant colony system using fixed deposit 0.5 * evaporation (not divided by tour cost, so
// zero-cost tours remain valid), floor 1e-12 after evaporation, and reinforcement of both
// round-best and global-best tours.
//
// An elitist ant colony on a complete, possibly asymmetric, cost matrix.
// Reinforce the round winner and the global winner without dividing by
// the tour cost: zero-cost edges and zero-cost tours are valid inputs.
inline result<solution<permutation>> ant_colony(const cost_matrix& costs, const ant_options& o = {}) {
    const auto n = costs.size();
    if (!detail::valid(o) || !o.ants || o.start >= n ||
        (o.exploration && !detail::probability(*o.exploration)) ||
        !(o.evaporation > 0 && o.evaporation <= 1) ||
        !std::isfinite(o.trail_weight) || o.trail_weight < 0 ||
        !std::isfinite(o.heuristic_weight) || o.heuristic_weight < 0) return errc::invalid_argument;
    auto info = detail::inspect_costs(costs, o);
    if (!info) return info.error();
    const double scale = info->scale;
    const bool symmetric = info->symmetric;

    detail::search<permutation> run(o);
    auto objective = [&](const permutation& route) { return tour_cost(costs, route); };
    if (n <= 2) {
        permutation path{o.start};
        if (n == 2) path.push_back(1 - o.start);
        auto v = run.evaluate(path, objective);
        if (!v) return v.error();
        return run.finish();
    }
    // The last vertex is forced, leaving n-2 choices. Limit the expected
    // number of uniform choices to two per tour on larger problems.
    const double exploration = o.exploration.value_or((std::min)(0.2, 2.0 / (n - 2)));
    random_stream rng(o.seed);
    cost_matrix trail(n, point(n, 1)), heuristic(n, point(n)), log_weight(n, point(n));
    const auto exponent = o.direction == goal::minimize ? -o.heuristic_weight : o.heuristic_weight;
    if (scale > 0) {
        for (std::size_t i = 0; i < n; ++i)
            for (std::size_t j = 0; j < n; ++j) {
                if (i == j) continue;
                heuristic[i][j] = exponent * std::log(costs[i][j] / scale + 1e-12);
                if (!std::isfinite(heuristic[i][j])) return errc::too_large;
            }
    }
    auto reinforce = [&](const permutation& route) {
        auto from = route.back();
        for (auto to : route) {
            trail[from][to] += 0.5 * o.evaporation;
            if (symmetric) trail[to][from] += 0.5 * o.evaporation;
            from = to;
        }
    };
    for (;;) {
        ++run.iterations;
        for (std::size_t i = 0; i < n; ++i)
            for (std::size_t j = 0; j < n; ++j) {
                const auto w = o.trail_weight * std::log(trail[i][j]) + heuristic[i][j];
                if (!std::isfinite(w)) return errc::too_large;
                log_weight[i][j] = w;
            }
        permutation winner;
        double value = 0;
        for (std::size_t ant = 0; ant < o.ants; ++ant) {
            auto route = detail::draw_tour(log_weight, o.start, exploration, rng);
            auto v = run.evaluate(route, objective);
            if (!v) return v.error();
            if (run.done()) return run.finish();
            if (winner.empty() || run.better(*v, value)) {
                value = *v;
                winner = std::move(route);
            }
        }
        for (auto& row : trail)
            for (auto& v : row) v = (std::max)(1e-12, v * (1 - o.evaporation));
        reinforce(winner);
        reinforce(*run.best());
    }
}

} // namespace kaede::optimize
