// range.hpp 提供前缀和、树状数组、稀疏表、线段树和区间合并。
// range.hpp provides prefix sums, Fenwick trees, sparse tables, segment trees, and interval
// merging.

#pragma once

#include <kaede/number.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <utility>
#include <vector>

namespace kaede::range {

// 不可变一维前缀和表。
// Immutable 1D prefix-sum table.
//
// All ranges are zero-based and half-open.
class prefix_sums {
    std::vector<std::int64_t> sums_;
    prefix_sums() = default;
public:
    // 构建前缀和数组。
    // Builds checked prefix sums from values.
    static result<prefix_sums> build(const std::vector<std::int64_t>& values) {
        prefix_sums out;
        out.sums_.reserve(values.size());
        std::int64_t total = 0;
        for (auto value : values) {
            auto next = number::checked_add(total, value);
            if (!next) return next.error();
            out.sums_.push_back(total = *next);
        }
        return out;
    }

    std::size_t size() const noexcept { return sums_.size(); }
    // 查询 [first, last) 区间和。
    // Queries half-open range sum [first, last).
    result<std::int64_t> sum(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last) return std::int64_t{0};
        return number::checked_sub(sums_[last - 1], first ? sums_[first - 1] : 0);
    }
};

// 不可变二维矩形前缀和表。
// Immutable 2D prefix-sum grid.
class prefix_grid {
    std::vector<std::vector<std::int64_t>> cells_;
    prefix_grid() = default;

    // 私有边界安全前缀读取（零行或零列返 0）。
    // Private zero-padded prefix cell accessor.
    std::int64_t prefix(std::size_t row, std::size_t col) const {
        return row && col ? cells_[row - 1][col - 1] : 0;
    }

public:
    // 校验矩形并就地构建二维前缀和。
    // Validates rectangularity and builds 2D prefix sums in place.
    static result<prefix_grid> build(std::vector<std::vector<std::int64_t>> rows) {
        for (std::size_t r = 0; r < rows.size(); ++r) {
            if (rows[r].size() != rows.front().size()) return errc::invalid_argument;
            std::int64_t horizontal = 0;
            for (std::size_t c = 0; c < rows[r].size(); ++c) {
                auto next = number::checked_add(horizontal, rows[r][c]);
                if (!next) return next.error();
                horizontal = *next;
                auto cell = number::checked_add(horizontal, r ? rows[r - 1][c] : 0);
                if (!cell) return cell.error();
                rows[r][c] = *cell;
            }
        }
        prefix_grid out;
        out.cells_ = std::move(rows);
        return out;
    }

    std::size_t rows() const noexcept { return cells_.size(); }
    std::size_t columns() const noexcept { return cells_.empty() ? 0 : cells_.front().size(); }

    // 四角 checked_sub 计算子矩形和，O(1)。
    // Checked 2D rectangle sum via four corners. O(1).
    result<std::int64_t> sum(std::size_t top, std::size_t left,
                              std::size_t bottom, std::size_t right) const {
        if (top > bottom || bottom > rows() || left > right || right > columns())
            return errc::invalid_argument;
        if (top == bottom || left == right) return std::int64_t{0};
        auto full = number::checked_sub(prefix(bottom, right), prefix(bottom, left));
        if (!full) return full.error();
        auto above = number::checked_sub(prefix(top, right), prefix(top, left));
        if (!above) return above.error();
        return number::checked_sub(*full, *above);
    }
};

// 零基准一维树状数组（BIT）。
// Zero-based 1D Fenwick tree with atomic checked updates.
class fenwick {
    std::vector<std::int64_t> blocks_;

    // 私有单点值还原函数。
    // Private exact single-element recovery via unsigned modular subtraction.
    //
    // Recover one element from its block. Every element fits in int64_t by
    // construction, even when the intervening subtractions would overflow.
    std::int64_t point(std::size_t index) const {
        auto bits = static_cast<std::uint64_t>(blocks_[index]);
        const auto start = index & (index + 1);
        for (auto i = index; i > start; i &= i - 1)
            bits -= static_cast<std::uint64_t>(blocks_[i - 1]);
        if (bits <= static_cast<std::uint64_t>((std::numeric_limits<std::int64_t>::max)()))
            return static_cast<std::int64_t>(bits);
        return -1 - static_cast<std::int64_t>(~bits);
    }

    // 私有前缀 [0, end) 求和。
    // Private checked prefix sum [0, end).
    result<std::int64_t> prefix(std::size_t end) const {
        std::int64_t total = 0;
        for (; end; end &= end - 1) {
            auto next = number::checked_add(total, blocks_[end - 1]);
            if (!next) return next.error();
            total = *next;
        }
        return total;
    }

public:
    // 构造全零 size 长度的树状数组。
    // Constructs zero-initialized Fenwick tree.
    explicit fenwick(std::size_t size) : blocks_(size, 0) {}

    // 线性时间自底向上构造树状数组。
    // Linear-time bottom-up checked Fenwick construction.
    static result<fenwick> build(std::vector<std::int64_t> values) {
        for (std::size_t i = 0; i < values.size(); ++i) {
            const auto parent = i | (i + 1);
            if (parent >= values.size()) continue;
            auto sum = number::checked_add(values[parent], values[i]);
            if (!sum) return sum.error();
            values[parent] = *sum;
        }
        fenwick out(0);
        out.blocks_ = std::move(values);
        return out;
    }

    std::size_t size() const noexcept { return blocks_.size(); }

