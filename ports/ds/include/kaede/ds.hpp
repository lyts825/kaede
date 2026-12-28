// ds.hpp 提供并查集、带索引的堆、环形队列和 LRU 缓存。
// ds.hpp provides union-find, an indexed heap, a ring queue, and an LRU cache.

#pragma once

#include <kaede/result.hpp>
#include <cstddef>
#include <functional>
#include <list>
#include <memory>
#include <numeric>
#include <optional>
#include <unordered_map>
#include <utility>
#include <vector>

namespace kaede::ds {

// 经典并查集（路径减半 + 按规模合并）。
// Classic DSU with path halving and union by size.
class disjoint_set {
    std::vector<std::size_t> parent_, weights_;
    std::size_t groups_;

    // 私有迭代找根并执行路径减半。
    // Private root lookup with iterative path halving.
    std::size_t root(std::size_t i) {
        while (parent_[i] != i) {
            parent_[i] = parent_[parent_[i]];
            i = parent_[i];
        }
        return i;
    }

public:
    // 初始化 n 个单元素集合。
    // Initializes n singleton components.
    explicit disjoint_set(std::size_t n) : parent_(n), weights_(n, 1), groups_(n) {
        std::iota(parent_.begin(), parent_.end(), std::size_t{0});
    }
    std::size_t size() const noexcept { return parent_.size(); }
    std::size_t components() const noexcept { return groups_; }
    // 查询 i 的代表元。
    // Returns component representative for i.
    result<std::size_t> find(std::size_t i) {
        if (i >= size()) return errc::invalid_argument;
        return root(i);
    }
    // 查询 i 所在分量大小。
    // Returns size of i's component.
    result<std::size_t> component_size(std::size_t i) {
        if (i >= size()) return errc::invalid_argument;
        return weights_[root(i)];
    }
    // 判断 a、b 是否同属一分量。
    // Checks whether a and b are in the same set.
    result<bool> connected(std::size_t a, std::size_t b) {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        return root(a) == root(b);
    }
    // 合并两集合，返回是否实际发生合并。
    // Merges components containing a and b.
    //
    // A successful false means the two elements already belonged together.
    result<bool> unite(std::size_t a, std::size_t b) {
        if (a >= size() || b >= size()) return errc::invalid_argument;
        a = root(a);
        b = root(b);
        if (a == b) return false;
        if (weights_[a] < weights_[b]) std::swap(a, b);
        parent_[b] = a;
        weights_[a] += weights_[b];
        --groups_;
        return true;
    }
};

// 定长 FIFO 环形队列，满时拒写而不覆盖旧数据。
// Fixed-capacity FIFO circular buffer that never overwrites oldest items.
//
// Fixed capacity. A full queue never discards the oldest item.
template<class T>
class ring_queue {
    std::vector<std::optional<T>> slots_;
    std::size_t head_ = 0, count_ = 0;

public:
    // 构造固定容量环形队列。
    // Constructs ring queue with capacity slots.
    explicit ring_queue(std::size_t capacity) : slots_(capacity) {}
    ring_queue(const ring_queue&) = default;
    ring_queue& operator=(const ring_queue&) = default;
    // 移动构造函数，将源队列头指针与计数归零。
    // Move constructor resetting moved-from head and count.
    ring_queue(ring_queue&& other) noexcept
        : slots_(std::move(other.slots_)), head_(std::exchange(other.head_, 0)),
          count_(std::exchange(other.count_, 0)) {}
    ring_queue& operator=(ring_queue&& other) noexcept {
        if (this != &other) {
            slots_ = std::move(other.slots_);
            head_ = std::exchange(other.head_, 0);
            count_ = std::exchange(other.count_, 0);
        }
        return *this;
    }
    std::size_t capacity() const noexcept { return slots_.size(); }
    std::size_t size() const noexcept { return count_; }
    bool empty() const noexcept { return count_ == 0; }
    bool full() const noexcept { return count_ == capacity(); }
    // 获取队头元素只读指针。
    // Returns pointer to front item or nullptr.
    const T* front() const { return empty() ? nullptr : std::addressof(*slots_[head_]); }

    // 队列未满时原地构造元素入队。
    // Emplaces an element at back if not full.
    template<class... Args>
    bool try_emplace(Args&&... args) {
        if (full()) return false;
        slots_[(head_ + count_) % capacity()].emplace(std::forward<Args>(args)...);
        ++count_;
        return true;
    }
    // 拷贝入队重载。
    // Copy-push wrapper delegating to try_emplace.
    bool try_push(const T& value) { return try_emplace(value); }
    // 移动入队重载。
    // Move-push wrapper delegating to try_emplace.
    bool try_push(T&& value) { return try_emplace(std::move(value)); }

    // 弹出队头并析构对应槽位。
    // Dequeues front item and resets its slot.
    std::optional<T> pop() {
        if (empty()) return std::nullopt;
        auto out = std::move(slots_[head_]);
        slots_[head_].reset();
        head_ = (head_ + 1) % capacity();
        --count_;
        return out;
    }
};

// 稠密 ID（[0, capacity)）可更新/删除二叉堆，等权按小 ID 破平。
// Addressable binary heap for dense IDs [0, capacity) with deterministic ID tie-breaking.
//
// Dense IDs in [0, capacity). Equal priorities are ordered by smaller ID.
template<class Priority, class Compare = std::less<Priority>>
class indexed_heap {
public:
    // 堆元素结构体：id 与 priority。
    // Heap item pairing dense id and priority.
    struct entry {
        std::size_t id;
        Priority priority;
    };

private:
    static constexpr std::size_t missing = static_cast<std::size_t>(-1);
    std::vector<entry> heap_;
    std::vector<std::size_t> position_;
    Compare before_;

