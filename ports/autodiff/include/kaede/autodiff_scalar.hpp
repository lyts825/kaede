// autodiff_scalar.hpp 定义记录反向运算或传播前向切向量的求导标量。
// autodiff_scalar.hpp defines differentiable scalars that record reverse operations or propagate
// forward tangents.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <array>
#include <atomic>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <vector>

namespace kaede::autodiff {
namespace detail {

// 下标 0 表示常量。输入占用 1..n，运算节点跟在输入之后。
// 只记录局部偏导和父节点下标，扩容不影响已经返回的变量，也不需要为每条边单独分配内存。
using index = std::uint32_t;
// 反向磁带上的单个基本运算记录，保存最多两个父节点的 32 位下标与对应局部偏导。
// Single recorded elementary operation on the reverse tape storing up to two 32-bit parent slot
// indices and their local partial derivatives.
struct operation {
    index left, right;
    double dl, dr;
};

// 保存单次反向记录的操作列表、伴随量工作缓冲、输入规模、节点上限、当前编号基址与粘性错误码。
// Holds the operation list, adjoint scratch vector, input count, node limit, active ID base offset,
// and sticky error status for one reverse recording.
struct tape {
    std::vector<operation> ops;
    std::vector<double> adjoints;
    std::size_t inputs = 0, limit = 0;
    std::uint64_t base = 0;
    errc error = errc::ok;
};

// 每个反向记录占用独立的编号区间，跨线程或嵌套回调的同名槽位也不会互相混淆。
// 线程按块领取编号，只在本地余量不足时访问共享计数器。区间不对应实际内存分配。
// Each reverse recording claims a unique ID range so nested or concurrent callbacks cannot share an
// active slot by accident. Threads claim ranges in batches from a shared counter as needed. These
// IDs describe slots without reserving memory.
struct context {
    tape* current = nullptr;
    std::uint64_t next = 0, remaining = 0;

    // 为一次反向记录分配长度至少为 count 的全局唯一 64 位编号区间起点。
    // Allocates a globally unique starting 64-bit ID covering count slots for a reverse recording.
    std::uint64_t claim(std::size_t count) {
        static std::atomic<std::uint64_t> cursor{1};
        if (remaining < count) {
            remaining = std::uint64_t{1} << 32;
            next = cursor.fetch_add(remaining, std::memory_order_relaxed);
        }
        const auto base = next;
        next += count;
        remaining -= count;
        return base;
    }
};

inline thread_local context local;

// RAII 作用域守卫，绑定当前线程活动磁带并在作用域退出时自动恢复。
// RAII scope guard binding a tape to the current thread and restoring the previous tape on exit.
struct recording {
    tape* previous;

    // 保存外层活动磁带指针，将 local.current 指向 t 并为其申请独立编号区间基址 t.base。
    // Saves the previous thread-local tape, activates t, and claims a unique t.base ID range.
    explicit recording(tape& t) : previous(local.current) {
        local.current = &t;
        t.base = local.claim(t.limit);
    }
    // 清零当前磁带的 base 标志并恢复外层磁带指针 previous。
    // Clears the active tape's base sentinel and restores local.current = previous.
    ~recording() {
        local.current->base = 0;
        local.current = previous;
    }
    recording(const recording&) = delete;
    recording& operator=(const recording&) = delete;
};

// 变量只保存一个编号和一个 double。记录时把编号还原为 32 位局部下标。
// 0 表示普通常量，1 留给已经离开回调的非法运算。活动变量只在当前回调中有效。
// A variable stores an ID and a double. Recording maps the ID to a local 32-bit index. Zero is a
// constant, and one marks an operation outside its recording. Active variables belong to the
// current callback.
struct trace {
    std::uint64_t id = 0;

    // 判断该反向变量是否依赖任何活跃自变量（非纯常量）。
    // Reports whether this reverse-mode trace represents an active variable rather than a constant.
    bool active() const { return id != 0; }
    // 将全局 64 位编号 id 校验并还原为磁带 t 中的 32 位局部槽位下标。
    // Validates and converts the global 64-bit id to a 32-bit local slot index in tape t.
    index slot(tape& t) const {
        if (!id) return 0;
        const auto i = id - t.base;
        if (i == 0 || i > t.inputs + t.ops.size()) {
            t.error = errc::invalid_argument;
            return 0;
        }
        return static_cast<index>(i);
    }

