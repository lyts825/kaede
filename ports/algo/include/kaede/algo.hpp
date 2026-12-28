// algo.hpp 提供二分查找、排序索引、第 k 小元素和滑动窗口等序列算法。
// algo.hpp provides binary search, sorted indices, order statistics, and sliding-window algorithms.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <array>
#include <cstddef>
#include <cstdint>
#include <deque>
#include <functional>
#include <limits>
#include <numeric>
#include <optional>
#include <type_traits>
#include <utility>
#include <vector>

namespace kaede::algo {

// 在假前缀与真后缀的单调谓词空间 [0, n) 上查找首个使谓词为真的下标。
// Binary-searches the first index in [0, n) where a monotone predicate turns true.
//
// Binary search a false prefix followed by a true suffix. Return n if absent.
template<class Predicate>
std::size_t first_true(std::size_t n, Predicate predicate) {
    std::size_t lo = 0, hi = n;
    while (lo < hi) {
        const auto mid = lo + (hi - lo) / 2;
        if (predicate(mid)) hi = mid;
        else lo = mid + 1;
    }
    return lo;
}

// 基于 first_true 返回等值半开区间 [lo, hi)，O(log n)。
// Equal-range pair via two first_true calls. O(log n).
template<class T, class Key, class Compare = std::less<>>
std::pair<std::size_t, std::size_t> bounds(const std::vector<T>& sorted, const Key& key,
                                            Compare before = {}) {
    auto lo = first_true(sorted.size(), [&](auto i) { return !before(sorted[i], key); });
    auto hi = first_true(sorted.size(), [&](auto i) { return before(key, sorted[i]); });
    return {lo, hi};
}

namespace detail {

// detail:: 内部工厂，生成按值比较并在等值时按原下标破平的稳定索引比较器。
// Detail:: helper returning a comparator ordering indices by data[i] with index tie-break.
template<class T, class Compare>
auto index_order(const std::vector<T>& data, Compare before) {
    return [&data, before](std::size_t i, std::size_t j) {
        if (before(data[i], data[j])) return true;
        if (before(data[j], data[i])) return false;
        return i < j;
    };
}

} // namespace detail

// 利用 detail::index_order 返回排序后下标排列，O(n log n)。
// Returns sorted index permutation without mutating data. O(n log n).
//
// Return the permutation instead of rearranging the caller's records.
template<class T, class Compare = std::less<>>
std::vector<std::size_t> argsort(const std::vector<T>& data, Compare before = {}) {
    std::vector<std::size_t> order(data.size());
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::sort(order.begin(), order.end(), detail::index_order(data, before));
    return order;
}

// 维护大小为 k 的堆（默认最大优先），返回有序前 k 下标，O(n log k)。
// Heap-based top-k index selector. O(n log k).
//
// Largest first by default. Keep the worst of the selected k at the heap root.
template<class T, class Compare = std::greater<>>
std::vector<std::size_t> top_k_indices(const std::vector<T>& data, std::size_t k,
                                       Compare before = {}) {
    k = (std::min)(k, data.size());
    if (!k) return {};
    auto better = detail::index_order(data, before);
    std::vector<std::size_t> picked(k);
    std::iota(picked.begin(), picked.end(), std::size_t{0});
    std::make_heap(picked.begin(), picked.end(), better);
    for (std::size_t i = k; i < data.size(); ++i) {
        if (!better(i, picked.front())) continue;
        std::pop_heap(picked.begin(), picked.end(), better);
        picked.back() = i;
        std::push_heap(picked.begin(), picked.end(), better);
    }
    std::sort_heap(picked.begin(), picked.end(), better);
    return picked;
}

// 按值拷贝后调用 std::nth_element 返回第 index 小元素，越界返 errc::invalid_argument，O(n)。
// Copy-based order statistic via std::nth_element. Errc::invalid_argument if out of range. O(n).
template<class T, class Compare = std::less<>>
result<T> kth(std::vector<T> data, std::size_t index, Compare before = {}) {
    if (index >= data.size()) return errc::invalid_argument;
    std::nth_element(data.begin(), data.begin() + index, data.end(), before);
    return T(std::move(data[index]));
}

// 坐标压缩结果结构体，包含去重升序 keys 与原序列映射后的 ranks。
// Output struct holding sorted unique keys and mapped ranks.
template<class T>
struct compressed {
    std::vector<T> keys;
    std::vector<std::size_t> ranks;
};

// 依托 argsort 生成 compressed<T>，O(n log n)。
// Coordinate compression builder via argsort. O(n log n).
template<class T, class Compare = std::less<>>
compressed<T> compress(const std::vector<T>& data, Compare before = {}) {
    compressed<T> out;
    out.ranks.resize(data.size());
    for (auto i : argsort(data, before)) {
        if (out.keys.empty() || before(out.keys.back(), data[i])) out.keys.push_back(data[i]);
        out.ranks[i] = out.keys.size() - 1;
    }
    return out;
}

// 对非布尔整型向量执行原地（辅以临时缓冲）稳定排序。
// Performs stable sorting on non-boolean integer vectors.
//
// Stable, least significant byte first. Flip the sign bit in the key only.
template<class Integer>
void radix_sort(std::vector<Integer>& values) {
    static_assert(std::is_integral_v<Integer> && !std::is_same_v<Integer, bool>,
                  "radix_sort expects non-boolean integers");
    if (values.size() < 2) return;
    using U = std::make_unsigned_t<Integer>;
    constexpr unsigned bits = std::numeric_limits<U>::digits;
    constexpr U sign = std::is_signed_v<Integer> ? U{1} << (bits - 1) : 0;
    std::vector<Integer> temp(values.size());
    for (unsigned shift = 0; shift < bits; shift += 8) {
        auto digit = [shift](Integer v) { return ((static_cast<U>(v) ^ sign) >> shift) & 255u; };
        std::array<std::size_t, 256> next{};
        for (auto v : values) ++next[digit(v)];
        std::size_t pos = 0;
        for (auto& count : next) {
            const auto length = count;
            count = pos;
            pos += length;
        }
        for (auto v : values) temp[next[digit(v)]++] = v;
        values.swap(temp);
    }
}

// 单调双端队列求定宽滑窗最值原下标，非法宽度返 errc::invalid_argument，O(n)。
// Monotonic deque sliding extrema. Invalid width returns errc::invalid_argument. O(n).
//
// One original index per window. Equal values retain the earliest index.
template<class T, class Compare = std::less<>>
result<std::vector<std::size_t>> window_extrema(const std::vector<T>& data,
                                                std::size_t width, Compare before = {}) {
    if (!width || width > data.size()) return errc::invalid_argument;
    std::vector<std::size_t> out;
    out.reserve(data.size() - width + 1);
    std::deque<std::size_t> pending;
    for (std::size_t i = 0; i < data.size(); ++i) {
        if (!pending.empty() && i - pending.front() >= width) pending.pop_front();
        while (!pending.empty() && before(data[i], data[pending.back()])) pending.pop_back();
        pending.push_back(i);
        if (i + 1 >= width) out.push_back(pending.front());
    }
    return out;
}

// 自底向上归并统计严格逆序对，溢出返 errc::too_large，O(n log n)。
// Iterative bottom-up merge inversion count. Overflow returns errc::too_large. O(n log n).
//
// Count strict inversions by merging runs of indices. Equal keys never count.
template<class T, class Compare = std::less<>>
result<std::uint64_t> inversion_count(const std::vector<T>& data, Compare before = {}) {
    const auto n = data.size();
    std::vector<std::size_t> order(n), temp(n);
    std::iota(order.begin(), order.end(), std::size_t{0});
    std::uint64_t count = 0;
    for (std::size_t width = 1; width < n; width *= 2) {
        for (std::size_t lo = 0; lo < n;) {
            auto mid = lo + (std::min)(n - lo, width);
            auto end = mid + (std::min)(n - mid, width);
            auto i = lo, j = mid;
            for (auto k = lo; k < end; ++k) {
                if (j < end && (i == mid || before(data[order[j]], data[order[i]]))) {
                    if (mid - i > (std::numeric_limits<std::uint64_t>::max)() - count)
                        return errc::too_large;
                    count += mid - i;
                    temp[k] = order[j++];
                } else temp[k] = order[i++];
            }
            lo = end;
        }
        order.swap(temp);
    }
    return count;
}

// 查找严格出现次数超过 n/2 的绝对众数的某个原下标。
// Finds an index of the strict majority element (count > n/2) if one exists.
template<class T>
std::optional<std::size_t> majority_index(const std::vector<T>& data) {
    std::size_t candidate = 0, votes = 0;
    for (std::size_t i = 0; i < data.size(); ++i) {
        if (!votes) { candidate = i; votes = 1; }
        else if (data[i] == data[candidate]) ++votes;
        else --votes;
    }
    if (!votes) return std::nullopt;
    auto count = std::count(data.begin(), data.end(), data[candidate]);
    if (static_cast<std::size_t>(count) <= data.size() / 2) return std::nullopt;
    return candidate;
}

} // namespace kaede::algo
