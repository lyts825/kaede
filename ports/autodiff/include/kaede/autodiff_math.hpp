// autodiff_math.hpp 为求导标量提供初等和特殊数学函数的重载。
// autodiff_math.hpp provides elementary and special math overloads for differentiable scalars.

#pragma once

#include <kaede/autodiff_scalar.hpp>

namespace kaede::autodiff {

// 同一个泛型目标可接受 double、var 或 dual。回调中也可以使用
// using std::sin; sin(x) 这样的写法，让参数类型选择对应重载。
using std::abs;
using std::acos;
using std::acosh;
using std::asin;
using std::asinh;
using std::atan;
using std::atan2;
using std::atanh;
using std::cbrt;
using std::cos;
using std::cosh;
using std::erf;
using std::erfc;
using std::exp;
using std::exp2;
using std::expm1;
using std::fabs;
using std::hypot;
using std::log;
using std::log10;
using std::log1p;
using std::log2;
using std::pow;
using std::sin;
using std::sinh;
using std::sqrt;
using std::tan;
using std::tanh;

// 每个函数只产生一个运算节点。能由原函数值直接得到的导数无需再次调用数学库。
// 自然指数函数 e^x 及其自动微分。
// Differentiable natural exponential e^x.
template<class D> scalar<D> exp(const scalar<D>& x) {
    const double y = std::exp(x.value());
    return unary(x, y, y);
}

// 以 2 为底的指数函数 2^x。
// Differentiable base-2 exponential 2^x.
template<class D> scalar<D> exp2(const scalar<D>& x) {
    const double y = std::exp2(x.value());
    return unary(x, y, y * 0.69314718055994530942);
}

// 计算 exp(x) - 1，在 x 接近零时使用 expm1 避免相消。
// Uses expm1 to compute exp(x) - 1 without cancellation near zero.
template<class D> scalar<D> expm1(const scalar<D>& x) {
    return unary(x, std::expm1(x.value()), std::exp(x.value()));
}

// 自然对数函数 ln x。
// Differentiable natural logarithm ln x.
template<class D> scalar<D> log(const scalar<D>& x) {
    return unary(x, std::log(x.value()), 1 / x.value());
}

// 以 2 为底的对数 log_2 x。
// Differentiable base-2 logarithm log_2 x.
template<class D> scalar<D> log2(const scalar<D>& x) {
    return unary(x, std::log2(x.value()), 1.44269504088896340736 / x.value());
}

// 常用对数 log_10 x。
// Differentiable base-10 logarithm log_10 x.
template<class D> scalar<D> log10(const scalar<D>& x) {
    return unary(x, std::log10(x.value()), 0.43429448190325182765 / x.value());
}

// 计算 log(1 + x)，在 x 接近零时保留小量的精度。
// Uses log1p to preserve accuracy when x is close to zero.
template<class D> scalar<D> log1p(const scalar<D>& x) {
    return unary(x, std::log1p(x.value()), 1 / (1 + x.value()));
}

// 平方根函数 sqrt(x)。
// Differentiable square root sqrt(x).
template<class D> scalar<D> sqrt(const scalar<D>& x) {
    const double y = std::sqrt(x.value());
    return unary(x, y, 0.5 / y);
}

// 立方根函数 cbrt(x)。
// Differentiable cube root cbrt(x).
template<class D> scalar<D> cbrt(const scalar<D>& x) {
    const double y = std::cbrt(x.value());
    return unary(x, y, (1.0 / 3) / (y * y));
}

// 正弦函数 sin x。
// Differentiable sine sin x.
template<class D> scalar<D> sin(const scalar<D>& x) {
    return unary(x, std::sin(x.value()), std::cos(x.value()));
}

// 余弦函数 cos x。
// Differentiable cosine cos x.
template<class D> scalar<D> cos(const scalar<D>& x) {
    return unary(x, std::cos(x.value()), -std::sin(x.value()));
}

// 正切函数 tan x。
// Differentiable tangent tan x.
template<class D> scalar<D> tan(const scalar<D>& x) {
    const double y = std::tan(x.value());
    return unary(x, y, 1 + y * y);
}

// 反正弦函数 arcsin x。
// Differentiable inverse sine arcsin x.
template<class D> scalar<D> asin(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::asin(v), 1 / std::sqrt((1 - v) * (1 + v)));
}

// 反余弦函数 arccos x。
// Differentiable inverse cosine arccos x.
template<class D> scalar<D> acos(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::acos(v), -1 / std::sqrt((1 - v) * (1 + v)));
}

// 反正切函数 arctan x。
// Differentiable inverse tangent arctan x.
template<class D> scalar<D> atan(const scalar<D>& x) {
    const double v = x.value();
    const double r = std::hypot(1.0, v);
    return unary(x, std::atan(v), (1 / r) / r);
}

// 双曲正弦 sinh x。
// Differentiable hyperbolic sine sinh x.
template<class D> scalar<D> sinh(const scalar<D>& x) {
    return unary(x, std::sinh(x.value()), std::cosh(x.value()));
}

// 双曲余弦 cosh x。
// Differentiable hyperbolic cosine cosh x.
template<class D> scalar<D> cosh(const scalar<D>& x) {
    return unary(x, std::cosh(x.value()), std::sinh(x.value()));
}

