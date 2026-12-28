// collections.hpp 提供最小值栈、聚合队列、中位数集合和可回滚并查集。
// collections.hpp provides a minimum stack, an aggregation queue, a median set, and rollback
// union-find.

#pragma once

#include <kaede/result.hpp>
#include <cstddef>
#include <functional>
#include <iterator>
#include <memory>
#include <numeric>
#include <optional>
#include <set>
#include <utility>
#include <vector>

namespace kaede::collections {

// 支持均摊或最坏 O(1) 最小值查询的栈。
// Stack supporting O(1) minimum queries under Compare.
template<class T, class Compare = std::less<>>
class min_stack {
    // min_stack 内部栈帧：元素值及最优下标。
    // Internal stack frame holding value and index best.
    struct entry {
        T value;
        std::size_t best;
    };
    std::vector<entry> items_;
    Compare before_;

public:
    explicit min_stack(Compare before = {}) : before_(std::move(before)) {}

    bool empty() const noexcept { return items_.empty(); }
    std::size_t size() const noexcept { return items_.size(); }

    // 返回栈顶元素只读指针。
    // Returns pointer to top element or nullptr.
    const T* top() const {
        return empty() ? nullptr : std::addressof(items_.back().value);
    }

    // 返回当前栈内最小元素只读指针。
    // Returns pointer to current minimum or nullptr.
    const T* minimum() const {
        return empty() ? nullptr : std::addressof(items_[items_.back().best].value);
    }

    // 压入元素并更新前缀最优下标。
    // Pushes a value and updates prefix best index.
    void push(T value) {
        auto best = size();
        if (!empty() && !before_(value, *minimum())) best = items_.back().best;
        items_.push_back({std::move(value), best});
    }

    // 弹出并返回栈顶元素。
    // Pops and returns top value.
    std::optional<T> pop() {
        if (empty()) return std::nullopt;
        T value = std::move(items_.back().value);
        items_.pop_back();
        return value;
    }
};

// 支持任意可结合操作（无需交换律或单位元）的滑窗折叠队列。
// Two-stack queue folding an associative operation without requiring commutativity or identity.
//
// Two stacks with opposite fold directions. Combine must be associative,
// but need not commute or have an identity. T is copyable.
template<class T, class Combine>
class fold_queue {
    // fold_queue 内部节点：元素值及对应半边聚合值。
    // Internal entry pairing element with running directional fold.
    struct entry { T value, aggregate; };
    std::vector<entry> incoming_, outgoing_;
    Combine combine_;

    // 私有方法：出栈为空时将进栈逆序搬移并重算后缀聚合。
    // Private helper reversing incoming_ into outgoing_ with suffix folds.
    void prepare() {
        if (!outgoing_.empty() || incoming_.empty()) return;
        std::vector<entry> pending;
        pending.reserve(incoming_.size());
        for (auto it = incoming_.rbegin(); it != incoming_.rend(); ++it) {
            const auto& x = it->value;
            auto aggregate = pending.empty() ? x : combine_(x, pending.back().aggregate);
            pending.push_back({x, std::move(aggregate)});
        }
        outgoing_.swap(pending);
        incoming_.clear();
    }

public:
    explicit fold_queue(Combine combine = {}) : combine_(std::move(combine)) {}

    std::size_t size() const noexcept { return incoming_.size() + outgoing_.size(); }
    bool empty() const noexcept { return incoming_.empty() && outgoing_.empty(); }

    // 入队元素并按 combine_(prev, value) 更新进栈聚合。
    // Enqueues value and updates incoming fold.
    void push(T value) {
        auto aggregate = incoming_.empty() ? value : combine_(incoming_.back().aggregate, value);
        incoming_.push_back({std::move(value), std::move(aggregate)});
    }

    // 返回队头元素只读指针。
    // Returns pointer to front element or nullptr.
    const T* front() const {
        if (!outgoing_.empty()) return std::addressof(outgoing_.back().value);
        return incoming_.empty() ? nullptr : std::addressof(incoming_.front().value);
    }

    // 弹出队头元素。
    // Dequeues and returns the front element.
    std::optional<T> pop() {
        prepare();
        if (outgoing_.empty()) return std::nullopt;
        T value = std::move(outgoing_.back().value);
        outgoing_.pop_back();
        return value;
    }

    // 查询当前队列所有元素按入队顺序的结合结果。
    // Returns associative fold of all queued items.
    std::optional<T> fold() const {
        if (empty()) return std::nullopt;
        if (outgoing_.empty()) return incoming_.back().aggregate;
        if (incoming_.empty()) return outgoing_.back().aggregate;
        return combine_(outgoing_.back().aggregate, incoming_.back().aggregate);
    }
};

// 维护可重复多重集的实时下/上中位数。
// Dual-multiset tracker for exact lower and upper medians.
//
// Maintain two sorted halves. Reporting the two middle values separately
// works for nonnumeric keys and avoids overflow for large integer keys.
template<class T, class Compare = std::less<>>
class median_set {
    using half = std::multiset<T, Compare>;
    half lower_, upper_;