    // 反向模式链式法则记录器：向当前线程活动磁带追加一条运算节点并返回其新编号。
    // Reverse-mode chain-rule hook: appends one operation node to the active tape and returns its
    // newly assigned trace ID.
    static trace chain(trace a, double da, trace b, double db) {
        if (!a.id && !b.id) return {};
        auto* t = local.current;
        if (!t) return {1};
        const auto left = a.slot(*t), right = b.slot(*t);
        if (t->error != errc::ok) return {};
        if (t->ops.size() >= t->limit - t->inputs) {
            t->error = errc::too_large;
            return {};
        }
        // 一元运算和含常量的二元运算只需反传一条边。
        if (left) t->ops.push_back({left, right, da, db});
        else t->ops.push_back({right, 0, db, 0});
        return {t->base + t->inputs + t->ops.size()};
    }
};

// 固定维数的前向模式直接传播各方向的切向量。active 单独区分常量与当前恰好为零的导数，
// 例如负底数的常量整数次幂不用计算关于指数的偏导。
// Forward mode propagates a fixed set of tangent directions. The active flag distinguishes
// constants from variables with a zero derivative. For example, a constant integral power of a
// negative base needs no exponent derivative.
template<std::size_t N>
struct tangent {
    std::array<double, N> values{};
    bool variable = false;

    // 报告该前向变量是否为活跃变量（非纯常量）。
    // Returns whether this forward-mode tangent belongs to an active variable rather than a
    // constant.
    bool active() const { return variable; }
    // 前向模式链式法则合并器：按线性组合计算输出切向量。
    // Forward-mode chain-rule combiner computing the linear combination of input tangents.
    static tangent chain(const tangent& a, double da, const tangent& b, double db) {
        tangent out;
        out.variable = a.variable || b.variable;
        for (std::size_t i = 0; i < N; ++i)
            out.values[i] = (a.variable ? da * a.values[i] : 0.0) +
                            (b.variable ? db * b.values[i] : 0.0);
        return out;
    }
};

struct access;
} // namespace detail

// 常数可以参与混合运算。刻意不提供到 double 的隐式转换，防止赋值或调用外部函数时丢失导数。
// 需要查看原值时显式调用 value()，分支比较也只比较原值。
// Constants can participate in mixed arithmetic. Call value() explicitly to read the numeric part
// without derivative information. Comparisons use only that numeric part.
template<class D>
class scalar {
    double value_ = 0;
    D data_{};
    friend struct detail::access;

    // 使用指定原值与微分载荷构造活跃标量，仅允许内部友元 detail::access::make 调用。
    // Private constructor pairing a primal value with a differentiation payload, accessible only
    // via detail::access::make.
    scalar(double value, const D& data) : value_(value), data_(data) {}

public:
    scalar() = default;
    // 将普通 double 常量隐式转换为非活跃 scalar<D>（默认空载荷）。
    // Implicitly converts a plain double constant into an inactive scalar<D> (default-initialized
    // payload).
    scalar(double value) : value_(value) {}
    // 显式提取标量的当前数值 value_。
    // Explicitly extracts the underlying primal numeric value value_.
    double value() const { return value_; }

    friend scalar operator+(const scalar& a) { return a; }
    friend scalar operator-(const scalar& a) {
        return {-a.value_, D::chain(a.data_, -1, {}, 0)};
    }
    friend scalar operator+(const scalar& a, const scalar& b) {
        return {a.value_ + b.value_, D::chain(a.data_, 1, b.data_, 1)};
    }
    friend scalar operator-(const scalar& a, const scalar& b) {
        return {a.value_ - b.value_, D::chain(a.data_, 1, b.data_, -1)};
    }
    friend scalar operator*(const scalar& a, const scalar& b) {
        return {a.value_ * b.value_, D::chain(a.data_, b.value_, b.data_, a.value_)};
    }
    friend scalar operator/(const scalar& a, const scalar& b) {
        const double q = a.value_ / b.value_;
        // 用商再除一次，避免先把极大或极小的分母平方。
        return {q, D::chain(a.data_, 1 / b.value_, b.data_, -q / b.value_)};
    }

