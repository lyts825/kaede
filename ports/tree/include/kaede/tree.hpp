// tree.hpp 提供支持秩查询的 AVL 有序集合和二进制提升祖先表。
// tree.hpp provides an AVL ordered set with rank queries and a binary-lifting ancestor table.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <functional>
#include <memory>
#include <utility>
#include <vector>

namespace kaede::tree {

// 增广子树规模的 AVL 有序唯一集合。
// Order-statistic AVL set tracking subtree counts.
//
// An AVL tree augmented with subtree sizes. No copies of the key are needed.
template<class Key, class Compare = std::less<>>
class ordered_set {
    struct node;
    using link = std::unique_ptr<node>;
    // AVL 内部节点：键、左右子指针、子树规模与高度。
    // Internal AVL node with key, children, count, and height.
    struct node {
        Key key;
        link left, right;
        std::size_t count = 1;
        int height = 1;

        // 节点移动构造。
        // Constructs leaf node by moving value.
        explicit node(Key value) : key(std::move(value)) {}
    };

    Compare before_;
    link root_;

    // 空安全读取子树节点数。
    // Null-safe subtree count getter.
    static std::size_t count(const link& p) { return p ? p->count : 0; }
    // 空安全读取子树高度。
    // Null-safe subtree height getter.
    static int level(const link& p) { return p ? p->height : 0; }
    // 计算节点平衡因子 height(left) - height(right)。
    // Computes AVL balance factor height(left) - height(right).
    static int balance(const link& p) { return level(p->left) - level(p->right); }

    // 更新节点 count 与 height。
    // Recomputes count and height from children.
    static void refresh(const link& p) {
        p->count = 1 + count(p->left) + count(p->right);
        p->height = 1 + (std::max)(level(p->left), level(p->right));
    }

    // AVL 左旋并刷新两节点增广量。
    // Left rotation refreshing both rotated nodes.
    static void rotate_left(link& p) {
        auto pivot = std::move(p->right);
        p->right = std::move(pivot->left);
        refresh(p);
        pivot->left = std::move(p);
        refresh(pivot);
        p = std::move(pivot);
    }

    // AVL 右旋并刷新两节点增广量。
    // Right rotation refreshing both rotated nodes.
    static void rotate_right(link& p) {
        auto pivot = std::move(p->left);
        p->left = std::move(pivot->right);
        refresh(p);
        pivot->right = std::move(p);
        refresh(pivot);
        p = std::move(pivot);
    }

    // 刷新并按 LL/LR/RR/RL 情况执行旋转恢复平衡。
    // Refreshes and applies LL/LR/RR/RL rotations if |bf| > 1.
    static void rebalance(link& p) {
        refresh(p);
        if (balance(p) > 1) {
            if (balance(p->left) < 0) rotate_left(p->left);
            rotate_right(p);
        } else if (balance(p) < -1) {
            if (balance(p->right) > 0) rotate_right(p->right);
            rotate_left(p);
        }
    }

    // 私有摘除并返还子树最小节点（中序后继）。
    // Private extraction of leftmost node in a subtree.
    static link detach_first(link& p) {
        if (!p->left) {
            auto first = std::move(p);
            p = std::move(first->right);
            return first;
        }
        auto first = detach_first(p->left);
        rebalance(p);
        return first;
    }

    // 私有递归插入（去重，重复不移动原键）。
    // Private recursive unique insertion.
    bool insert_at(link& p, Key& key) {
        if (!p) {
            p = std::make_unique<node>(std::move(key));
            return true;
        }
        const bool left = before_(key, p->key);
        if (!left && !before_(p->key, key)) return false;
        if (!insert_at(left ? p->left : p->right, key)) return false;
        rebalance(p);
        return true;
    }

    // 私有递归删除（双子节点用后继节点替换）。
    // Private recursive deletion using successor replacement.
    bool erase_at(link& p, const Key& key) {
        if (!p) return false;
        if (before_(key, p->key)) {
            if (!erase_at(p->left, key)) return false;
        } else if (before_(p->key, key)) {
            if (!erase_at(p->right, key)) return false;
        } else {
            auto removed = std::move(p);
            if (!removed->left || !removed->right) {
                p = std::move(removed->left ? removed->left : removed->right);
                return true;
            }
            p = detach_first(removed->right);
            p->left = std::move(removed->left);
            p->right = std::move(removed->right);
        }
        rebalance(p);
        return true;
    }

public:
    explicit ordered_set(Compare before = {}) : before_(std::move(before)) {}

    std::size_t size() const noexcept { return count(root_); }
    bool empty() const noexcept { return !root_; }
    int height() const noexcept { return level(root_); }

    // 向集合插入唯一键。
    // Inserts key if not already present.
    bool insert(Key key) { return insert_at(root_, key); }
    // 从集合删除键。
    // Erases key if present.
    bool erase(const Key& key) { return erase_at(root_, key); }
    // 释放整棵树。
    // Clears all nodes.
    void clear() noexcept { root_.reset(); }

