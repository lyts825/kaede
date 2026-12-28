// optimize_cma.hpp 实现基于协方差矩阵自适应的有界连续优化。
// optimize_cma.hpp implements covariance matrix adaptation for bounded continuous optimization.

#pragma once

#include <kaede/optimize_sampling.hpp>

namespace kaede::optimize {

// CMA-ES（协方差矩阵自适应演化策略）配置选项。
// Configuration options for CMA-ES (Covariance Matrix Adaptation Evolution Strategy).
struct cma_options : options {
    std::size_t population = 0;  // Automatic: 4 + floor(3 log(d)).
    double sigma = 0.3;          // Initial standard deviation in the unit box.
    double tolerance = 1e-10;    // Stop when even the longest axis is this short.
};

namespace detail {

using dense_table = std::vector<point>;

// 构造 n × n 单位矩阵（std::vector<point>）。
// Allocates an n × n identity matrix stored as dense_table (std::vector<point>).
inline dense_table identity_matrix(std::size_t n) {
    dense_table a(n, point(n));
    for (std::size_t i = 0; i < n; ++i) a[i][i] = 1;
    return a;
}

// 保存协方差矩阵的特征向量和各轴缩放量。
// Stores the covariance eigenvectors and the scale along each axis.
//
// C = B diag(scale^2) B^T. Columns of axes hold the eigenvectors.
// Only small dense covariance matrices are intended here.
struct covariance_frame {
    dense_table axes;
    point scale;
    double longest = 1;

    // 以单位阵和全 1 轴长初始化 n 维协方差正交帧。
    // Initializes an isotropic n-dimensional covariance frame (B = I, scale = 1).
    explicit covariance_frame(std::size_t n) : axes(identity_matrix(n)), scale(n, 1) {}

    // 对新协方差矩阵 a 执行循环 Jacobi 特征分解并刷新 axes、scale 与 longest。
    // Runs cyclic Jacobi eigendecomposition on covariance matrix a to refresh axes, scale, and
    // longest.
    result<void> update(dense_table a) {
        const auto n = a.size();
        axes = identity_matrix(n);
        double largest = 0;
        for (std::size_t i = 0; i < n; ++i)
            largest = (std::max)(largest, a[i][i]);
        if (!(largest > 0) || !std::isfinite(largest)) return errc::too_large;

        // Cyclic Jacobi rotations work also for repeated eigenvalues.
        const double threshold = largest * std::numeric_limits<double>::epsilon();
        for (unsigned sweep = 0; sweep < 50; ++sweep) {
            bool changed = false;
            for (std::size_t i = 0; i < n; ++i) {
                for (std::size_t j = i + 1; j < n; ++j) {
                    const double off = a[i][j];
                    if (std::abs(off) <= threshold) continue;
                    changed = true;
                    const double tau = (a[j][j] - a[i][i]) / (2 * off);
                    const double t = std::copysign(1.0, tau) / (std::abs(tau) + std::hypot(1.0, tau));
                    const double c = 1 / std::sqrt(1 + t * t), s = c * t;
                    a[i][i] -= t * off;
                    a[j][j] += t * off;
                    a[i][j] = a[j][i] = 0;
                    auto rotate = [c, s](double& x, double& y) {
                        const double next = c * x - s * y;
                        y = s * x + c * y;
                        x = next;
                    };
                    for (std::size_t k = 0; k < n; ++k) {
                        rotate(axes[k][i], axes[k][j]);
                        if (k == i || k == j) continue;
                        rotate(a[k][i], a[k][j]);
                        a[i][k] = a[k][i];
                        a[j][k] = a[k][j];
                    }
                }
            }
            if (!changed) break;
            if (sweep == 49) return errc::invalid_data;
        }
        longest = 0;
        for (std::size_t i = 0; i < n; ++i) {
            if (!std::isfinite(a[i][i])) return errc::too_large;
            // Keep roundoff in a nearly singular axis out of the inverse.
            scale[i] = std::sqrt((std::max)(a[i][i], largest * 1e-14));
            longest = (std::max)(longest, scale[i]);
        }
        return {};
    }