    scalar& operator+=(const scalar& b) { return *this = *this + b; }
    scalar& operator-=(const scalar& b) { return *this = *this - b; }
    scalar& operator*=(const scalar& b) { return *this = *this * b; }
    scalar& operator/=(const scalar& b) { return *this = *this / b; }

    friend bool operator==(const scalar& a, const scalar& b) { return a.value_ == b.value_; }
    friend bool operator!=(const scalar& a, const scalar& b) { return a.value_ != b.value_; }
    friend bool operator<(const scalar& a, const scalar& b) { return a.value_ < b.value_; }
    friend bool operator>(const scalar& a, const scalar& b) { return a.value_ > b.value_; }
    friend bool operator<=(const scalar& a, const scalar& b) { return a.value_ <= b.value_; }
    friend bool operator>=(const scalar& a, const scalar& b) { return a.value_ >= b.value_; }
};

// 反向模式变量别名。
// Reverse-mode scalar alias.
using var = scalar<detail::trace>;
// 固定维数前向模式变量别名。
// Fixed-width forward-mode scalar alias.
template<std::size_t N>
using dual = scalar<detail::tangent<N>>;

namespace detail {
// 内部友元桥接结构，向库内部函数受控开放 scalar<D> 的私有载荷读写。
// Internal friend bridge granting controlled read/write access to scalar<D>'s private payload.
struct access {
    // 读取 scalar<D> 的私有微分载荷 x.data_ 只读引用。
    // Returns a const reference to scalar<D>'s private payload x.data_.
    template<class D>
    static const D& data(const scalar<D>& x) { return x.data_; }
    // 调用 scalar<D> 的私有构造函数封装原值与微分载荷。
    // Constructs a scalar<D> from a primal value and payload via its private constructor.
    template<class D>
    static scalar<D> make(double value, const D& data) { return {value, data}; }
};
} // namespace detail

// 提取数值用于分支或外部函数。返回值不再携带导数，不能用它替换目标中的活动变量。
// Reads the numeric part for branching or external code. Keep the active scalar in the objective to
// preserve its derivative.
inline double value(double x) { return x; }
// 提取 scalar<D> 的数值（返回值不携带导数，不得替换活动变量参与计算）。
// Extracts the primal double from a scalar<D> (strips derivatives. Must not replace active
// variables in the expression graph).
template<class D> double value(const scalar<D>& x) { return x.value(); }

// 原子运算的扩展入口。调用方提供原函数值和对各个直接参数的偏导。
// 两种模式共用同一条链式法则，变量重复出现时两条边都要累加。
// Custom elementary operations supply the output value and one local partial per direct argument.
// Both modes apply the same chain rule, including both contributions from a repeated argument.
inline double unary(double, double output, double) { return output; }
// 自定义二元原子运算扩展入口的 double 直通重载。
// Plain-double pass-through overload for the custom binary atomic operation hook.
inline double binary(double, double, double output, double, double) { return output; }

// 一元原子运算扩展入口，向当前微分模式注册原值与局部导数 dx。
// Custom unary atomic operation hook attaching a primal value and local derivative dx to the active
// AD mode.
template<class D>
scalar<D> unary(const scalar<D>& x, double value, double dx) {
    return detail::access::make(value, D::chain(detail::access::data(x), dx, {}, 0));
}

// 二元原子运算扩展入口，向当前微分模式注册原值与局部偏导 dx、dy。
// Custom binary atomic operation hook attaching a primal value and local partials dx, dy to the
// active AD mode.
template<class D>
scalar<D> binary(const scalar<D>& x, const scalar<D>& y, double value, double dx, double dy) {
    return detail::access::make(value, D::chain(detail::access::data(x), dx, detail::access::data(y), dy));
}

} // namespace kaede::autodiff