    std::size_t position(std::size_t id) const noexcept {
        return id < position_.size() ? position_[id] : missing;
    }

    // 私有堆序比较器：优先级优者在前，等权 ID 小者在前。
    // Private comparator ordering by priority then smaller ID.
    bool precedes(std::size_t a, std::size_t b) const {
        const auto& x = heap_[a];
        const auto& y = heap_[b];
        if (before_(x.priority, y.priority)) return true;
        if (before_(y.priority, x.priority)) return false;
        return x.id < y.id;
    }

    // 私有交换两堆槽并同步更新 position_ 反向表。
    // Private swap updating both heap_ and position_.
    void exchange(std::size_t a, std::size_t b) {
        std::swap(heap_[a], heap_[b]);
        position_[heap_[a].id] = a;
        position_[heap_[b].id] = b;
    }

    // 私有上浮或下滤恢复堆序。
    // Private sift-up or sift-down restoring heap property at i.
    void repair(std::size_t i) {
        if (i && precedes(i, (i - 1) / 2)) {
            do {
                const auto p = (i - 1) / 2;
                exchange(i, p);
                i = p;
            } while (i && precedes(i, (i - 1) / 2));
            return;
        }
        while (i < size() / 2) {
            auto child = 2 * i + 1;
            if (child + 1 < size() && precedes(child + 1, child)) ++child;
            if (!precedes(child, i)) break;
            exchange(i, child);
            i = child;
        }
    }

    // 私有按堆位置删除并修复堆。
    // Private removal of heap slot i.
    std::optional<entry> remove(std::size_t i) {
        if (i >= size()) return std::nullopt;
        if (i != size() - 1) exchange(i, size() - 1);
        entry out = std::move(heap_.back());
        heap_.pop_back();
        position_[out.id] = missing;
        if (i < size()) repair(i);
        return out;
    }

public:
    explicit indexed_heap(std::size_t capacity, Compare before = {})
        : before_(std::move(before)) {
        position_.assign(capacity, missing);
    }

    bool empty() const noexcept { return heap_.empty(); }
    std::size_t size() const noexcept { return heap_.size(); }
    bool contains(std::size_t id) const noexcept {
        return position(id) < size();
    }
    const entry* top() const noexcept { return empty() ? nullptr : &heap_.front(); }

    // 插入新 ID 或更新已有 ID 的优先级并修复堆序。
    // Inserts or updates priority for id.
    result<void> set(std::size_t id, Priority priority) {
        if (id >= position_.size()) return errc::invalid_argument;
        auto& index = position_[id];
        if (index != missing) {
            heap_[index].priority = std::move(priority);
        } else {
            heap_.push_back({id, std::move(priority)});
            index = size() - 1;
        }
        repair(index);
        return {};
    }
    // 若存在则移除指定 ID。
    // Removes id from heap if present.
    bool erase(std::size_t id) {
        return !empty() && remove(position(id)).has_value();
    }
    // 弹出堆顶最优条目。
    // Pops and returns top entry.
    std::optional<entry> pop() { return remove(0); }
};

// 经典 O(1) 最近最少使用缓存。
// Classic O(1) LRU cache using std::list + std::unordered_map.
//
// The map holds stable iterators into the recency list. Only get() and put()
// promote an item. Returned pointers remain valid until eviction or erasure.
template<class Key, class Value, class Hash = std::hash<Key>, class Equal = std::equal_to<Key>>
class lru_cache {
    using items = std::list<std::pair<Key, Value>>;
    items order_;
    std::unordered_map<Key, typename items::iterator, Hash, Equal> index_;
    std::size_t capacity_;

public:
    // 构造指定容量的 LRU 缓存。
    // Constructs LRU cache with fixed capacity.
    explicit lru_cache(std::size_t capacity) : capacity_(capacity) {}
    lru_cache(const lru_cache&) = delete;
    lru_cache& operator=(const lru_cache&) = delete;
    lru_cache(lru_cache&&) = default;
    lru_cache& operator=(lru_cache&&) = default;

    std::size_t size() const noexcept { return order_.size(); }
    std::size_t capacity() const noexcept { return capacity_; }
    // 只读查找，不改变 LRU 顺序。
    // Non-promoting read-only lookup.
    const Value* peek(const Key& key) const {
        auto it = index_.find(key);
        return it == index_.end() ? nullptr : std::addressof(it->second->second);
    }
    // 读取并将条目提升至队头（返回可变指针）。
    // Lookup promoting hit to MRU front and returning mutable pointer.
    Value* get(const Key& key) {
        auto it = index_.find(key);
        if (it == index_.end()) return nullptr;
        order_.splice(order_.begin(), order_, it->second);
        return std::addressof(it->second->second);
    }
    // 删除指定键。
    // Erases key from list and index map.
    bool erase(const Key& key) {
        auto it = index_.find(key);
        if (it == index_.end()) return false;
        order_.erase(it->second);
        index_.erase(it);
        return true;
    }
    // 插入或更新键并提升至队头，超容淘汰队尾。
    // Inserts or updates entry at MRU front, evicting LRU tail if over capacity.
    bool put(Key key, Value value) {
        if (!capacity_) return false;
        if (auto* existing = get(key)) {
            *existing = std::move(value);
            return true;
        }
        items incoming;
        incoming.emplace_front(std::move(key), std::move(value));
        index_.emplace(incoming.front().first, incoming.begin());
        order_.splice(order_.begin(), incoming, incoming.begin());
        if (size() > capacity_) erase(order_.back().first);
        return true;
    }
    // 清空索引表与有序链表。
    // Removes all cached entries.
    void clear() {
        index_.clear();
        order_.clear();
    }
};

} // namespace kaede::ds