    // 计算矩阵向量积 B v（将特征坐标系向量映射回搜索空间）。
    // Applies the orthogonal transform y = B v from eigenbasis to search space.
    point transform(const point& v) const {
        point y(v.size());
        for (std::size_t i = 0; i < v.size(); ++i)
            for (std::size_t j = 0; j < v.size(); ++j) y[i] += axes[i][j] * v[j];
        return y;
    }

    // 将向量变换为白化坐标，供累积步长更新使用。
    // Whitens a vector for cumulative step-size adaptation.
    point whiten(const point& v) const {
        point local(v.size());
        for (std::size_t i = 0; i < v.size(); ++i) {
            for (std::size_t j = 0; j < v.size(); ++j) local[i] += axes[j][i] * v[j];
            local[i] /= scale[i];
        }
        return transform(local);
    }
};

// 封装 CMA-ES 多元正态分布状态、正权重重组系数与进化路径（遵循 N. Hansen 教程附录 A）。
// Encapsulates CMA-ES distribution mean, covariance, step size, evolution paths, and positive
// recombination weights (Hansen Tutorial Appendix A).
//
// Positive recombination weights and cumulative step-size adaptation.
// N. Hansen, The CMA Evolution Strategy: A Tutorial, Appendix A.
class cma_distribution {
    point mean_, weights_, path_sigma_, path_cov_;
    dense_table covariance_;
    covariance_frame frame_;
    normal_source normal_;
    double sigma_, effective_, cs_, damping_, cc_, c1_, cmu_, expected_norm_;

public:
    // 用起点和初始步长初始化分布，预先计算重组权重和学习率。
    // Initializes the distribution from the start point and step size and precomputes recombination
    // weights and learning rates.
    cma_distribution(const point& start, std::size_t population, double sigma)
        : mean_(start), weights_(population / 2), path_sigma_(start.size()), path_cov_(start.size()),
          covariance_(identity_matrix(start.size())), frame_(start.size()), sigma_(sigma) {
        const auto n = static_cast<double>(start.size());
        double sum = 0, squares = 0;
        for (std::size_t i = 0; i < weights_.size(); ++i) {
            weights_[i] = std::log((population + 1.0) / (2 * (i + 1)));
            sum += weights_[i];
            squares += weights_[i] * weights_[i];
        }
        for (auto& w : weights_) w /= sum;
        effective_ = sum * sum / squares;
        cs_ = (effective_ + 2) / (n + effective_ + 5);
        damping_ = 1 + cs_ + 2 * (std::max)(0.0, std::sqrt((effective_ - 1) / (n + 1)) - 1);
        cc_ = (4 + effective_ / n) / (n + 4 + 2 * effective_ / n);
        c1_ = 2 / ((n + 1.3) * (n + 1.3) + effective_);
        cmu_ = (std::min)(1 - c1_, 2 * (effective_ + 1 / effective_ - 1.75) /
                                       ((n + 2) * (n + 2) + effective_));
        expected_norm_ = std::sqrt(n) * (1 - 1 / (4 * n) + 1 / (21 * n * n));
    }

    // 判断当前采样椭球最长主轴 sigma_ * frame_.longest 是否已收缩至收敛容差以下。
    // Tests whether the longest distribution semi-axis sigma_ * frame_.longest has shrunk to
    // tolerance.
    bool compact(double tolerance) const {
        return sigma_ * frame_.longest <= (std::max)(tolerance, std::numeric_limits<double>::epsilon());
    }

    // 在旋转并缩放后的高斯分布中采样，再将坐标裁剪到单位盒。
    // Samples from the rotated, scaled Gaussian distribution and clamps the point to the unit box.
    point sample(random_stream& rng) {
        point z(mean_.size());
        for (std::size_t i = 0; i < z.size(); ++i) z[i] = frame_.scale[i] * normal_(rng);
        auto x = frame_.transform(z);
        // Projection permits exact boundary optima. The covariance update
        // below uses the displacement of this feasible point.
        for (std::size_t i = 0; i < x.size(); ++i)
            x[i] = clamp(mean_[i] + sigma_ * x[i]);
        return x;
    }

