// optimize_pareto.hpp 提取非支配解，并用 NSGA-II 搜索多目标问题。
// optimize_pareto.hpp extracts non-dominated solutions and searches multi-objective problems with
// NSGA-II.

#pragma once

#include <kaede/optimize_genetic.hpp>

namespace kaede::optimize {

// 多目标遗传算法 NSGA-II 的独立配置结构体（支持混合最小化/最大化方向向量）。
// Configuration struct for multi-objective NSGA-II supporting mixed minimize/maximize goal vectors.
struct nsga_options {
    std::vector<goal> directions{goal::minimize, goal::minimize};
    std::uint64_t seed = 0;
    std::size_t max_evaluations = 10'000;
    std::size_t max_cells = 1'000'000;
    std::size_t population = 64;
    double crossover_rate = 0.9;
    double mutation_rate = 0.3;
    double mutation_step = 0.15; // Continuous variables only.
};

// 表示 Pareto 前沿或候选池中的单个解（决策状态、目标值向量与从 1 开始计数的评估序号）。
// Represents one solution in the Pareto pool or archive (state, objective vector values, and
// 1-based evaluation).
template<class State>
struct pareto_choice {
    State state;
    point values;
    std::size_t evaluation;
};

// NSGA-II 的返回值结构，保存独立归档的非支配解集及运行统计。
// Result struct for NSGA-II holding the archived non-dominated front and run counts.
template<class State>
struct pareto_solution {
    std::vector<pareto_choice<State>> front;
    std::size_t evaluations = 0, iterations = 0;
    stop_reason reason = stop_reason::budget;
};

namespace detail {

using score_rows = std::vector<const point*>;

// 校验目标方向向量至少含 2 个元素且均为合法 goal 枚举值。
// Validates that goals contains at least two valid goal directions.
inline bool valid_goals(const std::vector<goal>& goals) {
    return goals.size() >= 2 && std::all_of(goals.begin(), goals.end(), [](goal g) {
        return g == goal::minimize || g == goal::maximize;
    });
}

// 校验单个目标得分向量长度匹配 goals 且所有分量有限。
// Checks that an objective score row matches goals.size() and contains only finite values.
inline bool valid_row(const point& values, const std::vector<goal>& goals) {
    return values.size() == goals.size() &&
           std::all_of(values.begin(), values.end(), [](double v) { return std::isfinite(v); });
}

// 按单维目标方向 direction 判断标量 a 是否严格优于 b。
// Tests whether scalar a strictly beats b under a single objective direction.
inline bool preferred(double a, double b, goal direction) {
    return direction == goal::minimize ? a < b : a > b;
}

// 判断目标向量 a 是否 Pareto 支配 b（所有维度不劣于且至少一维严格优于）。
// Tests Pareto dominance: a is no worse than b on every objective and strictly better on at least
// one.
inline bool dominates(const point& a, const point& b, const std::vector<goal>& goals) {
    bool strict = false;
    for (std::size_t j = 0; j < goals.size(); ++j) {
        if (preferred(b[j], a[j], goals[j])) return false;
        strict |= a[j] != b[j];
    }
    return strict;
}

// 返回按混合目标方向字典序排列的行索引，保证任意支配者一定排在被支配者之前。
// Returns row indices sorted lexicographically by objective directions so every dominator precedes
// all points it dominates.
//
// Every dominator precedes its dominated rows, even with mixed directions.
inline permutation score_order(const score_rows& rows, const std::vector<goal>& goals) {
    permutation order(rows.size());
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), [&](std::size_t i, std::size_t k) {
        const auto& a = *rows[i];
        const auto& b = *rows[k];
        for (std::size_t j = 0; j < goals.size(); ++j)
            if (a[j] != b[j]) return preferred(a[j], b[j], goals[j]);
        return i < k;
    });
    return order;
}

// 从给定目标值行集合中提取去重后的第一非支配前沿（Pareto 前沿）索引。
// Extracts deduplicated non-dominated front indices from rows.
inline permutation front_indices(const score_rows& rows, const std::vector<goal>& goals) {
    permutation front;
    for (auto i : score_order(rows, goals)) {
        const auto& v = *rows[i];
        if (!front.empty()) {
            const auto& last = *rows[front.back()];
            if (v == last) continue;
            // In two dimensions the second score must strictly improve.
            if (goals.size() == 2) {
                if (!preferred(v[1], last[1], goals[1])) continue;
            } else if (std::any_of(front.begin(), front.end(), [&](std::size_t k) {
                return dominates(*rows[k], v, goals);
            })) continue;
        }
        front.push_back(i);
    }
    return front;
}

// 保存个体的非支配层号（越小越好）与拥挤距离（越大越好）。
// Stores an individual's non-dominated front layer (lower is better) and crowding distance (higher
// is better).
struct pareto_rank {
    std::size_t layer = 0;
    double distance = 0;
    // 优先选择非支配层级更小的个体，同层时优先选拥挤距离更大的个体。
    // Prefers the lower non-dominated layer, then the larger crowding distance within that layer.
    bool better(const pareto_rank& other) const {
        return layer == other.layer ? distance > other.distance : layer < other.layer;
    }
};

