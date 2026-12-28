// matrix.hpp 实现二维树状数组以及直方图、二值矩阵的矩形和正方形查询。
// matrix.hpp implements a two-dimensional Fenwick tree and finds rectangles and squares in
// histograms and binary matrices.

#pragma once

#include <kaede/number.hpp>
#include <kaede/result.hpp>
#include <kaede/totals.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <tuple>
#include <vector>

namespace kaede::matrix {

// 零基准二维树状数组，支持单点加与子矩形和查询。
// Zero-based 2D Fenwick tree with int64_t cells and atomic checked updates.
//
// Zero-based 2D Fenwick tree. Each cell and each stored block must fit in int64_t.
// The two passes keep a failed update from changing part of a rectangle.
class fenwick_grid {
    using value = std::int64_t;
    std::size_t rows_, columns_;
    std::vector<value> tree_;

    // 私有构造：分配扁平 rows * columns 零数组。
    // Private constructor allocating flattened tree_.
    fenwick_grid(std::size_t rows, std::size_t columns)
        : rows_(rows), columns_(columns), tree_(rows * columns) {}

    // 私有二维前缀累计至 128 位累加器。
    // Private 2D prefix fold into a totals::accumulator.
    //
    // Inclusion-exclusion can have a large intermediate sum even if the
    // requested rectangle is small. Track carries until all corners cancel.
    void prefix(totals::accumulator& out, std::size_t rows, std::size_t columns, bool subtract) const {
        for (auto i = rows; i; i &= i - 1)
            for (auto j = columns; j; j &= j - 1) {
                const auto block = tree_[(i - 1) * columns_ + j - 1];
                if (subtract) (void)out.subtract(block);
                else (void)out.add(block);
            }
    }

public:
    // 校验非零维度与 max_cells（默认 4'000'000），返 result<fenwick_grid>。
    // Budgeted factory checking non-zero dimensions and max_cells (default 4'000'000).
    static result<fenwick_grid> build(std::size_t rows, std::size_t columns,
                                      std::size_t max_cells = 4'000'000) {
        if (!rows || !columns) return errc::invalid_argument;
        if (rows > (std::min)(max_cells, std::vector<value>{}.max_size()) / columns)
            return errc::too_large;
        return fenwick_grid(rows, columns);
    }
    std::size_t rows() const noexcept { return tree_.empty() ? 0 : rows_; }
    std::size_t columns() const noexcept { return tree_.empty() ? 0 : columns_; }
    // 对单格 (row, column) 原子累加 delta。
    // Atomically adds delta to cell (row, column).
    result<void> add(std::size_t row, std::size_t column, value delta) {
        if (row >= rows() || column >= columns()) return errc::invalid_argument;
        // Other cells can offset an overflowing value in every affected block.
        auto cell = sum(row, column, row + 1, column + 1);
        if (!cell || !number::checked_add(*cell, delta)) return errc::too_large;
        for (auto i = row; i < rows_; i |= i + 1)
            for (auto j = column; j < columns_; j |= j + 1)
                if (!number::checked_add(tree_[i * columns_ + j], delta)) return errc::too_large;
        for (auto i = row; i < rows_; i |= i + 1)
            for (auto j = column; j < columns_; j |= j + 1)
                tree_[i * columns_ + j] += delta;
        return {};
    }
    // 128 位容斥求 [top, bottom) × [left, right) 子矩形和，最终转 int64_t 溢出返 too_large，O(log
    // R · log C)。
    // 128-bit inclusion-exclusion sum over [top, bottom) × [left, right). Narrowing overflow
    // returns too_large. O(log R · log C).
    result<value> sum(std::size_t top, std::size_t left,
                      std::size_t bottom, std::size_t right) const {
        if (top > bottom || left > right || bottom > rows() || right > columns())
            return errc::invalid_argument;
        totals::accumulator out;
        prefix(out, bottom, right, false);
        prefix(out, top, right, true);
        prefix(out, bottom, left, true);
        prefix(out, top, left, false);
        return out.value();
    }
};

// 直方图最大矩形结果：[first, last)、height、area。
// Histogram box output: half-open columns [first, last), height, and uint64_t area.
struct histogram_box {
    std::size_t first = 0, last = 0;
    std::uint64_t height = 0, area = 0;
};

namespace detail {

// Keep strictly increasing heights and the first column each can reach.
inline result<histogram_box> scan(const std::vector<std::uint64_t>& heights,
                                   std::vector<std::size_t>& stack) {
    histogram_box best;
    stack.clear();
    for (std::size_t i = 0; i <= heights.size(); ++i) {
        const auto h = i < heights.size() ? heights[i] : 0;
        while (!stack.empty() && heights[stack.back()] >= h) {
            const auto top = heights[stack.back()];
            stack.pop_back();
            const auto left = stack.empty() ? 0 : stack.back() + 1;
            if (!top) continue;
            if (top > (std::numeric_limits<std::uint64_t>::max)() / (i - left))
                return errc::too_large;
            const auto area = top * (i - left);
            if (area > best.area || (area == best.area &&
                (top > best.height || (top == best.height && left < best.first))))
                best = {left, i, top, area};
        }
        if (i < heights.size()) stack.push_back(i);
    }
    return best;
}

} // namespace detail

// 求柱状图最大内接矩形。
// Finds largest-area axis-aligned rectangle under heights.
inline result<histogram_box> largest_histogram(const std::vector<std::uint64_t>& heights) {
    std::vector<std::size_t> stack;
    return detail::scan(heights, stack);
}

// 二维矩阵半开子矩形 [top, bottom) × [left, right)。
// Half-open matrix rectangle [top, bottom) × [left, right).
struct rectangle {
    std::size_t top = 0, left = 0, bottom = 0, right = 0;
    // 计算矩形面积。
    // Returns (bottom - top) * (right - left) as uint64_t.
    std::uint64_t area() const { return std::uint64_t(bottom - top) * (right - left); }
};

// 类型别名 std::vector<std::vector<bool>>。
// Type alias std::vector<std::vector<bool>>.
using mask = std::vector<std::vector<bool>>;

// 在二维布尔掩码中查找面积最大的全真子矩形。
// Finds maximum-area all-true subrectangle in a boolean matrix.
inline result<rectangle> largest_rectangle(const mask& cells) {
    rectangle best;
    if (cells.empty()) return best;
    std::vector<std::uint64_t> heights(cells.front().size());
    std::vector<std::size_t> stack;
    for (std::size_t i = 0; i < cells.size(); ++i) {
        if (cells[i].size() != heights.size()) return errc::invalid_argument;
        for (std::size_t j = 0; j < heights.size(); ++j)
            heights[j] = cells[i][j] ? heights[j] + 1 : 0;
        auto box = detail::scan(heights, stack);
        if (!box) return box.error();
        rectangle next{i + 1 - static_cast<std::size_t>(box->height), box->first, i + 1, box->last};
        if (next.area() > best.area() || (next.area() == best.area() &&
            std::tie(next.top, next.left, next.bottom) < std::tie(best.top, best.left, best.bottom)))
            best = next;
    }
    return best;
}

// 在二维布尔掩码中查找边长最大的全真子正方形。
// Finds maximum-size all-true square submatrix.
inline result<rectangle> largest_square(const mask& cells) {
    rectangle best;
    if (cells.empty()) return best;
    const auto width = cells.front().size();
    std::vector<std::size_t> row(width + 1);
    for (std::size_t i = 1; i <= cells.size(); ++i) {
        if (cells[i - 1].size() != width) return errc::invalid_argument;
        std::size_t diagonal = 0;
        for (std::size_t j = 1; j <= width; ++j) {
            const auto old = row[j];
            row[j] = cells[i - 1][j - 1] ? 1 + (std::min)({diagonal, old, row[j - 1]}) : 0;
            diagonal = old;
            if (row[j] > best.bottom - best.top) best = {i - row[j], j - row[j], i, j};
        }
    }
    return best;
}

} // namespace kaede::matrix
