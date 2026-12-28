// cache.hpp 提供按访问频率淘汰和按到期时间清理的缓存。
// cache.hpp provides a least-frequently-used cache and a least-recently-used cache with expiration.

#pragma once

#include <kaede/result.hpp>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <iterator>
#include <limits>
#include <list>
#include <map>
#include <memory>
#include <unordered_map>
#include <utility>

namespace kaede::cache {

// 分桶 LFU 缓存，按访问频次从冷到热维护双向链表。
// Frequency-bucketed LFU cache ordered cold-to-hot.
//
// Frequency buckets are ordered from cold to hot. The front of a bucket
// was used most recently. A hit only needs to examine the adjacent bucket.
template<class Key, class T, class Hash = std::hash<Key>, class Equal = std::equal_to<Key>>
class lfu {
    // 单个频次桶及其内键队列（队头最新）。
    // Internal lfu bucket holding a frequency and MRU-front key list.
    struct bucket {
        std::uint64_t frequency;
        std::list<Key> keys;
    };
    using buckets = std::list<bucket>;
    // 保存缓存值及所在桶与键链表迭代器。
    // Internal lfu map entry storing value and list iterators.
    struct item {
        T value;
        typename buckets::iterator group;
        typename std::list<Key>::iterator position;
    };
    std::size_t capacity_;
    buckets groups_;
    std::unordered_map<Key, item, Hash, Equal> items_;

    // 将条目频次加 1 并迁入相邻高一频次桶队头。
    // Private lfu helper promoting an entry to frequency + 1 MRU front.
    void touch(item& entry) {
        const auto old = entry.group;
        auto next = old;
        if (old->frequency < (std::numeric_limits<std::uint64_t>::max)()) {
            ++next;
            if (next == groups_.end() || next->frequency != old->frequency + 1)
                next = groups_.insert(next, bucket{old->frequency + 1, {}});
        }
        next->keys.splice(next->keys.begin(), old->keys, entry.position);
        entry.group = next;
        if (old->keys.empty()) groups_.erase(old);
    }
    // 淘汰最低频次桶中最久未使用的键。
    // Private lfu helper evicting the LRU key in the coldest bucket.
    void evict() {
        auto& keys = groups_.front().keys;
        items_.erase(keys.back());
        keys.pop_back();
        if (keys.empty()) groups_.pop_front();
    }

public:
    // 构造指定容量的 LFU 缓存。
    // Constructs an LFU cache with fixed initial capacity.
    explicit lfu(std::size_t capacity) : capacity_(capacity) {}
    lfu(const lfu&) = delete;
    lfu& operator=(const lfu&) = delete;
    lfu(lfu&&) = default;
    lfu& operator=(lfu&&) = default;