// 执行无需 O(n^2) 邻接表的非支配分层，并计算每层各唯一目标向量的归一化拥挤距离。
// Assigns non-dominated layers without a quadratic adjacency table and computes normalized crowding
// distance per layer.
//
// Rank by successive non-dominated layers without a quadratic adjacency
// table. Count a repeated objective vector once for crowding distance.
inline std::vector<pareto_rank> rank_population(const score_rows& rows, const std::vector<goal>& goals) {
    std::vector<pareto_rank> rank(rows.size());
    std::vector<permutation> layers;
    const auto ordered = score_order(rows, goals);
    for (std::size_t i = 0; i < ordered.size(); ++i) {
        const auto k = ordered[i];
        if (i && *rows[ordered[i - 1]] == *rows[k]) {
            rank[k] = {rank[ordered[i - 1]].layer, -1};
            continue;
        }
        auto& layer = rank[k].layer;
        for (std::size_t j = 0; j < i; ++j) {
            const auto p = ordered[j];
            if (rank[p].layer >= layer && dominates(*rows[p], *rows[k], goals))
                layer = rank[p].layer + 1;
        }
        if (layer == layers.size()) layers.emplace_back();
        layers[layer].push_back(k);
    }
    const auto infinite = std::numeric_limits<double>::infinity();
    for (auto& front : layers) {
        if (front.size() <= 2) {
            for (auto i : front) rank[i].distance = infinite;
            continue;
        }
        for (std::size_t j = 0; j < goals.size(); ++j) {
            auto value = [&](std::size_t i) { return (*rows[i])[j]; };
            std::sort(front.begin(), front.end(), [&](auto a, auto b) {
                return value(a) == value(b) ? a < b : value(a) < value(b);
            });
            const double lo = value(front.front()), hi = value(front.back());
            if (lo == hi) continue;
            rank[front.front()].distance = rank[front.back()].distance = infinite;
            for (std::size_t i = 1; i + 1 < front.size(); ++i) {
                const double left = normalized({lo, hi, value(front[i - 1])});
                const double right = normalized({lo, hi, value(front[i + 1])});
                rank[front[i]].distance += right - left;
            }
        }
    }
    return rank;
}

template<class State>
using pareto_pool = std::vector<pareto_choice<State>>;

// 对父子合并池（通常规模 2N）分层排序并截断保留前 o.population 个幸存者。
// Ranks the combined parent+offspring pool (typically 2N) and truncates it to the top o.population
// survivors.
template<class State>
std::vector<pareto_rank> select_survivors(pareto_pool<State>& pool, const nsga_options& o) {
    score_rows rows;
    for (const auto& candidate : pool) rows.push_back(&candidate.values);
    auto rank = rank_population(rows, o.directions);
    permutation indices(pool.size());
    std::iota(indices.begin(), indices.end(), std::size_t{0});
    std::sort(indices.begin(), indices.end(), [&](auto a, auto b) {
        if (rank[a].better(rank[b])) return true;
        if (rank[b].better(rank[a])) return false;
        return pool[a].evaluation < pool[b].evaluation;
    });
    pareto_pool<State> next;
    std::vector<pareto_rank> selected;
    next.reserve(o.population);
    selected.reserve(o.population);
    for (std::size_t i = 0; i < o.population; ++i) {
        selected.push_back(rank[indices[i]]);
        next.push_back(std::move(pool[indices[i]]));
    }
    pool.swap(next);
    return selected;
}

// 仅合并新一轮新评估候选与现有归档集，并受 max_cells 保护。
// Merges only newly evaluated candidates with the existing archive under max_cells protection.
//
// The reporting archive is separate from the bounded breeding population.
// Merge only the new evaluations, before truncating a generation.
template<class State>
result<void> archive_front(pareto_pool<State>& archive, const pareto_pool<State>& pool,
                           std::size_t first, std::size_t width, const nsga_options& o) {
    score_rows rows;
    if (pool.size() - first > rows.max_size() - archive.size()) return errc::too_large;
    rows.reserve(archive.size() + pool.size() - first);
    for (const auto& item : archive) rows.push_back(&item.values);
    for (std::size_t i = first; i < pool.size(); ++i) rows.push_back(&pool[i].values);
    const auto keep = front_indices(rows, o.directions);
    if (keep.size() > o.max_cells / width || keep.size() > archive.max_size()) return errc::too_large;
    pareto_pool<State> updated;
    updated.reserve(keep.size());
    for (auto i : keep) {
        if (i < archive.size()) updated.push_back(std::move(archive[i]));
        else updated.push_back(pool[first + (i - archive.size())]);
    }
    archive.swap(updated);
    return {};
}

// 校验 nsga_options 的基础合法性。
// Validates shared fields of nsga_options.
inline bool valid_nsga(const nsga_options& o) {
    return valid_goals(o.directions) && o.population >= 2 && o.max_evaluations &&
           probability(o.crossover_rate) && probability(o.mutation_rate);
}

