// geometry.hpp 提供整数点的方向、相交、凸包、面积和点在多边形中的判定。
// geometry.hpp computes orientation, intersections, convex hulls, area, and point-in-polygon tests
// for integer coordinates.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cmath>
#include <cstddef>
#include <cstdint>
#include <vector>

namespace kaede::geometry {

// 整数二维点 (int32_t x, y)，附带 ==、!= 与字典序 <。
// 2D integer point with equality and lexicographic ordering.
struct point {
    std::int32_t x, y;

    friend bool operator==(point a, point b) { return a.x == b.x && a.y == b.y; }
    friend bool operator!=(point a, point b) { return !(a == b); }
    friend bool operator<(point a, point b) {
        return a.x != b.x ? a.x < b.x : a.y < b.y;
    }
};

namespace detail {

// detail:: 128 位双无符号字有符号累加器（鞋带公式与叉积和）。
// Detail:: exact 128-bit signed accumulator for cross-product sums.
//
// For int32 coordinates a single x*y' - y*x' has magnitude at most
// 2^63 - 2^31. Accumulate signed terms in two unsigned words with carry.
// Even a polygon with size_t (32 or 64 bit) vertices fits in those words.
struct determinant {
    std::uint64_t high = 0, low = 0;

    // 将边 a -> b 的叉积项 a.x*b.y - a.y*b.x 精确累加。
    // Adds signed shoelace term a x b with carry propagation.
    void add_edge(point a, point b) {
        const std::int64_t term = std::int64_t{a.x} * b.y - std::int64_t{a.y} * b.x;
        const auto old = low;
        low += static_cast<std::uint64_t>(term);
        if (low < old) ++high;
        if (term < 0) --high;
    }

    // 返回累加行列式精确符号（-1、0、+1）。
    // Returns exact sign (-1, 0, +1) of determinant.
    int sign() const {
        if (high >> 63) return -1;
        return (high || low) ? 1 : 0;
    }

    // 返回累加值绝对值的 long double 近似。
    // Converts absolute value to long double.
    long double magnitude() const {
        auto hi = high, lo = low;
        if (sign() < 0) {
            lo = ~lo + 1;
            hi = ~hi + (lo == 0);
        }
        return static_cast<long double>(hi) * 0x1p64L + static_cast<long double>(lo);
    }
};

// detail:: 判断 p 是否落在 a、b 确定的轴对齐闭包围盒内。
// Detail:: closed axis-aligned bounding-box test.
inline bool in_box(point a, point b, point p) {
    return (std::min)(a.x, b.x) <= p.x && p.x <= (std::max)(a.x, b.x)
        && (std::min)(a.y, b.y) <= p.y && p.y <= (std::max)(a.y, b.y);
}

} // namespace detail

// 精确判断三点转向（+1 逆时针，-1 顺时针，0 共线）。
// Exact orientation predicate (+1 CCW, -1 CW, 0 collinear).
//
// +1 counterclockwise, -1 clockwise, 0 collinear. No floating-point tolerance.
inline int orientation(point a, point b, point c) {
    detail::determinant value;
    value.add_edge(a, b);
    value.add_edge(b, c);
    value.add_edge(c, a);
    return value.sign();
}

// 计算两点欧氏距离。
// Computes Euclidean distance between a and b.
inline double distance(point a, point b) {
    return std::hypot(static_cast<double>(a.x) - b.x, static_cast<double>(a.y) - b.y);
}

// 判断 p 是否在闭线段 [a, b] 上。
// Tests whether p lies on closed segment [a, b].
inline bool on_segment(point a, point b, point p) {
    return detail::in_box(a, b, p) && orientation(a, b, p) == 0;
}

// 判断两闭线段（含端点接触与零长退化段）是否相交。
// Tests intersection of two closed segments including endpoints and degenerate points.
//
// Closed segments, including touching endpoints and zero-length segments.
inline bool segments_intersect(point a, point b, point c, point d) {
    const auto abc = orientation(a, b, c), abd = orientation(a, b, d);
    const auto cda = orientation(c, d, a), cdb = orientation(c, d, b);
    if (!abc && detail::in_box(a, b, c)) return true;
    if (!abd && detail::in_box(a, b, d)) return true;
    if (!cda && detail::in_box(c, d, a)) return true;
    if (!cdb && detail::in_box(c, d, b)) return true;
    return abc * abd < 0 && cda * cdb < 0;
}

// 构造去重后的逆时针凸包（共线边界点仅保留两端极值，无闭合重复点）。
// Computes strict CCW convex hull starting from lexicographically smallest point.
//
// Counterclockwise, from the lexicographically smallest point. No repeated
// endpoint. Collinear boundary runs contribute only their two extremes.
inline std::vector<point> convex_hull(std::vector<point> points) {
    std::sort(points.begin(), points.end());
    points.erase(std::unique(points.begin(), points.end()), points.end());
    if (points.size() <= 2) return points;

    std::vector<point> hull;
    auto append = [&](point p, std::size_t base) {
        while (hull.size() >= base + 2 && orientation(hull[hull.size() - 2], hull.back(), p) <= 0)
            hull.pop_back();
        hull.push_back(p);
    };
    for (auto p : points) append(p, 0);
    const auto base = hull.size() - 1;
    for (std::size_t i = points.size() - 1; i > 0; --i) append(points[i - 1], base);
    hull.pop_back();
    return hull;
}

// 计算简单多边形面积。
// Computes unsigned area of a simple polygon.
inline long double polygon_area(const std::vector<point>& polygon) {
    if (polygon.size() < 3) return 0;
    detail::determinant sum;
    auto prev = polygon.back();
    for (auto p : polygon) {
        sum.add_edge(prev, p);
        prev = p;
    }
    return sum.magnitude() / 2;
}

// 点与多边形相对位置枚举。
// Point-in-polygon classification enum.
enum class location { outside, boundary, inside };

// 判定点 p 在多边形外部、边界还是内部。
// Classifies p relative to a simple polygon.
//
// Even-odd rule. Include exactly one endpoint of a ray crossing at a vertex.
inline result<location> point_in_polygon(const std::vector<point>& polygon, point p) {
    if (polygon.size() < 3) return errc::invalid_argument;
    bool inside = false;
    auto a = polygon.back();
    for (auto b : polygon) {
        const auto turn = orientation(a, b, p);
        if (!turn && detail::in_box(a, b, p)) return location::boundary;
        if ((a.y > p.y) != (b.y > p.y) && (turn > 0) == (b.y > a.y))
            inside = !inside;
        a = b;
    }
    return inside ? location::inside : location::outside;
}

} // namespace kaede::geometry
