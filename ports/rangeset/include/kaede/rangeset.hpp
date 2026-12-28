// rangeset.hpp 维护互不重叠的半开整数区间，并支持集合运算与空档查找。
// rangeset.hpp maintains disjoint half-open integer intervals and supports set operations and gap
// queries.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cstdint>
#include <iterator>
#include <map>
#include <utility>
#include <vector>

namespace kaede::rangeset {

// 基于 std::map<int64_t, int64_t> 的规范化区间并集。
// Canonical half-open interval union backed by std::map<int64_t, int64_t>.
//
// A canonical union of half-open intervals. Touching intervals share a run.
// Unsigned subtraction represents even [INT64_MIN, INT64_MAX) exactly.
class interval_set {
public:
    using coordinate = std::int64_t;
    using span = std::pair<coordinate, coordinate>;
    using runs = std::map<coordinate, coordinate>;

private:
    runs data_;
    // 私有无符号减法计算区间长度 r - l。
    // Private unsigned subtraction computing exact span length without signed overflow.
    static std::uint64_t length(coordinate l, coordinate r) {
        return static_cast<std::uint64_t>(r) - static_cast<std::uint64_t>(l);
    }
    // 私有定位首个右端严格大于 l 的区间迭代器。
    // Private locator for first run ending strictly after l.
    template<class Map>
    static auto first(Map& data, coordinate l) {
        auto it = data.lower_bound(l);
        if (it != data.begin() && std::prev(it)->second > l) --it;
        return it;
    }
    // 私有遍历 [l, r) 内所有未覆盖空隙并支持早停。
    // Private gap visitor over [l, r) with early exit when visit returns false.
    template<class Visit>
    void visit_gaps(coordinate l, coordinate r, Visit visit) const {
        for (auto it = first(data_, l); it != data_.end() && it->first < r; ++it) {
            if (l < it->first && !visit(l, it->first)) return;
            l = it->second;
        }
        if (l < r) visit(l, r);
    }

public:
    const runs& segments() const noexcept { return data_; }
    bool empty() const noexcept { return data_.empty(); }
    // 清空所有已覆盖区间。
    // Removes all intervals.
    void clear() { data_.clear(); }

    // 统计全集合覆盖总长度。
    // Returns total covered length across all runs.
    std::uint64_t covered() const {
        std::uint64_t sum = 0;
        for (auto [l, r] : data_) sum += length(l, r);
        return sum;
    }
    // 判断单点 x 是否位于某个已覆盖区间内。
    // Tests membership of coordinate x.
    bool contains(coordinate x) const {
        auto it = data_.upper_bound(x);
        return it != data_.begin() && std::prev(it)->second > x;
    }
    // 判断 [l, r) 是否被集合完全覆盖。
    // Tests whether [l, r) is completely covered.
    result<bool> covers(coordinate l, coordinate r) const {
        if (l > r) return errc::invalid_argument;
        if (l == r) return true;
        auto it = data_.upper_bound(l);
        return it != data_.begin() && std::prev(it)->second >= r;
    }

    // 加入 [l, r) 并合并所有相交/相接旧段，返回新增覆盖长度。
    // Adds [l, r), coalescing overlapping/touching runs, returning newly covered length.
    //
    // Return the length newly covered or uncovered, respectively.
    result<std::uint64_t> add(coordinate l, coordinate r) {
        if (l > r) return errc::invalid_argument;
        if (l == r) return std::uint64_t{0};
        auto it = data_.lower_bound(l);
        if (it != data_.begin() && std::prev(it)->second >= l) --it;
        std::uint64_t previous = 0;
        while (it != data_.end() && it->first <= r) {
            previous += length(it->first, it->second);
            l = (std::min)(l, it->first);
            r = (std::max)(r, it->second);
            it = data_.erase(it);
        }
        data_.emplace_hint(it, l, r);
        return length(l, r) - previous;
    }
    // 切除 [l, r) 并保留左右残段，返回新解除覆盖长度。
    // Subtracts [l, r) preserving remainder fragments, returning uncovered length.
    result<std::uint64_t> remove(coordinate l, coordinate r) {
        if (l > r) return errc::invalid_argument;
        std::uint64_t removed = 0;
        if (l == r) return removed;
        auto it = first(data_, l);
        while (it != data_.end() && it->first < r) {
            const auto a = it->first, b = it->second;
            removed += length((std::max)(a, l), (std::min)(b, r));
            it = data_.erase(it);
            if (a < l) data_.emplace_hint(it, a, l);
            if (b > r) data_.emplace_hint(it, r, b);
        }
        return removed;
    }
    // 枚举 [l, r) 内所有未覆盖子区间。
    // Lists all uncovered sub-intervals inside [l, r).
    result<std::vector<span>> gaps(coordinate l, coordinate r) const {
        if (l > r) return errc::invalid_argument;
        std::vector<span> out;
        visit_gaps(l, r, [&](coordinate a, coordinate b) {
            out.emplace_back(a, b);
            return true;
        });
        return out;
    }
    // 在 [l, r) 中寻找最靠左且长度 >= width 的未覆盖空隙起点。
    // Finds earliest uncovered gap in [l, r) of length >= width.
    result<coordinate> first_gap(coordinate l, coordinate r, std::uint64_t width) const {
        if (l > r || !width) return errc::invalid_argument;
        result<coordinate> found(errc::not_found);
        visit_gaps(l, r, [&](coordinate a, coordinate b) {
            if (length(a, b) < width) return true;
            found = a;
            return false;
        });
        return found;
    }
    // 计算两区间集合的交集。
    // Computes intersection of two canonical interval sets.
    interval_set intersection(const interval_set& other) const {
        interval_set out;
        auto a = data_.begin(), b = other.data_.begin();
        while (a != data_.end() && b != other.data_.end()) {
            const auto l = (std::max)(a->first, b->first);
            const auto r = (std::min)(a->second, b->second);
            if (l < r) out.data_.emplace_hint(out.data_.end(), l, r);
            if (a->second < b->second) ++a;
            else ++b;
        }
        return out;
    }
    // 计算差集 *this \ other。
    // Computes set difference *this \ other.
    interval_set difference(const interval_set& other) const {
        interval_set out;
        for (auto [l, r] : data_) {
            other.visit_gaps(l, r, [&](coordinate a, coordinate b) {
                out.data_.emplace_hint(out.data_.end(), a, b);
                return true;
            });
        }
        return out;
    }
};

} // namespace kaede::rangeset
