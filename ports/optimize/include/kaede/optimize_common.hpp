// optimize_common.hpp 定义优化器共享的停止条件、评估跟踪、随机数流和坐标映射。
// optimize_common.hpp defines stopping conditions, evaluation tracking, random sampling, and
// coordinate mappings shared by optimizers.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <optional>
#include <random>
#include <type_traits>
#include <utility>
#include <vector>

namespace kaede::optimize {

using point = std::vector<double>;
using permutation = std::vector<std::size_t>;
using binary = std::vector<bool>;

// 描述单个连续决策变量的闭区间边界与可选初始值。
// Defines a closed interval [lower, upper] and optional initial coordinate for one continuous
// decision variable.
struct bound {
    double lower, upper;
    std::optional<double> initial = std::nullopt;
};
using box = std::vector<bound>;

// 指定目标函数的优化方向（最小化或最大化）。
// Specifies whether an objective is minimized or maximized.
enum class goal { minimize, maximize };
// 报告优化求解终止的原因。
// Reports why an optimization run terminated.
enum class stop_reason { budget, target, stalled, converged };

// 全部单目标优化求解器共用的基础配置结构体。
// Shared base configuration inherited by all single-objective solver option structs.
struct options {
    goal direction = goal::minimize;
    std::uint64_t seed = 0;
    std::size_t max_evaluations = 10'000;
    std::size_t stall_evaluations = 0; // Zero disables the stall check.
    std::optional<double> target;
    std::size_t max_cells = 1'000'000; // Per dense table, not a byte limit.
};

// 统一的求解结果数据结构，记录最优状态、目标值与完整统计信息。
// Unified solver output containing the best state, score, and run diagnostics.
template<class State>
struct solution {
    State best;
    double value;
    double initial_value; // Score of the first candidate.
    std::size_t evaluations;
    std::size_t best_evaluation; // One-based, first occurrence of the best score.
    std::size_t iterations;      // Rounds started, excluding initialization.
    stop_reason reason;
};

// 跨平台可重现的伪随机数流封装。
// Portable deterministic PRNG wrapper ensuring identical sequences across standard libraries.
//
// Specify the conversion from mt19937_64 to avoid implementation-dependent
// distribution algorithms. Each solver owns a fresh stream.
class random_stream {
    std::mt19937_64 engine_;

public:
    // 使用 64 位种子初始化 mt19937_64 引擎。
    // Seeds the underlying std::mt19937_64 engine.
    explicit random_stream(std::uint64_t seed) : engine_(seed) {}
    // 生成均匀分布于 [0, 1) 的 53 位精度双精度随机数。
    // Generates a uniform double in [0, 1) with full 53-bit significand precision.
    double unit() { return static_cast<double>(engine_() >> 11) * 0x1p-53; }
    // 无模偏差地生成 [0, count) 内的均匀随机下标。
    // Generates an unbiased uniform integer index in [0, count).
    std::size_t index(std::size_t count) {
        if (count < 2) return 0;
        const auto n = static_cast<std::uint64_t>(count);
        const auto skip = (std::uint64_t{0} - n) % n;
        auto x = engine_();
        while (x < skip) x = engine_();
        return static_cast<std::size_t>(x % n);
    }
};

namespace detail {

// 校验通用优化选项 options 的基本合法性。
// Validates the common fields of options.
inline bool valid(const options& o) {
    return (o.direction == goal::minimize || o.direction == goal::maximize) &&
           o.max_evaluations && (!o.target || std::isfinite(*o.target));
}

// 判定 x 是否落在闭区间 [0, 1] 内（自动拒绝 NaN）。
// Checks whether x lies in [0, 1] (rejecting NaN).
inline bool probability(double x) { return x >= 0 && x <= 1; }
// 将单位超立方体内的标量裁剪至 [0, 1]。
// Clamps a normalized coordinate to [0, 1].
inline double clamp(double x) { return (std::max)(0.0, (std::min)(1.0, x)); }

// 将越界的试探坐标（如 [-2, 3]）通过镜像反射折叠回 [0, 1]。
// Reflects out-of-bounds trial coordinates (in [-2, 3]) back into [0, 1].
//
// Reflect a trial in [-2, 3] into the unit interval. Projection alone
// can collapse a population or simplex onto a face of the box.
inline double fold(double x) {
    x = std::abs(x);
    if (x > 2) x -= 2;
    return x <= 1 ? x : 2 - x;
}

// 无溢出地校验 rows × columns 大小的稠密表是否满足 o.max_cells 与容器上限。
// Overflow-safe check verifying a rows × columns dense table fits within o.max_cells and container
// max_size().
inline bool fits(std::size_t rows, std::size_t columns, const options& o) {
    return rows && columns && rows <= o.max_cells / columns &&
           rows <= std::vector<point>{}.max_size() && columns <= point{}.max_size();
}

// 校验并转换普通算术类型目标函数返回值为有限 double。
// Validates and converts a plain arithmetic objective score to a finite double.
template<class T>
result<double> score(T value) {
    static_assert(std::is_arithmetic_v<T>, "An objective must return a number or kaede::result<number>");
    const double x = static_cast<double>(value);
    if (!std::isfinite(x)) return errc::invalid_data;
    return x;
}

// 解包可能失败的目标函数返回值并透传错误码。
// Unwraps a fallible result<T> objective score, propagating errors verbatim.
template<class T>
result<double> score(const result<T>& value) {
    if (!value) return value.error();
    return score(*value);
}

// 全部单目标求解器的统一评估计数器、全局最优记录器与停止条件状态机。
// Centralized evaluation counter, incumbent tracker, and stopping controller shared by all
// single-objective solvers.
//
// Record every evaluated candidate, even a reflection awaiting expansion
// or a partial generation that cannot be committed before the budget ends.
template<class State>
class search {
    options opt_;
    std::optional<State> best_;
    double value_ = 0, first_ = 0;
    std::size_t calls_ = 0, improved_ = 0;
public:
    std::size_t iterations = 0;

