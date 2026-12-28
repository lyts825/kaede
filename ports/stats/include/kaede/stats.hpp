// stats.hpp 计算可合并的在线统计量、分位数、移动平均和线性回归。
// stats.hpp computes mergeable online statistics, quantiles, moving averages, and linear
// regressions.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <utility>
#include <vector>

namespace kaede::stats {

// 方差与标准差自由度模式：总体（n）或样本（n-1）。
// Variance estimator mode (population n vs sample n-1).
enum class variance_type { population, sample };

// 可并行归并的 Welford 在线一/二阶矩与极值累加器。
// Mergeable Welford online moments tracker shifted to first observation.
//
// Welford's online update, centered at the first observation. Keep the sum
// of squared deviations, so independently collected batches can be merged.
class moments {
    std::uint64_t count_ = 0;
    double origin_ = 0, offset_ = 0, m2_ = 0;
    double min_ = 0, max_ = 0;

public:
    std::uint64_t count() const noexcept { return count_; }
    bool empty() const noexcept { return !count_; }

    // 加入单个有限浮点样本。
    // Updates online moments with one finite sample x.
    result<void> add(double x) {
        if (!std::isfinite(x)) return errc::invalid_argument;
        if (count_ == (std::numeric_limits<std::uint64_t>::max)()) return errc::too_large;
        if (empty()) {
            min_ = max_ = origin_ = x;
            count_ = 1;
            return {};
        }
        const double centered = x - origin_;
        const double delta = centered - offset_;
        const double next = offset_ + delta / static_cast<double>(count_ + 1);
        const double m2 = m2_ + delta * (centered - next);
        if (!std::isfinite(next) || !std::isfinite(m2)) return errc::too_large;
        offset_ = next;
        m2_ = m2;
        min_ = (std::min)(min_, x);
        max_ = (std::max)(max_, x);
        ++count_;
        return {};
    }

    // 将另一批次独立采集的 moments 合并进当前对象。
    // Merges an independently accumulated moments summary.
    result<void> merge(const moments& other) {
        if (other.empty()) return {};
        if (empty()) {
            *this = other;
            return {};
        }
        if (other.count_ > (std::numeric_limits<std::uint64_t>::max)() - count_)
            return errc::too_large;
        const auto total = count_ + other.count_;
        const double ratio = static_cast<double>(other.count_) / static_cast<double>(total);
        const double delta = (other.origin_ - origin_) + (other.offset_ - offset_);
        const double next = offset_ + delta * ratio;
        const double m2 = m2_ + other.m2_ + delta * (delta * ratio) * static_cast<double>(count_);
        if (!std::isfinite(next) || !std::isfinite(m2)) return errc::too_large;
        offset_ = next;
        m2_ = m2;
        min_ = (std::min)(min_, other.min_);
        max_ = (std::max)(max_, other.max_);
        count_ = total;
        return {};
    }

