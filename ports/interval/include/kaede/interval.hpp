// interval.hpp 提供持久化数组、惰性线段树和波列矩阵，用于区间查询。
// interval.hpp provides persistent arrays, lazy segment trees, and wavelet matrices for range
// queries.

#pragma once

#include <kaede/algo.hpp>
#include <kaede/number.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <memory>
#include <optional>
#include <utility>
#include <vector>

namespace kaede::interval {

// 不可变可持久化数组，拷贝共享全树，修改仅新建根到叶路径。
// Immutable persistent array sharing structure via shared_ptr<const node>.
//
// A copy shares all nodes. A write creates only a root-to-leaf path.
template<class T>
class persistent_array {
    struct node;
    using link = std::shared_ptr<const node>;
    // 内部树节点（分支存左右子指针，叶存 optional<T>）。
    // Internal or leaf node holding children or optional<T>.
    struct node {
        link left, right;
        std::optional<T> value;
        // 构造叶子节点。
        // Leaf-node constructor.
        explicit node(T x) : value(std::move(x)) {}
        // 构造内部节点。
        // Branch-node constructor.
        node(link a, link b) : left(std::move(a)), right(std::move(b)) {}
    };

    link root_;
    std::size_t size_;

    // 私有构造：由新根与长度包装新版本。
    // Private constructor wrapping an updated root link.
    persistent_array(link root, std::size_t n) : root_(std::move(root)), size_(n) {}

    // 私有递归建树。
    // Private balanced tree builder over [l, r).
    static link build(const std::vector<T>& values, std::size_t l, std::size_t r) {
        if (l == r) return {};
        if (r - l == 1) return std::make_shared<node>(values[l]);
        const auto m = l + (r - l) / 2;
        return std::make_shared<node>(build(values, l, m), build(values, m, r));
    }

    // 私有路径拷贝单点更新。
    // Private path-copying single-index replacement.
    static link replace(const link& p, std::size_t l, std::size_t r, std::size_t i, T&& value) {
        if (r - l == 1) return std::make_shared<node>(std::move(value));
        const auto m = l + (r - l) / 2;
        if (i < m)
            return std::make_shared<node>(replace(p->left, l, m, i, std::move(value)), p->right);
        return std::make_shared<node>(p->left, replace(p->right, m, r, i, std::move(value)));
    }

public:
    // 由初始向量构建第 0 版持久化数组。
    // Builds initial version from values.
    explicit persistent_array(const std::vector<T>& values)
        : root_(build(values, 0, values.size())), size_(values.size()) {}

    std::size_t size() const noexcept { return root_ ? size_ : 0; }

    // 迭代下探读取版本内下标 i 的值拷贝。
    // Iterative descent reading element i.
    result<T> get(std::size_t i) const {
        if (i >= size()) return errc::invalid_argument;
        std::size_t l = 0, r = size();
        auto p = root_.get();
        while (r - l > 1) {
            const auto m = l + (r - l) / 2;
            if (i < m) {
                r = m;
                p = p->left.get();
            } else {
                l = m;
                p = p->right.get();
            }
        }
        return *p->value;
    }

    // 生成下标 i 被更新的新版本，原版本保持不变。
    // Returns a new version with index i replaced, leaving *this untouched.
    result<persistent_array> set(std::size_t i, T value) const {
        if (i >= size()) return errc::invalid_argument;
        return persistent_array(replace(root_, 0, size(), i, std::move(value)), size());
    }
};

// 区间最值对：minimum 与 maximum。
// Pair of int64_t minimum and maximum.
struct extremes {
    std::int64_t minimum, maximum;
};

// 紧凑先序布局的双懒标记（区间赋值+区间加）极值线段树。
// Preorder-compact 2n-1 lazy segment tree for range assign/add, extremes, and threshold search.
class lazy_tree {
    using i64 = std::int64_t;
    using u64 = std::uint64_t;

    // 懒标记：赋值或模 2^64 平移。
    // Pending tag representing either assignment or modular translation.
    //
    // A pending operation is either an assignment or a translation. A series
    // of valid translations can span more than INT64_MAX, so compose the
    // offsets modulo 2^64. Individual values are checked before each write.
    struct change { bool assign = false; u64 bits = 0; };
    // 线段树节点：子树极值与待下推操作。
    // Segment tree node holding extremes and pending tag.
    struct node { extremes limits{}; change pending; };
    std::vector<node> nodes_;

    // 复合先后两个懒操作。
    // Composes an earlier tag followed by a later tag.
    static change compose(change earlier, change later) {
        if (later.assign) return later;
        return {earlier.assign, earlier.bits + later.bits};
    }

    // 将懒标记作用于单值并安全转换回二补码 int64_t。
    // Applies tag modulo 2^64 and safely converts back to int64_t.
    static i64 apply(i64 value, change op) {
        const u64 bits = op.assign ? op.bits : static_cast<u64>(value) + op.bits;
        if (bits <= static_cast<u64>((std::numeric_limits<i64>::max)())) return static_cast<i64>(bits);
        return -1 - static_cast<i64>(~bits);
    }

