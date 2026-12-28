// sequence.hpp 以隐式树堆维护可插入、删除、翻转和拼接的序列。
// sequence.hpp maintains an editable sequence with an implicit treap supporting insertion, erasure,
// reversal, and splicing.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <memory>
#include <utility>
#include <vector>

namespace kaede::sequence {

// 支持区间反转/移动/拆分/拼接的隐式 AVL 序列。
// Implicit AVL tree supporting rope-like edits and lazy reversals.
//
// Implicit AVL tree. Subtree sizes are the keys. Reversal swaps the two
// children now and defers reversing each child until a structural change.
template<class T>
class indexed_sequence {
    struct node;
    using link = std::unique_ptr<node>;
    // 内部树节点：值、左右子、子树大小、高度与懒反转标记。
    // Tree node holding value, children, count, height, and reversed.
    struct node {
        T value;
        link left, right;
        std::size_t count = 1;
        int height = 1;
        bool reversed = false;
        // 节点移动构造函数。
        // Moves value into a singleton leaf node.
        explicit node(T value) : value(std::move(value)) {}
    };
    link root_;

    // 空安全的子树元素计数。
    // Null-safe subtree size helper.
    static std::size_t size_of(const link& p) { return p ? p->count : 0; }
    // 空安全的子树高度。
    // Null-safe subtree height helper.
    static int height(const link& p) { return p ? p->height : 0; }
    // 从左右子树重新计算 count 与 height。
    // Recomputes count and height from children.
    static void refresh(const link& p) {
        p->count = size_of(p->left) + size_of(p->right) + 1;
        p->height = (std::max)(height(p->left), height(p->right)) + 1;
    }
    // 立即交换左右子指针并翻转懒标记。
    // Swaps children and toggles lazy reversed flag.
    static void flip(const link& p) {
        if (!p) return;
        p->left.swap(p->right);
        p->reversed = !p->reversed;
    }
    // 将节点懒反转标记下推至左右子节点。
    // Propagates lazy reversed flag to children.
    static void push(const link& p) {
        if (!p->reversed) return;
        flip(p->left);
        flip(p->right);
        p->reversed = false;
    }

    // AVL 左旋（旋转前下推右子反转标志）。
    // Left AVL rotation pushing right child first.
    static void rotate_left(link& p) {
        auto top = std::move(p->right);
        push(top);
        p->right = std::move(top->left);
        refresh(p);
        top->left = std::move(p);
        refresh(top);
        p = std::move(top);
    }
    // AVL 右旋（旋转前下推左子反转标志）。
    // Right AVL rotation pushing left child first.
    static void rotate_right(link& p) {
        auto top = std::move(p->left);
        push(top);
        p->left = std::move(top->right);
        refresh(p);
        top->right = std::move(p);
        refresh(top);
        p = std::move(top);
    }
    // 根据高度差执行 LL/LR/RR/RL 单或双旋恢复 AVL 平衡。
    // Restores AVL height invariant via LL/LR/RR/RL rotations.
    static void balance(link& p) {
        refresh(p);
        if (height(p->left) > height(p->right) + 1) {
            push(p->left);
            if (height(p->left->left) < height(p->left->right)) rotate_left(p->left);
            rotate_right(p);
        } else if (height(p->right) > height(p->left) + 1) {
            push(p->right);
            if (height(p->right->left) > height(p->right->right)) rotate_right(p->right);
            rotate_left(p);
        }
    }