    // 用表现最好的半数样本更新均值、进化路径、协方差和全局步长。
    // Updates the mean, evolution paths, covariance, and global step size from the best half of the
    // population.
    result<void> learn(std::vector<individual<point>>& group, const permutation& order, std::size_t round) {
        const auto n = mean_.size();
        // Use the actual displacement after boundary repair. The selected
        // population can be reused as scratch storage after ranking.
        point displacement(n);
        for (std::size_t k = 0; k < weights_.size(); ++k) {
            point& v = group[order[k]].genes;
            for (std::size_t i = 0; i < n; ++i) {
                v[i] = (v[i] - mean_[i]) / sigma_;
                displacement[i] += weights_[k] * v[i];
            }
        }
        const auto step = frame_.whiten(displacement);
        double norm = 0;
        const double gain = std::sqrt(cs_ * (2 - cs_) * effective_);
        for (std::size_t i = 0; i < n; ++i) {
            mean_[i] = clamp(mean_[i] + sigma_ * displacement[i]);
            path_sigma_[i] = (1 - cs_) * path_sigma_[i] + gain * step[i];
            norm = std::hypot(norm, path_sigma_[i]);
        }
        const double correction = std::sqrt(1 - std::pow(1 - cs_, 2.0 * round));
        const bool active = norm < correction * (1.4 + 2.0 / (n + 1)) * expected_norm_;
        const double factor = active ? std::sqrt(cc_ * (2 - cc_) * effective_) : 0;
        for (std::size_t i = 0; i < n; ++i)
            path_cov_[i] = (1 - cc_) * path_cov_[i] + factor * displacement[i];

        const double decay = 1 - c1_ - cmu_ + (active ? 0 : c1_ * cc_ * (2 - cc_));
        for (std::size_t i = 0; i < n; ++i) {
            for (std::size_t j = 0; j <= i; ++j) {
                double value = decay * covariance_[i][j] + c1_ * path_cov_[i] * path_cov_[j];
                for (std::size_t k = 0; k < weights_.size(); ++k) {
                    const auto& v = group[order[k]].genes;
                    value += cmu_ * weights_[k] * v[i] * v[j];
                }
                if (!std::isfinite(value)) return errc::too_large;
                covariance_[i][j] = covariance_[j][i] = value;
            }
        }
        sigma_ = (std::min)(1.0, sigma_ * std::exp(cs_ / damping_ * (norm / expected_norm_ - 1)));
        return frame_.update(covariance_);
    }
};

} // namespace detail

// 检验 n × n 与 count × n 预算后运行采样-rank_elite-learn 循环直至收敛或触发全局停止条件。
// Validates n × n and count × n budgets, then runs the sample-rank_elite-learn loop until
// convergence or a global stopping condition triggers.
template<class Objective>
result<solution<point>> cma_es(const box& domain, Objective&& objective, const cma_options& o = {}) {
    if ((o.population && o.population < 4) || !(o.sigma > 0 && o.sigma <= 1) ||
        !detail::probability(o.tolerance)) return errc::invalid_argument;
    return detail::bounded(domain, objective, o, [&](const point& start, auto& score)
        -> result<solution<point>> {
        const auto n = start.size();
        const auto count = o.population ? o.population : 4 + static_cast<std::size_t>(3 * std::log(n));
        std::vector<detail::individual<point>> group;
        if (!detail::fits(n, n, o) || !detail::fits(count, n, o) || count > group.max_size())
            return errc::too_large;
        detail::search<point> run(o);
        auto first = run.evaluate(start, score);
        if (!first) return first.error();
        if (run.done() || o.sigma <= o.tolerance) return run.finish();

        random_stream rng(o.seed);
        detail::cma_distribution distribution(start, count, o.sigma);
        permutation order(count);
        group.reserve((std::min)(count, o.max_evaluations - 1));
        while (!distribution.compact(o.tolerance)) {
            ++run.iterations;
            group.clear();
            for (std::size_t i = 0; i < count; ++i) {
                auto x = distribution.sample(rng);
                auto v = run.evaluate(x, score);
                if (!v) return v.error();
                if (run.done()) return run.finish();
                group.push_back({std::move(x), *v});
            }
            detail::rank_elite(order, count / 2, group, run);
            auto status = distribution.learn(group, order, run.iterations);
            if (!status) return status.error();
        }
        return run.finish();
    });
}

} // namespace kaede::optimize