    std::size_t size() const noexcept { return items_.size(); }
    std::size_t capacity() const noexcept { return capacity_; }
    // 动态调整容量并在缩容时循环淘汰冷条目。
    // Updates capacity and evicts excess cold entries.
    void resize(std::size_t capacity) {
        capacity_ = capacity;
        while (size() > capacity_) evict();
    }
    // 只读查询键对应值指针，不改变频次或访问顺序。
    // Non-mutating lookup returning value pointer or nullptr.
    const T* peek(const Key& key) const {
        const auto it = items_.find(key);
        return it == items_.end() ? nullptr : std::addressof(it->second.value);
    }
    // 读取键并触发频次升级（touch）。
    // Lookup that promotes the hit entry's frequency.
    const T* get(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return nullptr;
        touch(it->second);
        return std::addressof(it->second.value);
    }
    // 查询键的当前命中频次（不存在返回 0）。
    // Returns current access count for key, or 0 if absent.
    std::uint64_t frequency(const Key& key) const {
        auto it = items_.find(key);
        return it == items_.end() ? 0 : it->second.group->frequency;
    }
    // 插入或更新键值。新键插入频次 1 桶队头，若满则先淘汰。
    // Inserts or updates an entry. New entries start at frequency 1.
    bool put(Key key, T value) {
        if (!capacity_) return false;
        if (auto it = items_.find(key); it != items_.end()) {
            it->second.value = std::move(value);
            touch(it->second);
            return true;
        }
        if (size() == capacity_) evict();
        // Stage both lists until the map owns the value. A throwing copy or
        // move cannot leave an empty bucket or a key with no matching item.
        std::list<Key> pending;
        pending.push_front(key);
        buckets fresh;
        if (groups_.empty() || groups_.front().frequency != 1) fresh.push_back({1, {}});
        auto group = fresh.empty() ? groups_.begin() : fresh.begin();
        items_.emplace(std::move(key), item{std::move(value), group, pending.begin()});
        group->keys.splice(group->keys.begin(), pending);
        groups_.splice(groups_.begin(), fresh);
        return true;
    }
    // 按键删除条目并清理空频次桶。
    // Removes key and deletes its bucket if emptied.
    bool erase(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return false;
        const auto group = it->second.group;
        group->keys.erase(it->second.position);
        if (group->keys.empty()) groups_.erase(group);
        items_.erase(it);
        return true;
    }
};

// 带单调时钟 TTL 的 LRU 缓存，读不续期，每存活条目仅一个定时器。
// LRU cache with caller-controlled monotonic TTL. Reads do not extend deadlines.
//
// Caller-controlled monotonic time. Reads update recency but do not extend
// the deadline. One timer per live entry bounds memory under repeated writes.
template<class Key, class T, class Hash = std::hash<Key>, class Equal = std::equal_to<Key>>
class expiring_lru {
    using time = std::uint64_t;
    using timers = std::multimap<time, Key>;
    // 值、过期定时器迭代器与新近链表迭代器。
    // Internal expiring_lru entry holding value, timer iterator, and LRU iterator.
    struct item {
        T value;
        typename timers::iterator deadline;
        typename std::list<Key>::iterator position;
    };
    std::size_t capacity_;
    time now_ = 0;
    std::list<Key> recent_;
    timers expiry_;
    std::unordered_map<Key, item, Hash, Equal> items_;

public:
    // 构造指定容量、初始时钟为 0 的过期 LRU 缓存。
    // Constructs an expiring LRU cache with now_ = 0.
    explicit expiring_lru(std::size_t capacity) : capacity_(capacity) {}
    expiring_lru(const expiring_lru&) = delete;
    expiring_lru& operator=(const expiring_lru&) = delete;
    expiring_lru(expiring_lru&&) = default;
    expiring_lru& operator=(expiring_lru&&) = default;

    std::size_t size() const noexcept { return items_.size(); }
    std::size_t capacity() const noexcept { return capacity_; }
    time now() const noexcept { return now_; }
    // 删除键并同步移除其定时器与 LRU 节点。
    // Erases key from expiry map, LRU list, and hash table.
    bool erase(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return false;
        expiry_.erase(it->second.deadline);
        recent_.erase(it->second.position);
        items_.erase(it);
        return true;
    }
    // 调整容量并从 LRU 队尾逐出多余条目。
    // Updates capacity, evicting oldest entries as needed.
    void resize(std::size_t capacity) {
        capacity_ = capacity;
        while (size() > capacity_) erase(recent_.back());
    }
    // 将内部时钟推进到 tick 并清理所有 deadline <= tick 的条目。
    // Advances monotonic clock to tick and purges expired entries.
    result<std::size_t> advance_to(time tick) {
        if (tick < now_) return errc::invalid_argument;
        now_ = tick;
        const auto before = size();
        while (!expiry_.empty() && expiry_.begin()->first <= now_) erase(expiry_.begin()->second);
        return before - size();
    }
    // 只读查找，不刷新新近序。
    // Non-mutating lookup returning pointer or nullptr.
    const T* peek(const Key& key) const {
        const auto it = items_.find(key);
        return it == items_.end() ? nullptr : std::addressof(it->second.value);
    }
    // 读取键并移至 LRU 队头（不延长 TTL）。
    // Lookup promoting recency without extending deadline.
    const T* get(const Key& key) {
        auto it = items_.find(key);
        if (it == items_.end()) return nullptr;
        recent_.splice(recent_.begin(), recent_, it->second.position);
        return std::addressof(it->second.value);
    }
    // 以给定存活期 ttl 插入或覆盖键。
    // Inserts or replaces key with deadline now_ + ttl.
    result<bool> put(Key key, T value, time ttl) {
        if (!ttl || !capacity_) {
            erase(key);
            return false;
        }
        if (ttl > (std::numeric_limits<time>::max)() - now_) return errc::too_large;
        erase(key);
        if (size() == capacity_) erase(recent_.back());
        // Prepare list and timer nodes before committing any index. Splicing
        // and transferring the timer node do not copy the key or the value.
        std::list<Key> pending;
        pending.push_front(key);
        timers staged;
        auto timer = staged.emplace(now_ + ttl, key);
        auto entry = items_.emplace(std::move(key), item{std::move(value), {}, pending.begin()});
        entry.first->second.deadline = expiry_.insert(staged.extract(timer));
        recent_.splice(recent_.begin(), pending);
        return true;
    }
};

} // namespace kaede::cache