// 双曲正切 tanh x。
// Differentiable hyperbolic tangent tanh x.
template<class D> scalar<D> tanh(const scalar<D>& x) {
    // 大输入下 tanh 已舍入成 ±1 时，导数仍可能可以表示。
    const double t = std::exp(-2 * std::abs(x.value()));
    return unary(x, std::tanh(x.value()), 4 * t / ((1 + t) * (1 + t)));
}

// 反双曲正弦 arsinh x。
// Differentiable inverse hyperbolic sine arsinh x.
template<class D> scalar<D> asinh(const scalar<D>& x) {
    return unary(x, std::asinh(x.value()), 1 / std::hypot(1.0, x.value()));
}

// 反双曲余弦 arcosh x。
// Differentiable inverse hyperbolic cosine arcosh x.
template<class D> scalar<D> acosh(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::acosh(v), (1 / std::sqrt(v - 1)) / std::sqrt(v + 1));
}

// 反双曲正切 artanh x。
// Differentiable inverse hyperbolic tangent artanh x.
template<class D> scalar<D> atanh(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::atanh(v), 1 / ((1 - v) * (1 + v)));
}

// 高斯误差函数 erf(x)。
// Differentiable Gauss error function erf(x).
template<class D> scalar<D> erf(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::erf(v), 1.12837916709551257390 * std::exp(-v * v));
}

// 互补误差函数 erfc(x)。
// Differentiable complementary error function erfc(x).
template<class D> scalar<D> erfc(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::erfc(v), -1.12837916709551257390 * std::exp(-v * v));
}

// 绝对值在零点采用子梯度 0。其他分段函数按实际执行的分支求导。
// Use subgradient zero for abs at the origin. Other piecewise functions follow the branch that ran.
template<class D> scalar<D> abs(const scalar<D>& x) {
    const double v = x.value();
    return unary(x, std::abs(v), v > 0 ? 1 : (v < 0 ? -1 : 0));
}

// 浮点绝对值重载，直接委托给 abs(x)。
// Floating-point absolute value alias delegating to abs(x).
template<class D> scalar<D> fabs(const scalar<D>& x) { return abs(x); }

// 按底数和指数各自的活动状态计算幂的偏导。
// Computes the partial derivatives of a power for the active base and exponent.
template<class D> scalar<D> pow(const scalar<D>& x, const scalar<D>& y) {
    const double a = x.value(), b = y.value();
    const double v = std::pow(a, b);
    // 单独处理常量指数 0 和 1，避免在原点计算 0 * pow(0, -1)。
    double dx = 0, dy = 0;
    if (detail::access::data(x).active() && b != 0)
        dx = b == 1 ? 1 : b * std::pow(a, b - 1);
    if (detail::access::data(y).active())
        dy = a == 0 && b > 0 ? 0 : v * std::log(a);
    return binary(x, y, v, dx, dy);
}

// 活跃底数与常量指数的混合幂运算。
// Mixed-mode power with active base and constant exponent.
template<class D> scalar<D> pow(const scalar<D>& x, double y) { return pow(x, scalar<D>(y)); }
// 常量底数与活跃指数的混合幂运算。
// Mixed-mode power with constant base and active exponent.
template<class D> scalar<D> pow(double x, const scalar<D>& y) { return pow(scalar<D>(x), y); }

// 用 hypot 计算二维欧几里得范数，避免先对坐标平方。
// Uses hypot to compute the Euclidean norm without squaring the coordinates first.
template<class D> scalar<D> hypot(const scalar<D>& x, const scalar<D>& y) {
    const double r = std::hypot(x.value(), y.value());
    return binary(x, y, r, x.value() / r, y.value() / r);
}

// 含常量右参数的 hypot 混合重载。
// Mixed-mode hypot with constant y.
template<class D> scalar<D> hypot(const scalar<D>& x, double y) { return hypot(x, scalar<D>(y)); }
// 含常量左参数的 hypot 混合重载。
// Mixed-mode hypot with constant x.
template<class D> scalar<D> hypot(double x, const scalar<D>& y) { return hypot(scalar<D>(x), y); }

// 按 atan2(y, x) 的参数顺序传播两个坐标的偏导。
// Propagates both coordinate derivatives in atan2(y, x) argument order.
template<class D> scalar<D> atan2(const scalar<D>& y, const scalar<D>& x) {
    // 局部偏导的分母是 x² + y²。先缩放，避免大坐标平方溢出或小坐标下溢。
    const double s = (std::max)(std::abs(x.value()), std::abs(y.value()));
    const double a = x.value() / s, b = y.value() / s;
    const double d = a * a + b * b;
    return binary(y, x, std::atan2(y.value(), x.value()), a / d / s, -b / d / s);
}

// 活跃 y 与常量 x 的 atan2 混合重载。
// Mixed-mode atan2 with constant x.
template<class D> scalar<D> atan2(const scalar<D>& y, double x) { return atan2(y, scalar<D>(x)); }
// 常量 y 与活跃 x 的 atan2 混合重载。
// Mixed-mode atan2 with constant y.
template<class D> scalar<D> atan2(double y, const scalar<D>& x) { return atan2(scalar<D>(y), x); }

} // namespace kaede::autodiff