    // 私有方法：在 lower_ 与 upper_ 间转移节点以恢复大小平衡。
    // Private helper rebalancing halves via node extraction.
    void balance() {
        if (lower_.size() > upper_.size() + 1)
            upper_.insert(lower_.extract(std::prev(lower_.end())));
        else if (lower_.size() < upper_.size())
            lower_.insert(upper_.extract(upper_.begin()));
    }

public:
    explicit median_set(Compare before = {}) : lower_(before), upper_(before) {}
    std::size_t size() const noexcept { return lower_.size() + upper_.size(); }
    bool empty() const noexcept { return lower_.empty(); }

    // 返回下中位数指针（*lower_.rbegin()）。
    // Returns pointer to lower median or nullptr.
    const T* lower_median() const {
        return empty() ? nullptr : std::addressof(*lower_.rbegin());
    }

    // 返回上中位数指针（奇数规模时等同下中位）。
    // Returns pointer to upper median (equals lower when size is odd).
    const T* upper_median() const {
        if (empty() || lower_.size() != upper_.size()) return lower_median();
        return std::addressof(*upper_.begin());
    }

    // 向多重集插入元素并再平衡。
    // Inserts an element and rebalances halves.
    void insert(T value) {
        if (empty() || lower_.key_comp()(value, *lower_.rbegin())) lower_.insert(std::move(value));
        else upper_.insert(std::move(value));
        balance();
    }

    // 删除与 key 等价的一个元素（若存在）并再平衡。
    // Removes one matching element and rebalances.
    bool erase_one(const T& key) {
        auto it = lower_.find(key);
        if (it != lower_.end()) lower_.erase(it);
        else {
            auto other = upper_.find(key);
            if (other == upper_.end()) return false;
            upper_.erase(other);
        }
        balance();
        return true;
    }
};

// 支持按历史深度撤销合并操作的不相交集合。
// Undoable DSU using union by size without path compression.
//
// A snapshot is a depth in this set's current history. Only successful
// merges add a record. Union by size keeps paths short without compression.
class rollback_dsu {
    // rollback_dsu 撤销日志条目。
    // Undo log entry recording merged (child, parent).
    struct change { std::size_t child, parent; };
    std::vector<std::size_t> parent_, sizes_;
    std::vector<change> history_;

    // 私有只读找根循环。
    // Private read-only parent climb to component root.
    std::size_t root(std::size_t v) const {
        while (parent_[v] != v) v = parent_[v];
        return v;
    }

public:
    // 构造包含 n 个孤立元素的可回滚并查集。
    // Initializes n singleton sets.
    explicit rollback_dsu(std::size_t n) : parent_(n), sizes_(n, 1) {
        std::iota(parent_.begin(), parent_.end(), std::size_t{0});
    }

    std::size_t size() const noexcept { return parent_.size(); }
    std::size_t components() const noexcept { return size() - history_.size(); }
    std::size_t snapshot() const noexcept { return history_.size(); }

    // 查询 v 所在集合代表元。
    // Returns root of v's component.
    result<std::size_t> find(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return root(v);
    }

    // 查询 v 所在连通块大小。
    // Returns size of v's component.
    result<std::size_t> component_size(std::size_t v) const {
        if (v >= size()) return errc::invalid_argument;
        return sizes_[root(v)];
    }

    // 判定 a 与 b 是否同属一集合。
    // Checks whether a and b share a component.
    result<bool> connected(std::size_t a, std::size_t b) const {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        return root(a) == root(b);
    }

    // 按大小合并两集合并记录历史。
    // Unites sets by size and pushes an undo record if merged.
    result<bool> unite(std::size_t a, std::size_t b) {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        a = root(a);
        b = root(b);
        if (a == b) return false;
        if (sizes_[a] < sizes_[b]) std::swap(a, b);
        history_.push_back({b, a});
        parent_[b] = a;
        sizes_[a] += sizes_[b];
        return true;
    }

    // 撤销最近一次真实合并。
    // Undoes the most recent successful merge.
    bool undo() {
        if (history_.empty()) return false;
        const auto last = history_.back();
        history_.pop_back();
        parent_[last.child] = last.child;
        sizes_[last.parent] -= sizes_[last.child];
        return true;
    }

    // 将历史栈回退到之前捕获的 snapshot() 深度。
    // Rewinds history back to snapshot depth.
    result<void> rollback(std::size_t depth) {
        if (depth > snapshot()) return errc::invalid_argument;
        while (snapshot() > depth) undo();
        return {};
    }
};

} // namespace kaede::collections