    // 读取样本最小值。
    // Returns minimum observed value.
    result<double> minimum() const {
        if (empty()) return errc::not_found;
        return min_;
    }
    // 读取样本最大值。
    // Returns maximum observed value.
    result<double> maximum() const {
        if (empty()) return errc::not_found;
        return max_;
    }
    // 读取样本均值（origin_ + offset_）。
    // Returns sample mean origin_ + offset_.
    result<double> mean() const {
        if (empty()) return errc::not_found;
        return origin_ + offset_;
    }
    // 读取总体或样本方差。
    // Returns population (m2_/n) or sample (m2_/(n-1)) variance.
    result<double> variance(variance_type type = variance_type::population) const {
        const auto correction = type == variance_type::sample ? 1u : 0u;
        if (count_ <= correction) return errc::not_found;
        return m2_ / static_cast<double>(count_ - correction);
    }
    // 读取总体或样本标准差。
    // Returns square root of variance(type).
    result<double> standard_deviation(variance_type type = variance_type::population) const {
        auto v = variance(type);
        if (!v) return v.error();
        return std::sqrt(*v);
    }
};

// 对整个向量执行一次 moments 汇总。
// Summarizes all elements of data into a moments object.
inline result<moments> summarize(const std::vector<double>& data) {
    moments out;
    for (auto x : data) {
        auto status = out.add(x);
        if (!status) return status.error();
    }
    return out;
}

// 计算分位数 p ∈ [0, 1]（零基准秩 p*(n-1) 处线性插值）。
// Computes linearly interpolated quantile at zero-based rank p * (n - 1).
//
// Linear interpolation at the zero-based rank p * (n - 1).
inline result<double> quantile(std::vector<double> data, double p) {
    if (!std::isfinite(p) || p < 0 || p > 1) return errc::invalid_argument;
    if (data.empty()) return errc::not_found;
    for (auto x : data)
        if (!std::isfinite(x)) return errc::invalid_argument;
    const double rank = p * static_cast<double>(data.size() - 1);
    const auto i = (std::min)(static_cast<std::size_t>(rank), data.size() - 1);
    auto it = data.begin() + i;
    std::nth_element(data.begin(), it, data.end());
    const double a = *it, fraction = rank - static_cast<double>(i);
    if (i + 1 == data.size() || !fraction) return a;
    const double b = *(std::min_element)(it + 1, data.end());
    if (a < 0 && b > 0) return (1 - fraction) * a + fraction * b;
    return a + (b - a) * fraction;
}

// 计算样本中位数。
// Computes median via quantile(data, 0.5).
inline result<double> median(std::vector<double> data) {
    return quantile(std::move(data), 0.5);
}

// 定宽滑动窗口均值，采用 Neumaier 补偿求和防止滑出大值时的精度灾难，O(n)。非法宽度或非有限返
// invalid_argument，溢出返 too_large。
// Neumaier-compensated sliding-window moving average. Invalid width or non-finite returns
// invalid_argument, overflow returns too_large. O(n).
inline result<std::vector<double>> moving_average(const std::vector<double>& data,
                                                   std::size_t width) {
    if (!width || width > data.size()) return errc::invalid_argument;
    const auto scale = static_cast<double>(width);
    std::vector<double> out;
    out.reserve(data.size() - width + 1);
    // Compensated summation of scaled terms during both insertion and removal.
    double sum = 0, correction = 0;
    auto add = [&](double term) {
        const double next = sum + term;
        if (std::abs(sum) >= std::abs(term)) correction += (sum - next) + term;
        else correction += (term - next) + sum;
        sum = next;
    };
    for (std::size_t i = 0; i < data.size(); ++i) {
        if (!std::isfinite(data[i])) return errc::invalid_argument;
        if (i >= width) add(-data[i - width] / scale);
        add(data[i] / scale);
        if (i + 1 < width) continue;
        const double average = sum + correction;
        if (!std::isfinite(average)) return errc::too_large;
        out.push_back(average);
    }
    return out;
}

// 一元线性回归模型：slope 与 intercept。
// Fitted linear model y = slope * x + intercept.
struct line {
    double slope, intercept;

    // 使用融合乘加 std::fma 预测给定 x 的 y 值。
    // Evaluates std::fma(slope, x, intercept).
    result<double> predict(double x) const {
        if (!std::isfinite(x)) return errc::invalid_argument;
        const double value = std::fma(slope, x, intercept);
        if (!std::isfinite(value)) return errc::too_large;
        return value;
    }
};

// 最小二乘拟合直线 y = a·x + b。
// Fits ordinary least-squares line using centered online Welford covariance.
inline result<line> fit_line(const std::vector<double>& x, const std::vector<double>& y) {
    if (x.size() != y.size() || x.size() < 2) return errc::invalid_argument;
    double mx = 0, my = 0, xx = 0, xy = 0;
    for (std::size_t i = 0; i < x.size(); ++i) {
        if (!std::isfinite(x[i]) || !std::isfinite(y[i])) return errc::invalid_argument;
        const double u = x[i] - x.front(), v = y[i] - y.front();
        const double dx = u - mx, n = static_cast<double>(i + 1);
        mx += dx / n;
        my += (v - my) / n;
        xx += dx * (u - mx);
        xy += dx * (v - my);
    }
    if (!std::isfinite(xx) || !std::isfinite(xy)) return errc::too_large;
    if (xx <= 0) return errc::invalid_data;
    const auto slope = xy / xx;
    const auto intercept = std::fma(-slope, x.front(), y.front()) + std::fma(-slope, mx, my);
    if (!std::isfinite(slope) || !std::isfinite(intercept)) return errc::too_large;
    return line{slope, intercept};
}

} // namespace kaede::stats
