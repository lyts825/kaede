// optimize_genetic.hpp 提供遗传算法框架，支持连续向量、二进制串和排列。
// optimize_genetic.hpp provides a genetic algorithm engine and solvers for continuous vectors, bit
// strings, and permutations.

#pragma once

#include <kaede/optimize_common.hpp>
#include <numeric>

namespace kaede::optimize {

// 通用、实数、二进制及排列遗传算法的配置选项。
// Configuration options shared by generic, real, binary, and permutation genetic algorithms.
struct genetic_options : options {
    std::size_t population = 64;
    std::size_t elite = 1;
    std::size_t tournament = 2;
    double crossover_rate = 0.9;
    double mutation_rate = 0.3; // Per non-elite child.
    double mutation_step = 0.15; // Real-valued genes, fraction of box width.
};

namespace detail {

// 校验遗传算法基础参数合法性。
// Validates genetic algorithm option invariants.
inline bool valid_genetic(const genetic_options& o) {
    return valid(o) && o.population >= 2 && o.elite < o.population &&
           o.tournament > 0 && o.tournament <= o.population &&
           probability(o.crossover_rate) && probability(o.mutation_rate);
}

// 存储种群单个个体的基因表示与已评估适应度，同时被 CE 与 CMA-ES 复用。
// Stores one individual's genotype and evaluated fitness. Also reused by CE and CMA-ES.
//
// Keep storage and elite selection independent of the user's callbacks.
// Each representation shares one vector and partial_sort instantiation.
template<class State>
struct individual {
    State genes;
    double fitness;
};

// 基于 std::partial_sort 提取前 count 名精英索引。
// Extracts the top count elite indices using std::partial_sort.
template<class State>
void rank_elite(permutation& order, std::size_t count, const std::vector<individual<State>>& parents,
                const search<State>& run) {
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::partial_sort(order.begin(), order.begin() + count, order.end(), [&](auto a, auto b) {
        const auto x = parents[a].fitness, y = parents[b].fitness;
        return x == y ? a < b : run.better(x, y);
    });
}

// 实数编码遗传算法及 nsga2 共用的种群初始化仿函数。
// Population initializer shared by continuous genetic and nsga2.
struct real_population {
    const point& start;

    point operator()(std::size_t i, random_stream& rng) const {
        return i ? random_point(start.size(), rng) : start;
    }
};

// 实数编码混合交叉算子（类 BLX-0.25 拓展区间插值/外推）。
// Real-valued blend crossover operator with 25% extrapolation margin (BLX-0.25-style [-0.25,
// 1.25]).
inline point blend(const point& a, const point& b, random_stream& rng) {
    point child(a.size());
    // A shared coefficient preserves correlations between genes.
    // Independent coefficients also explore off the parents' line.
    const bool shared = rng.unit() < 0.5;
    const double weight = shared ? 1.5 * rng.unit() - 0.25 : 0;
    for (std::size_t i = 0; i < a.size(); ++i) {
        const double t = shared ? weight : 1.5 * rng.unit() - 0.25;
        child[i] = clamp(a[i] + t * (b[i] - a[i]));
    }
    return child;
}

// 实数编码单坐标均匀扰动变异算子。
// Single-coordinate uniform perturbation mutation for real vectors.
struct mutate_coordinate {
    double step;