    // 合并左右子区间极值。
    // Merges two extremes pairs.
    static extremes combine(extremes a, extremes b) {
        return {(std::min)(a.minimum, b.minimum), (std::max)(a.maximum, b.maximum)};
    }

    // 先序节点描述符：{id, l, r}。
    // Preorder node descriptor {id, l, r}.
    //
    // Preorder layout: the left subtree contains exactly 2 * (mid - l) - 1 nodes.
    struct segment {
        std::size_t id, l, r;
        // 计算区间中点。
        // Computes interval midpoint l + (r-l)/2.
        std::size_t mid() const { return l + (r - l) / 2; }
        // 返回左子节点描述符。
        // Returns left child descriptor {id+1, l, mid}.
        segment left() const { return {id + 1, l, mid()}; }
        // 返回右子节点描述符。
        // Returns right child descriptor {id+2*(mid-l), mid, r}.
        segment right() const { return {id + 2 * (mid() - l), mid(), r}; }
    };

    // 由左右孩子刷新父节点极值。
    // Recomputes nodes_[s.id].limits from children.
    void pull(segment s) {
        nodes_[s.id].limits = combine(nodes_[s.left().id].limits, nodes_[s.right().id].limits);
    }

    // 递归建树初始化叶极值并回溯合并。
    // Recursively initializes leaves and internal extremes.
    void build(segment s, const std::vector<i64>& data) {
        if (s.r - s.l == 1) {
            nodes_[s.id].limits = {data[s.l], data[s.l]};
            return;
        }
        build(s.left(), data);
        build(s.right(), data);
        pull(s);
    }

    // 将操作直接应用到节点极值并复合至其 pending。
    // Updates node limits and composes op into its pending tag.
    void change_node(std::size_t id, change op) {
        auto& p = nodes_[id];
        p.limits = {apply(p.limits.minimum, op), apply(p.limits.maximum, op)};
        p.pending = compose(p.pending, op);
    }

    // 区间修改递归并在部分覆盖时下推懒标记。
    // Recursive range update with lazy push on partial overlap.
    void update(segment s, std::size_t l, std::size_t r, change op) {
        if (l <= s.l && s.r <= r) {
            change_node(s.id, op);
            return;
        }
        auto& pending = nodes_[s.id].pending;
        if (pending.assign || pending.bits) {
            change_node(s.left().id, pending);
            change_node(s.right().id, pending);
            pending = {};
        }
        if (l < s.mid()) update(s.left(), l, r, op);
        if (r > s.mid()) update(s.right(), l, r, op);
        pull(s);
    }

    // 只读区间极值查询，沿途携带复合标签但不写回节点。
    // Const range-extremes query carrying composed tags down without mutating nodes.
    //
    // Read-only queries carry the newer operations down, without pushing.
    extremes query(segment s, std::size_t l, std::size_t r, change later) const {
        const auto& p = nodes_[s.id];
        if (l <= s.l && s.r <= r)
            return {apply(p.limits.minimum, later), apply(p.limits.maximum, later)};
        auto op = compose(p.pending, later);
        if (r <= s.mid()) return query(s.left(), l, r, op);
        if (l >= s.mid()) return query(s.right(), l, r, op);
        return combine(query(s.left(), l, r, op), query(s.right(), l, r, op));
    }

    // 线段树二分查找 [l, r) 中首个 >= x 的下标。
    // Tree walk finding first index in [l, r) with value >= x.
    std::size_t first(segment s, std::size_t l, std::size_t r, i64 x, change later) const {
        const auto& p = nodes_[s.id];
        if (s.r <= l || r <= s.l || apply(p.limits.maximum, later) < x) return size();
        if (s.r - s.l == 1) return s.l;
        const auto op = compose(p.pending, later);
        auto at = first(s.left(), l, r, x, op);
        return at < size() ? at : first(s.right(), l, r, x, op);
    }

public:
    // 由初始序列构造懒标记线段树。
    // Builds a lazy tree from data (supports empty vector).
    explicit lazy_tree(const std::vector<i64>& data) {
        if (data.empty()) return;
        nodes_.resize(data.size() * 2 - 1);
        build({0, 0, data.size()}, data);
    }

    std::size_t size() const noexcept { return (nodes_.size() + 1) / 2; }

    // 查询半开非空区间 [first, last) 的最小/最大值。
    // Queries min/max over non-empty [first, last).
    result<extremes> bounds(std::size_t first, std::size_t last) const {
        if (first >= last || last > size()) return errc::invalid_argument;
        return query({0, 0, size()}, first, last, {});
    }

    // 将 [first, last) 全部赋值为 value。
    // Assigns value to all elements in [first, last).
    result<void> assign(std::size_t first, std::size_t last, i64 value) {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first < last) update({0, 0, size()}, first, last, {true, static_cast<u64>(value)});
        return {};
    }

