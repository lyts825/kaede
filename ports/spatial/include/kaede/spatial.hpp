// spatial.hpp 用空间索引查询邻近点，也可求二维点集的最近点对。
// spatial.hpp queries nearby points using a spatial index and finds the closest pair in a
// two-dimensional point set.

#pragma once

#include <kaede/geometry.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <queue>
#include <set>
#include <utility>
#include <vector>

namespace kaede::spatial {

using geometry::point;

namespace detail {

// Two full-range int32 differences can require 65 bits after squaring.
// Lexicographic comparison of (carry, low word) is exact.
using squared = std::pair<bool, std::uint64_t>;

// detail:: 计算单轴差平方 (false, |a-b|²)。
// Detail:: exact squared 1D coordinate delta (false, |a-b|²).
inline squared axis_distance(std::int32_t a, std::int32_t b) {
    const auto d = std::int64_t{a} - b;
    const auto magnitude = static_cast<std::uint64_t>(d < 0 ? -d : d);
    return {false, magnitude * magnitude};
}

// detail:: 计算两点精确 65 位欧氏平方距离 (carry, dx²+dy²)。
// Detail:: exact 65-bit squared Euclidean distance key (carry, dx²+dy²).
inline squared distance_key(point a, point b) {
    const auto dx = axis_distance(a.x, b.x).second;
    const auto dy = axis_distance(a.y, b.y).second;
    return {dx + dy < dx, dx + dy};
}

// detail:: 带原下标的点条目。
// Detail:: point paired with its original input ID.
struct entry { point p; std::size_t id; };

// detail:: 为点集绑定 [0, n) 原下标。
// Detail:: tags points with original [0, n) indices.
inline std::vector<entry> indexed(const std::vector<point>& points) {
    std::vector<entry> out;
    out.reserve(points.size());
    for (std::size_t i = 0; i < points.size(); ++i) out.push_back({points[i], i});
    return out;
}

} // namespace detail

// 静态交替轴划分的二维 KD 树。
// Static 2D KD-tree alternating x/y median splits.
class kd_tree {
    using candidate = std::pair<detail::squared, std::size_t>;
    using heap = std::priority_queue<candidate>;
    std::vector<detail::entry> data_;

    // 私有坐标轴选择器（y=false 取 x，y=true 取 y）。
    // Private axis selector (y=false -> x, y=true -> y).
    static std::int32_t axis(point p, bool y) { return y ? p.y : p.x; }

    // 私有递归构建：使用 std::nth_element 交替按 x/y 中位数划分。
    // Private balanced KD-tree builder via std::nth_element.
    void partition(std::size_t l, std::size_t r, bool y) {
        if (r - l < 2) return;
        const auto mid = l + (r - l) / 2;
        std::nth_element(data_.begin() + l, data_.begin() + mid, data_.begin() + r,
            [y](const auto& a, const auto& b) {
                const auto x1 = axis(a.p, y), x2 = axis(b.p, y);
                return x1 != x2 ? x1 < x2 : a.id < b.id;
            });
        partition(l, mid, !y);
        partition(mid + 1, r, !y);
    }

    // 私有 k 近邻搜索：优先探索查询点同侧子树，仅在分割超平面距离 <= best.top() 时剪枝回溯。
    // Private k-NN branch-and-bound traversal.
    void search(std::size_t l, std::size_t r, bool y, point q, std::size_t k, heap& best) const {
        if (l == r) return;
        const auto mid = l + (r - l) / 2;
        const auto& item = data_[mid];
        const candidate current{detail::distance_key(item.p, q), item.id};
        if (best.size() < k) best.push(current);
        else if (current < best.top()) {
            best.pop();
            best.push(current);
        }
        const auto value = axis(q, y), split = axis(item.p, y);
        const bool left = value <= split;
        if (left) search(l, mid, !y, q, k, best);
        else search(mid + 1, r, !y, q, k, best);

        // An equal distance may still improve the original index tie-breaker.
        if (best.size() < k || detail::axis_distance(value, split) <= best.top().first) {
            if (left) search(mid + 1, r, !y, q, k, best);
            else search(l, mid, !y, q, k, best);
        }
    }