// NSGA-II 主演化循环（二元拥挤锦标赛 + 交叉/变异 + 归档合并 + 幸存截断）。
// Main NSGA-II evolution loop (binary crowded tournament, crossover/mutation, archive merge,
// survivor truncation).
template<class State, class Objective, class Init, class Cross, class Mutate>
result<pareto_solution<State>> evolve_front(std::size_t length, Objective& objective, Init init,
                                            Cross cross, Mutate mutate, const nsga_options& o) {
    const auto width = (std::max)(length, o.directions.size());
    pareto_pool<State> pool;
    if (o.population > o.max_cells / width / 2 || o.population > pool.max_size() / 2)
        return errc::too_large;
    pareto_solution<State> answer;
    random_stream rng(o.seed);
    std::vector<pareto_rank> rank;
    auto select = [&]() -> const State& {
        const auto a = rng.index(o.population), b = rng.index(o.population);
        return pool[rank[b].better(rank[a]) ? b : a].state;
    };
    auto reproduce = [&]() {
        const auto& parent = select();
        State x = rng.unit() < o.crossover_rate ? cross(parent, select(), rng) : parent;
        if (rng.unit() < o.mutation_rate) mutate(x, rng);
        return x;
    };
    for (;;) {
        const auto first = pool.size();
        const auto count = (std::min)(o.population, o.max_evaluations - answer.evaluations);
        pool.reserve(first + count);
        for (std::size_t i = 0; i < count; ++i) {
            State x = first ? reproduce() : init(i, rng);
            result<point> scores = std::invoke(objective, std::as_const(x));
            if (!scores) return scores.error();
            if (!valid_row(*scores, o.directions)) return errc::invalid_data;
            pool.push_back({std::move(x), std::move(*scores), ++answer.evaluations});
        }
        auto saved = archive_front(answer.front, pool, first, width, o);
        if (!saved) return saved.error();
        if (answer.evaluations == o.max_evaluations) return answer;
        rank = select_survivors(pool, o);
        ++answer.iterations;
    }
}

} // namespace detail

// 公有离线工具函数，从一组目标值向量中提取按请求方向排序的非支配前沿下标（全维平局时先输入者胜）。
// Public offline utility returning indices of the non-dominated front ordered by goals (first input
// wins full ties).
//
// Return input indices ordered by the requested preferences. The first
// input wins a tie across every objective.
inline result<permutation> pareto_front(const std::vector<point>& scores, const std::vector<goal>& goals) {
    if (!detail::valid_goals(goals)) return errc::invalid_argument;
    detail::score_rows rows;
    rows.reserve(scores.size());
    for (const auto& v : scores) {
        if (!detail::valid_row(v, goals)) return errc::invalid_data;
        rows.push_back(&v);
    }
    return detail::front_indices(rows, goals);
}

// 在盒约束的连续坐标上执行 NSGA-II。所有坐标固定时只需评估一个点。
// Runs NSGA-II over bounded continuous coordinates. A fully fixed box needs one evaluation.
template<class Objective>
result<pareto_solution<point>> nsga2(const box& domain, Objective&& objective, const nsga_options& o = {}) {
    if (!detail::valid_nsga(o) || !detail::probability(o.mutation_step)) return errc::invalid_argument;
    options limits;
    limits.max_cells = o.max_cells;
    detail::unit_box space(domain);
    auto initialized = space.initialize(limits);
    if (!initialized) return initialized.error();
    if (space.start.empty()) {
        if (o.directions.size() > o.max_cells) return errc::too_large;
        result<point> scores = std::invoke(objective, std::as_const(space.x));
        if (!scores) return scores.error();
        if (!detail::valid_row(*scores, o.directions)) return errc::invalid_data;
        pareto_solution<point> single;
        single.evaluations = 1;
        if (o.max_evaluations > 1) single.reason = stop_reason::converged;
        single.front.push_back({std::move(space.x), std::move(*scores), 1});
        return single;
    }
    detail::mapped_score<std::remove_reference_t<Objective>> mapped{space, objective};
    auto result = detail::evolve_front<point>(domain.size(), mapped, detail::real_population{space.start},
                                               detail::blend, detail::mutate_coordinate{o.mutation_step}, o);
    if (!result) return result.error();
    for (auto& item : result->front) item.state = space.expand(item.state);
    return result;
}

// 在二进制串上执行 NSGA-II，以全零和全一串作为初代的候选。
// Runs NSGA-II over bit strings, seeding the initial population with all-zero and all-one
// candidates.
template<class Objective>
result<pareto_solution<binary>> binary_nsga2(std::size_t length, Objective&& objective,
                                             const nsga_options& o = {}) {
    if (!length || !detail::valid_nsga(o)) return errc::invalid_argument;
    if (length > binary{}.max_size()) return errc::too_large;
    auto init = [length](std::size_t i, random_stream& rng) {
        binary x(length, i == 1);
        if (i > 1)
            for (std::size_t j = 0; j < length; ++j) x[j] = rng.unit() < 0.5;
        return x;
    };
    return detail::evolve_front<binary>(length, objective, init, detail::uniform_child, detail::flip_bit, o);
}

} // namespace kaede::optimize