    void operator()(point& x, random_stream& rng) const {
        auto& gene = x[rng.index(x.size())];
        gene = clamp(gene + step * (2 * rng.unit() - 1));
    }
};

// 二进制串均匀交叉算子。
// Uniform crossover operator for binary strings.
inline binary uniform_child(binary a, const binary& b, random_stream& rng) {
    for (std::size_t j = 0; j < a.size(); ++j)
        if (rng.unit() < 0.5) a[j] = b[j];
    return a;
}

// 二进制单比特翻转突变算子。
// Single-bit flip mutation for binary strings.
inline void flip_bit(binary& x, random_stream& rng) { x[rng.index(x.size())].flip(); }

// 排列编码的顺序交叉（OX）算子。
// Order Crossover (OX) operator preserving permutation validity.
inline permutation order_child(const permutation& a, const permutation& b, random_stream& rng) {
    const auto n = a.size();
    auto left = rng.index(n), right = rng.index(n);
    if (right < left) std::swap(left, right);
    ++right;
    permutation child(n);
    std::vector<bool> used(n);
    for (auto i = left; i < right; ++i) {
        child[i] = a[i];
        used[a[i]] = true;
    }
    // Fill the remaining positions cyclically, preserving parent B's order.
    auto next = right % n;
    for (std::size_t i = 0; i < n; ++i) {
        const auto gene = b[(right + i) % n];
        if (!used[gene]) {
            child[next] = gene;
            next = (next + 1) % n;
        }
    }
    return child;
}

} // namespace detail

// 通用遗传算法框架（锦标赛选择 + 精英保留 + 交叉/变异 + 双缓冲代际交换）。
// Generic GA engine (tournament selection, elitism, crossover/mutation, double-buffered
// generations).
//
// init(index, rng) and cross(parent, parent, rng) return a state.
// mutate(child, rng) edits the child in place. Parents are read-only.
template<class Initialize, class Objective, class Crossover, class Mutate>
auto genetic_search(Initialize&& init, Objective&& objective, Crossover&& cross, Mutate&& mutate,
                    const genetic_options& o = {})
    -> result<solution<std::decay_t<std::invoke_result_t<Initialize&, std::size_t, random_stream&>>>> {
    using state = std::decay_t<std::invoke_result_t<Initialize&, std::size_t, random_stream&>>;
    static_assert(std::is_void_v<std::invoke_result_t<Mutate&, state&, random_stream&>>,
                  "mutate must update the child in place and return void");
    using individual = detail::individual<state>;
    if (!detail::valid_genetic(o)) return errc::invalid_argument;
    if (o.population > o.max_cells || o.population > std::vector<individual>{}.max_size() ||
        o.population > permutation{}.max_size()) return errc::too_large;

    detail::search<state> run(o);
    random_stream rng(o.seed);
    std::vector<individual> parents, next;
    parents.reserve((std::min)(o.population, o.max_evaluations));
    for (std::size_t i = 0; i < o.population; ++i) {
        state genes = std::invoke(init, i, rng);
        auto v = run.evaluate(genes, objective);
        if (!v) return v.error();
        if (run.done()) return run.finish();
        parents.push_back({std::move(genes), *v});
    }

    auto select = [&]() -> const state& {
        auto winner = rng.index(o.population);
        for (std::size_t j = 1; j < o.tournament; ++j) {
            const auto i = rng.index(o.population);
            if (run.better(parents[i].fitness, parents[winner].fitness)) winner = i;
        }
        return parents[winner].genes;
    };
    permutation order(o.population);
    next.reserve(o.population);
    for (;;) {
        ++run.iterations;
        next.clear();
        if (o.elite) {
            detail::rank_elite(order, o.elite, parents, run);
            for (std::size_t i = 0; i < o.elite; ++i) next.push_back(parents[order[i]]);
        }
        while (next.size() < o.population) {
            const auto& first = select();
            state child = rng.unit() < o.crossover_rate ? std::invoke(cross, first, select(), rng) : first;
            if (rng.unit() < o.mutation_rate) std::invoke(mutate, child, rng);
            auto v = run.evaluate(child, objective);
            if (!v) return v.error();
            if (run.done()) return run.finish();
            next.push_back({std::move(child), *v});
        }
        parents.swap(next);
    }
}

// 在归一化的盒域中，对连续候选点做交叉和坐标变异。
// Runs crossover and coordinate mutation on continuous candidates in a normalized box.
template<class Objective>
result<solution<point>> genetic(const box& domain, Objective&& objective, const genetic_options& o = {}) {
    if (!detail::valid_genetic(o) || !detail::probability(o.mutation_step))
        return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        if (!detail::fits(o.population, start.size(), o)) return errc::too_large;
        return genetic_search(detail::real_population{start}, score, detail::blend,
                              detail::mutate_coordinate{o.mutation_step}, o);
    });
}

// 用随机二进制串和一个全零串初始化种群，再做交叉和位翻转。
// Seeds the population with random bit strings and one all-zero string, then applies crossover and
// bit flips.
template<class Objective>
result<solution<binary>> binary_genetic(std::size_t length, Objective&& objective,
                                        const genetic_options& o = {}) {
    if (!length || !detail::valid_genetic(o)) return errc::invalid_argument;
    if (!detail::fits(o.population, length, o)) return errc::too_large;
    auto init = [length](std::size_t i, random_stream& rng) {
        binary x(length);
        if (i) for (std::size_t j = 0; j < length; ++j) x[j] = rng.unit() < 0.5;
        return x;
    };
    return genetic_search(init, objective, detail::uniform_child, detail::flip_bit, o);
}

// 用随机排列初始化种群，在交叉后通过子段反转变异。
// Seeds the population with random permutations and mutates offspring by reversing a slice.
template<class Objective>
result<solution<permutation>> permutation_genetic(std::size_t length, Objective&& objective,
                                                  const genetic_options& o = {}) {
    if (!length || !detail::valid_genetic(o)) return errc::invalid_argument;
    if (!detail::fits(o.population, length, o)) return errc::too_large;
    if (length == 1) {
        detail::search<permutation> run(o);
        auto value = run.evaluate(permutation{0}, objective);
        if (!value) return value.error();
        return run.finish();
    }
    auto init = [length](std::size_t i, random_stream& rng) {
        permutation x(length);
        std::iota(x.begin(), x.end(), std::size_t{0});
        if (i) for (auto j = length; j > 1; --j) std::swap(x[j - 1], x[rng.index(j)]);
        return x;
    };
    auto mutate = [](permutation& x, random_stream& rng) {
        auto a = rng.index(x.size()), b = rng.index(x.size() - 1);
        if (b >= a) ++b;
        if (b < a) std::swap(a, b);
        std::reverse(x.begin() + a, x.begin() + b + 1);
    };
    return genetic_search(init, objective, detail::order_child, mutate, o);
}

} // namespace kaede::optimize