    // 私有矩形范围收集递归。
    // Private closed-box query recursion.
    void collect(std::size_t l, std::size_t r, bool y, point lo, point hi,
                 std::vector<std::size_t>& out) const {
        if (l == r) return;
        const auto mid = l + (r - l) / 2;
        const auto& item = data_[mid];
        const auto p = item.p;
        if (lo.x <= p.x && p.x <= hi.x && lo.y <= p.y && p.y <= hi.y) out.push_back(item.id);
        if (axis(lo, y) <= axis(p, y)) collect(l, mid, !y, lo, hi, out);
        if (axis(hi, y) >= axis(p, y)) collect(mid + 1, r, !y, lo, hi, out);
    }

public:
    // 构建静态 KD 树。
    // Builds KD-tree over points.
    explicit kd_tree(const std::vector<point>& points) : data_(detail::indexed(points)) {
        partition(0, size(), false);
    }

    std::size_t size() const noexcept { return data_.size(); }

    // 查找距 q 最近点的原下标（等距取小 ID）。
    // Finds index of nearest neighbor to q (smallest ID on ties).
    result<std::size_t> nearest(point q) const {
        if (data_.empty()) return errc::not_found;
        heap best;
        search(0, size(), false, q, 1, best);
        return best.top().second;
    }

    // 返回距 q 最近的最多 k 个点下标（按距离升序、等距按 ID 升序）。
    // Returns up to k nearest point IDs sorted by (distance, id).
    std::vector<std::size_t> k_nearest(point q, std::size_t k) const {
        if (!k) return {};
        heap best;
        search(0, size(), false, q, k, best);
        std::vector<std::size_t> out(best.size());
        while (!best.empty()) {
            out[best.size() - 1] = best.top().second;
            best.pop();
        }
        return out;
    }

    // 查询闭矩形 [lo.x, hi.x] × [lo.y, hi.y] 内全部点的升序原下标。
    // Returns sorted IDs of all points in closed box [lo.x, hi.x] × [lo.y, hi.y].
    //
    // Both corners are inclusive. Return the original IDs in increasing order.
    result<std::vector<std::size_t>> in_box(point lo, point hi) const {
        if (lo.x > hi.x || lo.y > hi.y) return errc::invalid_argument;
        std::vector<std::size_t> out;
        collect(0, size(), false, lo, hi, out);
        std::sort(out.begin(), out.end());
        return out;
    }
};

// 求平面点集最近点对（规范返回 {min_id, max_id}，等距取字典序最小对）。
// Finds closest pair of points returning ordered (min_id, max_id).
//
// Sweep in x order and examine active points in both directions from q.y.
// Stop as soon as the y distance alone exceeds the best distance.
inline result<std::pair<std::size_t, std::size_t>> closest_pair(const std::vector<point>& points) {
    if (points.size() < 2) return errc::not_found;
    using ids = std::pair<std::size_t, std::size_t>;
    auto data = detail::indexed(points);
    std::sort(data.begin(), data.end(), [](const auto& a, const auto& b) {
        return a.p != b.p ? a.p < b.p : a.id < b.id;
    });
    ids pair{0, 1};
    auto best = detail::distance_key(points[0], points[1]);
    auto consider = [&](std::size_t a, std::size_t b) {
        const auto key = detail::distance_key(points[a], points[b]);
        const ids indices = std::minmax(a, b);
        if (key < best || (key == best && indices < pair)) {
            best = key;
            pair = indices;
        }
    };
    // A group of identical points could otherwise make the sweep quadratic.
    for (std::size_t i = 1; i < data.size(); ++i)
        if (data[i].p == data[i - 1].p) consider(data[i - 1].id, data[i].id);
    if (best == detail::squared{}) return pair;

    std::set<std::pair<std::int32_t, std::size_t>> active;
    std::size_t first = 0;
    for (const auto& item : data) {
        const auto q = item.p;
        while (detail::axis_distance(q.x, data[first].p.x) > best) {
            active.erase({data[first].p.y, data[first].id});
            ++first;
        }
        auto mid = active.lower_bound({q.y, 0});
        for (auto it = mid; it != active.end(); ++it) {
            if (detail::axis_distance(q.y, it->first) > best) break;
            consider(item.id, it->second);
        }
        while (mid != active.begin()) {
            --mid;
            if (detail::axis_distance(q.y, mid->first) > best) break;
            consider(item.id, mid->second);
        }
        active.emplace(q.y, item.id);
    }
    return pair;
}

} // namespace kaede::spatial