    // 按高度合并两树及枢轴单节点（清除枢轴遗留反转位）。
    // AVL join of (a, pivot, b), clearing stale pivot->reversed.
    //
    // Descend the taller spine until the two subtrees fit under the pivot.
    static link join(link a, link pivot, link b) {
        if (height(a) > height(b) + 1) {
            push(a);
            a->right = join(std::move(a->right), std::move(pivot), std::move(b));
            balance(a);
            return a;
        }
        if (height(b) > height(a) + 1) {
            push(b);
            b->left = join(std::move(a), std::move(pivot), std::move(b->left));
            balance(b);
            return b;
        }
        // A singleton split from a reversed run may still carry its flag.
        // Its new children belong to the joined sequence, not that run.
        pivot->reversed = false;
        pivot->left = std::move(a);
        pivot->right = std::move(b);
        refresh(pivot);
        return pivot;
    }
    // 按前 n 个元素将树拆分为两棵独立平衡树。
    // Splits tree into prefix of size n and suffix.
    static std::pair<link, link> split(link p, std::size_t n) {
        if (!n) return {nullptr, std::move(p)};
        if (n == size_of(p)) return {std::move(p), nullptr};
        push(p);
        auto a = std::move(p->left), b = std::move(p->right);
        if (n <= size_of(a)) {
            auto parts = split(std::move(a), n);
            return {std::move(parts.first), join(std::move(parts.second), std::move(p), std::move(b))};
        }
        auto parts = split(std::move(b), n - size_of(a) - 1);
        return {join(std::move(a), std::move(p), std::move(parts.first)), std::move(parts.second)};
    }
    // 拼接两棵任意高度的树。
    // Concatenates two implicit AVL trees.
    static link concat(link a, link b) {
        if (!a) return b;
        if (!b) return a;
        auto parts = split(std::move(b), 1);
        return join(std::move(a), std::move(parts.first), std::move(parts.second));
    }
    // 从 [l, r) 中点递归构建完美平衡树。
    // Builds a perfectly balanced tree from moved vector elements.
    static link build(std::vector<T>& data, std::size_t l, std::size_t r) {
        if (l == r) return {};
        const auto mid = l + (r - l) / 2;
        auto p = std::make_unique<node>(std::move(data[mid]));
        p->left = build(data, l, mid);
        p->right = build(data, mid + 1, r);
        refresh(p);
        return p;
    }
    // 私有摘取子区间 [l, r) 并重拼剩余部分。
    // Private extraction of [l, r), rejoining outer sides.
    link cut(std::size_t l, std::size_t r) {
        auto a = split(std::move(root_), l);
        auto b = split(std::move(a.second), r - l);
        root_ = concat(std::move(a.first), std::move(b.second));
        return std::move(b.first);
    }
    // 私有在 pos 处插回整棵子树。
    // Private insertion of subtree part at pos.
    void paste(std::size_t pos, link part) {
        auto sides = split(std::move(root_), pos);
        root_ = concat(concat(std::move(sides.first), std::move(part)), std::move(sides.second));
    }
    // 私有只读中序遍历（动态合成 backwards 无需下推懒标记）。
    // Private const in-order traversal tracking effective reversal parity.
    template<class Visit>
    static void traverse(const node* p, bool backwards, Visit& visit) {
        if (!p) return;
        const bool next = backwards != p->reversed;
        traverse((backwards ? p->right : p->left).get(), next, visit);
        visit(p->value);
        traverse((backwards ? p->left : p->right).get(), next, visit);
    }

public:
    indexed_sequence() = default;
    // 由初始向量移动构造序列。
    // Builds sequence from moved data.
    explicit indexed_sequence(std::vector<T> data) : root_(build(data, 0, data.size())) {}
    std::size_t size() const noexcept { return size_of(root_); }
    bool empty() const noexcept { return !root_; }

    // 只读按逻辑下标随机访问（不下推懒标记）。
    // Const random-access lookup following effective reversal parity.
    const T* at(std::size_t i) const {
        const node* p = root_.get();
        bool backwards = false;
        while (p) {
            const auto& first = backwards ? p->right : p->left;
            const auto& last = backwards ? p->left : p->right;
            const auto n = size_of(first);
            if (i == n) return std::addressof(p->value);
            backwards = backwards != p->reversed;
            if (i < n) p = first.get();
            else {
                i -= n + 1;
                p = last.get();
            }
        }
        return nullptr;
    }
    // 在位置 pos 插入元素。
    // Inserts value at index pos.
    result<void> insert(std::size_t pos, T value) {
        if (pos > size()) return errc::invalid_argument;
        auto p = std::make_unique<node>(std::move(value));
        auto sides = split(std::move(root_), pos);
        root_ = join(std::move(sides.first), std::move(p), std::move(sides.second));
        return {};
    }
    // 移除并返回位置 pos 的元素。
    // Erases and returns element at pos.
    result<T> erase(std::size_t pos) {
        if (pos >= size()) return errc::invalid_argument;
        auto p = cut(pos, pos + 1);
        return std::move(p->value);
    }
    // 原地懒反转半开子区间 [l, r)。
    // Reverses subrange [l, r) lazily.
    result<void> reverse(std::size_t l, std::size_t r) {
        if (l > r || r > size()) return errc::invalid_argument;
        if (r - l > 1) {
            auto part = cut(l, r);
            flip(part);
            paste(l, std::move(part));
        }
        return {};
    }
    // 剪切 [l, r) 并粘贴到移除后序列的 dest 位置。
    // Moves [l, r) to index dest of the remaining sequence.
    //
    // Destination indexes the remaining sequence after removing [l, r).
    result<void> splice(std::size_t l, std::size_t r, std::size_t dest) {
        if (l > r || r > size() || dest > size() - (r - l)) return errc::invalid_argument;
        if (l != r && dest != l) paste(dest, cut(l, r));
        return {};
    }
    // 在 pos 处一分为二，自身保留前缀并返回后缀序列。
    // Splits off suffix [pos, size()) into a new indexed_sequence.
    result<indexed_sequence> split_off(std::size_t pos) {
        if (pos > size()) return errc::invalid_argument;
        auto parts = split(std::move(root_), pos);
        root_ = std::move(parts.first);
        indexed_sequence rest;
        rest.root_ = std::move(parts.second);
        return rest;
    }
    // 将另一序列零拷贝拼接到当前末尾。
    // Concatenates other onto *this by moving nodes.
    result<void> append(indexed_sequence&& other) {
        if (this == &other) return errc::invalid_argument;
        root_ = concat(std::move(root_), std::move(other.root_));
        return {};
    }
    // 按逻辑顺序只读访问全部元素。
    // Const in-order visit of all elements.
    template<class Visit>
    void for_each(Visit visit) const { traverse(root_.get(), false, visit); }

    // 将当前序列导出为 std::vector<T> 副本。
    // Materializes sequence elements into a vector.
    std::vector<T> values() const {
        std::vector<T> out;
        out.reserve(size());
        for_each([&](const T& v) { out.push_back(v); });
        return out;
    }
};

} // namespace kaede::sequence