    // 保存选项副本并初始化评估与停滞计数器。
    // Stores options and initializes evaluation/improvement counters to zero.
    explicit search(const options& o) : opt_(o) {}
    // 按配置方向 goal 严格比较得分 a 是否优于 b。
    // Strict comparison testing whether score a beats b under opt_.direction.
    bool better(double a, double b) const {
        return opt_.direction == goal::minimize ? a < b : a > b;
    }
    // 返回当前已记录的全局最优目标值。
    // Returns the best objective value observed so far.
    double best_value() const { return value_; }
    // 返回保存当前全局最优状态的只读 std::optional<State> 引用。
    // Returns a const reference to the optional incumbent state.
    const std::optional<State>& best() const { return best_; }

    // 调用目标函数、校验得分、递增评估计数并在更优时刷新全局最优解。
    // Invokes the objective, validates the score, increments counters, and updates the incumbent if
    // improved.
    template<class Objective>
    result<double> evaluate(const State& state, Objective& objective) {
        auto v = score(std::invoke(objective, state));
        if (!v) return v.error();
        if (!calls_) first_ = *v;
        ++calls_;
        if (!best_ || better(*v, value_)) {
            // 连续优化常会在连续多步刷新最优值，沿用等长向量的存储空间。
            // 自定义状态仍只要求可复制构造，不额外要求可赋值。
            if constexpr (std::is_same_v<State, point>) best_ = state;
            else best_.emplace(state);
            value_ = *v;
            improved_ = calls_;
        }
        return v;
    }
    // 按优先级检测全局停止条件并返回原因枚举（若未触发则返回 std::nullopt）。
    // Evaluates global stopping conditions in priority order.
    std::optional<stop_reason> stop() const {
        if (opt_.target && !better(*opt_.target, value_)) return stop_reason::target;
        if (calls_ >= opt_.max_evaluations) return stop_reason::budget;
        if (opt_.stall_evaluations && calls_ - improved_ >= opt_.stall_evaluations)
            return stop_reason::stalled;
        return std::nullopt;
    }
    // 判断当前搜索是否已满足任一全局停止条件。
    // Reports whether any global stopping condition has been met.
    bool done() const { return stop().has_value(); }
    // 移动构造并返回最终的 solution<State>。
    // Moves the incumbent and stats into the final solution<State>.
    solution<State> finish(stop_reason fallback = stop_reason::converged) {
        return {std::move(*best_), value_, first_, calls_, improved_, iterations,
                stop().value_or(fallback)};
    }
};

// 连续空间候选点及其得分的轻量二元组，供单纯形、DE、PSO、ABC 等算法复用。
// Lightweight (point, value) pair shared by simplex, DE, PSO, and ABC solvers.
struct member {
    point x;
    double value;
};

// 在 n 维单位超立方体 [0, 1)^n 中均匀采样一个点。
// Samples a uniform point in the n-dimensional unit hypercube [0, 1)^n.
inline point random_point(std::size_t n, random_stream& rng) {
    point x(n);
    for (double& v : x) v = rng.unit();
    return x;
}

// 将边界 b 中的 initial 值归一化到 [0, 1]（未提供时默认取中点 0.5）。
// Normalizes b.initial into [0, 1] (defaulting to midpoint 0.5).
//
// Algorithms operate on the free coordinates of a unit box. Normalize
// without subtracting opposite extremes when the full span overflows.
inline double normalized(const bound& b) {
    if (!b.initial) return 0.5;
    const double width = b.upper - b.lower;
    if (std::isfinite(width)) return clamp((*b.initial - b.lower) / width);
    return clamp((*b.initial * 0.5 - b.lower * 0.5) / (b.upper * 0.5 - b.lower * 0.5));
}

// 将归一化坐标 u ∈ [0, 1] 线性还原到原始区间 [b.lower, b.upper]。
// Maps a normalized coordinate u ∈ [0, 1] back to [b.lower, b.upper].
inline double interpolate(const bound& b, double u) {
    if (u <= 0) return b.lower;
    if (u >= 1) return b.upper;
    const double x = b.lower < 0 && b.upper > 0
        ? (1 - u) * b.lower + u * b.upper
        : b.lower + u * (b.upper - b.lower);
    return (std::max)(b.lower, (std::min)(b.upper, x));
}

// 有界无导数算法与梯度算法共用区间校验。上下限相等表示固定坐标。
// Derivative-free and gradient solvers share this bounds check. Equal lower and upper limits fix
// the coordinate.
inline bool valid_bound(const bound& b) {
    return std::isfinite(b.lower) && std::isfinite(b.upper) && b.lower <= b.upper &&
           (!b.initial || (std::isfinite(*b.initial) && *b.initial >= b.lower && *b.initial <= b.upper));
}

// 将任意盒约束域映射到自由坐标组成的单位超立方体 [0, 1]^d，并在评估前原地还原全维坐标。
// Maps an arbitrary box domain onto the unit hypercube over its free coordinates and expands points
// back in place.
//
// Keep the coordinate transform independent of each solver and objective.
// Reuse one full-size point for the duration of a synchronous search.
class unit_box {
    const box& domain_;
    std::vector<std::size_t> free_;
public:
    point start, x;