    // 对单点原子叠加 delta。
    // Atomically adds delta at index after validating whole ancestor path.
    result<void> add(std::size_t index, std::int64_t delta) {
        if (index >= size()) return errc::invalid_argument;
        if (!number::checked_add(point(index), delta)) return errc::too_large;
        // Validate the entire path before changing any block.
        for (auto i = index; i < size(); i |= i + 1)
            if (!number::checked_add(blocks_[i], delta)) return errc::too_large;
        for (auto i = index; i < size(); i |= i + 1) blocks_[i] += delta;
        return {};
    }

    // 查询 [first, last) 区间和（长度为 1 时直接走 point）。
    // Queries [first, last) sum (fast-pathing singletons through point).
    result<std::int64_t> sum(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last) return std::int64_t{0};
        if (last - first == 1) return point(first);
        auto a = prefix(first), b = prefix(last);
        if (!a || !b) return errc::too_large;
        return number::checked_sub(*b, *a);
    }
};

// 迭代式非递归 2n 线段树，支持任意结合（无需交换）幺半群。
// Iterative bottom-up 2n segment tree for any associative monoid with identity.
//
// combine must be associative, with a two-sided identity. It need not commute.
template<class T, class Combine>
class segment_tree {
    std::vector<T> nodes_;
    T identity_;
    Combine combine_;

    // 私有刷新内部节点 i。
    // Private recomputation nodes_[i] = combine_(left, right).
    void refresh(std::size_t i) {
        nodes_[i] = combine_(nodes_[2 * i], nodes_[2 * i + 1]);
    }

public:
    // 由初值向量、单位元和二元结合操作建树。
    // Constructs iterative segment tree from values, identity, and combine.
    segment_tree(const std::vector<T>& values, T identity, Combine combine)
        : nodes_(values.size(), identity), identity_(std::move(identity)), combine_(std::move(combine)) {
        nodes_.insert(nodes_.end(), values.begin(), values.end());
        for (auto i = size(); i > 1; --i) refresh(i - 1);
    }
    std::size_t size() const noexcept { return nodes_.size() / 2; }

    // 单点赋值并沿父链刷新。
    // Point assignment with iterative ancestor refresh.
    result<void> set(std::size_t index, T value) {
        if (index >= size()) return errc::invalid_argument;
        index += size();
        nodes_[index] = std::move(value);
        while (index > 1) refresh(index /= 2);
        return {};
    }

    // 按从左到右严格顺序折叠 [first, last)。
    // Associative fold over [first, last) preserving element order.
    result<T> fold(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        auto left = identity_, right = identity_;
        first += size();
        last += size();
        while (first < last) {
            if (first & 1) left = combine_(left, nodes_[first++]);
            if (last & 1) right = combine_(nodes_[--last], right);
            first /= 2;
            last /= 2;
        }
        return combine_(left, right);
    }
};

// 静态倍增 ST 表（默认 RMQ 最小值，传 std::greater<> 为最大值）。
// Static sparse table for O(1) idempotent range extrema queries.
//
// Static range minimum (maximum with std::greater<>).
template<class T, class Compare = std::less<>>
class sparse_table {
    std::vector<std::vector<T>> levels_;
    std::vector<unsigned> logs_;
    Compare before_;

    // 私有比较选择函数（等值保留左者）。
    // Private selector returning b only if before_(b, a).
    const T& choose(const T& a, const T& b) const { return before_(b, a) ? b : a; }

public:
    explicit sparse_table(std::vector<T> data, Compare before = {})
        : logs_(data.size() + 1), before_(std::move(before)) {
        const std::size_t n = data.size();
        for (std::size_t i = 2; i <= n; ++i) logs_[i] = logs_[i / 2] + 1;
        levels_.push_back(std::move(data));
        for (std::size_t half = 1; half <= n / 2; half *= 2) {
            const auto& prev = levels_.back();
            std::vector<T> row;
            row.reserve(n - 2 * half + 1);
            for (std::size_t i = 0; i <= n - 2 * half; ++i)
                row.push_back(choose(prev[i], prev[i + half]));
            levels_.push_back(std::move(row));
        }
    }
    std::size_t size() const noexcept { return levels_.empty() ? 0 : levels_.front().size(); }
    // 查询非空 [first, last) 极值。
    // Queries extremum over non-empty [first, last).
    result<T> query(std::size_t first, std::size_t last) const {
        if (first >= last || last > size()) return errc::invalid_argument;
        const auto k = logs_[last - first];
        const auto& row = levels_[k];
        return choose(row[first], row[last - (std::size_t{1} << k)]);
    }
};

// 闭或半开整型区间结构体 {start, end}。
// Simple int64_t interval pair (start, end).
struct interval {
    std::int64_t start;
    std::int64_t end;
};

// 丢弃空区间 start == end，可选合并首尾相接区间 merge_touching = true，start > end 返
// invalid_argument，O(n log n)。
// Interval coalescing (drops empty, optional merge_touching = true). Start > end returns
// invalid_argument. O(n log n).
inline result<std::vector<interval>> merge_intervals(std::vector<interval> values,
                                                       bool merge_touching = true) {
    for (const auto& v : values)
        if (v.start > v.end) return errc::invalid_argument;
    std::sort(values.begin(), values.end(), [](interval a, interval b) { return a.start < b.start; });
    std::size_t n = 0;
    for (auto v : values) {
        if (v.start == v.end) continue;
        if (!n || values[n-1].end < v.start || (!merge_touching && values[n-1].end == v.start))
            values[n++] = v;
        else values[n-1].end = (std::max)(values[n-1].end, v.end);
    }
    values.resize(n);
    return values;
}

} // namespace kaede::range