    // 查找首个 >= key 的键指针。
    // Returns pointer to smallest key >= key, or nullptr.
    const Key* lower_bound(const Key& key) const {
        const Key* best = nullptr;
        for (auto p = root_.get(); p; ) {
            if (before_(p->key, key)) p = p->right.get();
            else {
                best = &p->key;
                p = p->left.get();
            }
        }
        return best;
    }

    // 判断等价键是否存在。
    // Tests membership using lower_bound.
    bool contains(const Key& key) const {
        auto p = lower_bound(key);
        return p && !before_(key, *p);
    }

    // 统计严格小于 key 的元素个数（即使 key 不在集合中）。
    // Counts keys strictly preceding key (works for absent keys).
    //
    // Number of keys strictly before key, including for a missing key.
    std::size_t rank(const Key& key) const {
        std::size_t index = 0;
        for (auto p = root_.get(); p; ) {
            if (before_(p->key, key)) {
                index += 1 + count(p->left);
                p = p->right.get();
            } else p = p->left.get();
        }
        return index;
    }

    // 返回按序第 index（0-based）个键指针。
    // Returns pointer to the index-th smallest key or nullptr.
    const Key* select(std::size_t index) const {
        for (auto p = root_.get(); p; ) {
            const auto left = count(p->left);
            if (index == left) return &p->key;
            if (index < left) p = p->left.get();
            else {
                index -= left + 1;
                p = p->right.get();
            }
        }
        return nullptr;
    }
};

// 基于二进制倍增表的有根树祖先与 LCA 查询索引。
// Binary-lifting table over a rooted tree given by a parent array.
class ancestor_table {
    std::vector<std::size_t> depths_;
    std::vector<std::vector<std::size_t>> up_;
    std::size_t root_ = 0;
    ancestor_table() = default;

    // 私有倍增上跳函数。
    // Private binary-lifting jump by steps edges.
    std::size_t lift(std::size_t v, std::size_t steps) const {
        for (std::size_t i = 0; steps; steps >>= 1, ++i)
            if (steps & 1) v = up_[i][v];
        return v;
    }

public:
    // 由父数组（唯一根 parents[r] == r）校验并构建倍增表。
    // Validates single-root acyclicity via BFS and builds binary-lifting table.
    //
    // Each node has one parent. The unique root is its own parent.
    static result<ancestor_table> build(std::vector<std::size_t> parents) {
        const auto n = parents.size();
        if (!n) return errc::invalid_argument;
        ancestor_table out;
        out.depths_.resize(n);
        std::vector<std::vector<std::size_t>> children(n);
        std::vector<std::size_t> order;
        for (std::size_t v = 0; v < n; ++v) {
            const auto p = parents[v];
            if (p >= n) return errc::invalid_argument;
            if (v == p) order.push_back(v);
            else children[p].push_back(v);
        }
        if (order.size() != 1) return errc::invalid_data;
        out.root_ = order.front();
        for (std::size_t i = 0; i < order.size(); ++i) {
            const auto v = order[i];
            for (auto child : children[v]) {
                out.depths_[child] = out.depths_[v] + 1;
                order.push_back(child);
            }
        }
        if (order.size() != n) return errc::invalid_data;
        out.up_.push_back(std::move(parents));
        for (auto max_depth = out.depths_[order.back()]; max_depth > 1; max_depth >>= 1) {
            const auto& prev = out.up_.back();
            std::vector<std::size_t> next(n);
            for (std::size_t v = 0; v < n; ++v) next[v] = prev[prev[v]];
            out.up_.push_back(std::move(next));
        }
        return out;
    }

    std::size_t size() const noexcept { return depths_.size(); }
    std::size_t root() const noexcept { return root_; }

    // 查询节点深度（根深度为 0）。
    // Returns depth of vertex v (0 at root).
    result<std::size_t> depth(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return depths_[v];
    }

    // 查询 v 向上 steps 步的祖先。
    // Returns the steps-th ancestor of v.
    result<std::size_t> ancestor(std::size_t v, std::size_t steps) const {
        if (v >= size()) return errc::invalid_argument;
        if (steps > depths_[v]) return errc::not_found;
        return lift(v, steps);
    }

    // 求两节点最近公共祖先。
    // Computes lowest common ancestor via binary lifting.
    result<std::size_t> lca(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        if (depths_[a] < depths_[b]) std::swap(a, b);
        a = lift(a, depths_[a] - depths_[b]);
        if (a == b) return a;
        for (auto i = up_.size(); i > 0; --i) {
            const auto& row = up_[i - 1];
            if (row[a] != row[b]) {
                a = row[a];
                b = row[b];
            }
        }
        return up_[0][a];
    }

    // 求两节点间树上边数距离。
    // Computes hop distance (d[a]-d[l]) + (d[b]-d[l]).
    result<std::size_t> distance(std::size_t a, std::size_t b) const {
        auto common = lca(a, b);
        if (!common) return common.error();
        return (depths_[a] - depths_[*common]) + (depths_[b] - depths_[*common]);
    }
};

} // namespace kaede::tree