    // 绑定目标盒约束域引用。
    // Binds a reference to the target box domain.
    explicit unit_box(const box& domain) : domain_(domain) {}

    // 校验选项与所有维度边界，构建自由变量索引表 free_、归一化起点 start 与固定坐标预填向量 x。
    // Validates options and bounds, populating free_, normalized start, and pre-filled full vector
    // x.
    result<void> initialize(const options& o) {
        if (!valid(o) || domain_.empty()) return errc::invalid_argument;
        if (!fits(1, domain_.size(), o)) return errc::too_large;
        for (const auto& b : domain_) {
            if (!valid_bound(b)) return errc::invalid_argument;
            if (b.lower < b.upper) {
                free_.push_back(x.size());
                start.push_back(normalized(b));
            }
            x.push_back(b.lower);
        }
        return {};
    }

    // 将自由维度上的归一化向量 u 还原写入复用缓冲 x 并返回其常引用。
    // Expands normalized free coordinates u into the reused full-dimension buffer x.
    const point& expand(const point& u) {
        for (std::size_t j = 0; j < free_.size(); ++j) {
            const auto i = free_[j];
            const auto& b = domain_[i];
            x[i] = b.initial && u[j] == start[j] ? *b.initial : interpolate(b, u[j]);
        }
        return x;
    }
};

// 适配器函数对象，将单位空间点 u 展开为原坐标后透传给用户目标函数。
// Functor adapter expanding unit-box coordinates u before invoking the user objective.
template<class Objective>
struct mapped_score {
    unit_box& space;
    Objective& objective;

    decltype(auto) operator()(const point& u) const {
        return std::invoke(objective, space.expand(u));
    }
};

// 初始化 unit_box，若所有坐标均固定（space.start.empty()）则仅评估单点并立即返回 converged。否则将
// mapped_score 交给求解器执行并在结束后把 answer->best 展开回原始坐标。
// Initializes unit_box. If all coordinates are fixed (space.start.empty()), evaluates the single
// point and returns converged immediately. Otherwise delegates mapped_score to solver and expands
// answer->best back to original coordinates.
template<class Objective, class Solver>
result<solution<point>> bounded(const box& domain, Objective& objective,
                                const options& o, Solver solver) {
    unit_box space(domain);
    auto status = space.initialize(o);
    if (!status) return status.error();
    if (space.start.empty()) {
        search<point> run(o);
        auto v = run.evaluate(space.x, objective);
        if (!v) return v.error();
        return run.finish();
    }
    mapped_score<Objective> mapped{space, objective};
    auto answer = solver(std::as_const(space.start), mapped);
    if (!answer) return answer.error();
    space.expand(answer->best);
    answer->best = std::move(space.x);
    return answer;
}

} // namespace detail
} // namespace kaede::optimize