    // 将 [first, last) 全部加上 delta（事前校验最值防溢出）。
    // Adds delta to [first, last) after checking worst-case extreme against overflow.
    result<void> add(std::size_t first, std::size_t last, i64 delta) {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last || !delta) return {};
        const auto limits = query({0, 0, size()}, first, last, {});
        const auto worst = delta > 0 ? limits.maximum : limits.minimum;
        if (!number::checked_add(worst, delta)) return errc::too_large;
        update({0, 0, size()}, first, last, {false, static_cast<u64>(delta)});
        return {};
    }

    // 查找 [l, r) 中首个 >= threshold 的下标。
    // Finds first index in [l, r) with value >= threshold.
    result<std::size_t> first_at_least(std::size_t l, std::size_t r, i64 threshold) const {
        if (l > r || r > size()) return errc::invalid_argument;
        if (l == r) return errc::not_found;
        auto index = first({0, 0, size()}, l, r, threshold, {});
        if (index == size()) return errc::not_found;
        return index;
    }
};

// 静态序列小波矩阵（先坐标压缩再逐位稳定划分）。
// Static wavelet matrix over coordinate-compressed values.
//
// Coordinate compression lets each level stably partition the next rank bit.
// At most ceil(log2(distinct values)) levels are needed.
template<class T, class Compare = std::less<>>
class wavelet_matrix {
    // 小波矩阵单层位前缀 0 计数数组。
    // One wavelet level storing prefix counts of zero bits.
    struct level {
        std::vector<std::size_t> zeros;
        // 计算下标 pos 在该层被分到 1 区的映射位置。
        // Computes mapped offset in the 1-bucket at pos.
        std::size_t one(std::size_t pos) const { return zeros.back() + pos - zeros[pos]; }
    };
    Compare before_;
    std::vector<T> keys_;
    std::vector<level> levels_;
    std::size_t n_;

    // 私有方法：统计 [l, r) 中压缩排名严格小于 rank 的元素数。
    // Private count of elements in [l, r) with compressed rank < rank.
    std::size_t less(std::size_t l, std::size_t r, std::size_t rank) const {
        if (rank == keys_.size()) return r - l;
        std::size_t total = 0, bit = levels_.size();
        for (const auto& layer : levels_) {
            --bit;
            if ((rank >> bit) & 1) {
                total += layer.zeros[r] - layer.zeros[l];
                l = layer.one(l);
                r = layer.one(r);
            } else {
                l = layer.zeros[l];
                r = layer.zeros[r];
            }
        }
        return total;
    }

public:
    explicit wavelet_matrix(const std::vector<T>& data, Compare before = {})
        : before_(std::move(before)), n_(data.size()) {
        auto compressed = algo::compress(data, before_);
        keys_ = std::move(compressed.keys);
        if (keys_.size() < 2) return;
        std::vector<std::size_t> next(n_);
        unsigned bits = 0;
        for (auto k = keys_.size() - 1; k; k >>= 1) ++bits;
        while (bits) {
            const auto mask = std::size_t{1} << --bits;
            level layer;
            layer.zeros.resize(n_ + 1);
            for (std::size_t i = 0; i < n_; ++i)
                layer.zeros[i + 1] = layer.zeros[i] + !(compressed.ranks[i] & mask);
            auto low = std::size_t{0}, high = layer.zeros.back();
            for (auto v : compressed.ranks) next[(v & mask) ? high++ : low++] = v;
            compressed.ranks.swap(next);
            levels_.push_back(std::move(layer));
        }
    }

    std::size_t size() const noexcept { return keys_.empty() ? 0 : n_; }

    // 查询 [l, r) 中第 k（0-based）小元素。
    // Returns the k-th smallest element in [l, r) (0-based).
    result<T> kth(std::size_t l, std::size_t r, std::size_t k) const {
        if (l > r || r > size() || k >= r - l) return errc::invalid_argument;
        std::size_t rank = 0;
        for (const auto& layer : levels_) {
            const auto count = layer.zeros[r] - layer.zeros[l];
            rank <<= 1;
            if (k < count) {
                l = layer.zeros[l];
                r = layer.zeros[r];
            } else {
                ++rank;
                k -= count;
                l = layer.one(l);
                r = layer.one(r);
            }
        }
        return keys_[rank];
    }

    // 统计 [l, r) 中严格小于 key 的元素个数。
    // Counts elements in [l, r) strictly less than key.
    result<std::size_t> count_less(std::size_t l, std::size_t r, const T& key) const {
        if (l > r || r > size()) return errc::invalid_argument;
        auto it = std::lower_bound(keys_.begin(), keys_.end(), key, before_);
        return less(l, r, static_cast<std::size_t>(it - keys_.begin()));
    }

    // 统计 [l, r) 中与 key 等价元素的出现次数。
    // Counts occurrences of key in [l, r).
    result<std::size_t> frequency(std::size_t l, std::size_t r, const T& key) const {
        if (l > r || r > size()) return errc::invalid_argument;
        auto it = std::lower_bound(keys_.begin(), keys_.end(), key, before_);
        if (it == keys_.end() || before_(key, *it)) return std::size_t{0};
        auto rank = static_cast<std::size_t>(it - keys_.begin());
        return less(l, r, rank + 1) - less(l, r, rank);
    }
};

} // namespace kaede::interval
