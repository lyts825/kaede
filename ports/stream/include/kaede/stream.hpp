// stream.hpp 对数据流进行近似成员检测、频数估计、重频项跟踪和水塘采样。
// stream.hpp provides approximate membership, frequency estimation, heavy-hitter tracking, and
// reservoir sampling for streams.

#pragma once

#include <kaede/bits.hpp>
#include <kaede/result.hpp>
#include <algorithm>
#include <cstddef>
#include <cstdint>
#include <functional>
#include <limits>
#include <map>
#include <random>
#include <string_view>
#include <utility>
#include <vector>

namespace kaede::stream {

namespace detail {

// detail:: 64 位带种子 FNV-1a 哈希。
// Detail:: seeded 64-bit FNV-1a byte hash.
//
// Hash the key once, then mix in each row number. All arithmetic is uint64_t
// on both native and Wasm targets. These are non-cryptographic hashes.
inline std::uint64_t hash_key(std::string_view key, std::uint64_t seed) {
    auto h = std::uint64_t{14695981039346656037ULL} ^ seed;
    for (unsigned char byte : key) {
        h ^= byte;
        h *= 1099511628211ULL;
    }
    return h;
}

// detail:: 基于 SplitMix64 混淆行号生成独立桶位。
// Detail:: SplitMix64 row mixer mapping hash to [0, width).
inline std::size_t slot(std::uint64_t hash, unsigned row, std::size_t width) {
    auto x = hash + (row + 1) * 0x9e3779b97f4a7c15ULL;
    x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9ULL;
    x = (x ^ (x >> 27)) * 0x94d049bb133111ebULL;
    return static_cast<std::size_t>((x ^ (x >> 31)) % width);
}

} // namespace detail

// 基于 bits::dynamic_bitset 的布隆过滤器（无假阴性）。
// Bloom filter backed by bits::dynamic_bitset (zero false negatives).
class bloom_filter {
    bits::dynamic_bitset bits_;
    unsigned hashes_;
    std::uint64_t seed_;

    // 私有构造。
    // Private constructor.
    bloom_filter(std::size_t n, unsigned hashes, std::uint64_t seed)
        : bits_(n), hashes_(hashes), seed_(seed) {}

public:
    // 校验非零尺寸且 hashes/depth <= 64 后构建实例。
    // Validated static factories rejecting zero dimensions and hashes/depth > 64.
    static result<bloom_filter> create(std::size_t bit_count, unsigned hashes = 7,
                                        std::uint64_t seed = 0) {
        if (!bit_count || !hashes || hashes > 64) return errc::invalid_argument;
        return bloom_filter(bit_count, hashes, seed);
    }

    std::size_t bit_count() const noexcept { return bits_.size(); }
    // 返回当前置 1 位数。
    // Returns number of set bits in filter.
    std::size_t set_bits() const { return bits_.count(); }
    // 将所有位清零。
    // Resets filter to empty.
    void clear() { bits_.reset(); }

    // 插入字符串键并置位 hashes_ 个哈希槽。
    // Inserts key by setting hashes_ bit positions.
    void add(std::string_view key) {
        if (!bit_count()) return;
        const auto h = detail::hash_key(key, seed_);
        for (unsigned i = 0; i < hashes_; ++i)
            (void)bits_.set(detail::slot(h, i, bit_count()));
    }

    // 判定键是否可能存在（返 false 必不存在）。
    // Tests probable membership (false is exact).
    bool possibly_contains(std::string_view key) const {
        if (!bit_count()) return false;
        const auto h = detail::hash_key(key, seed_);
        for (unsigned i = 0; i < hashes_; ++i)
            if (!*bits_.test(detail::slot(h, i, bit_count()))) return false;
        return true;
    }

    // 按位或合并同配置布隆过滤器。
    // Unions two filters with identical parameters.
    result<void> merge(const bloom_filter& other) {
        if (hashes_ != other.hashes_ || seed_ != other.seed_) return errc::invalid_argument;
        return bits_.or_with(other.bits_);
    }
};

// 非负增量 Count-Min 频次估计草图。
// Count-Min sketch for nonnegative increments (never underestimates).
//
// Count-Min sketch for nonnegative increments. Total weight bounds each
// counter, so checking it once prevents partial updates and merges on overflow.
class count_min_sketch {
    std::size_t width_;
    unsigned depth_;
    std::uint64_t seed_, total_ = 0;
    std::vector<std::uint64_t> counters_;

    // 私有构造。
    // Private constructor allocating width * depth counters.
    count_min_sketch(std::size_t width, unsigned depth, std::uint64_t seed)
        : width_(width), depth_(depth), seed_(seed), counters_(width * depth) {}

    // 私有二维行槽→扁平下标映射。
    // Private row-major bucket index helper.
    std::size_t index(std::uint64_t h, unsigned row) const {
        return row * width_ + detail::slot(h, row, width_);
    }

public:
    // 校验非零尺寸且 hashes/depth <= 64 后构建实例。
    // Validated static factories rejecting zero dimensions and hashes/depth > 64.
    static result<count_min_sketch> create(std::size_t width, unsigned depth = 4,
                                           std::uint64_t seed = 0) {
        if (!width || !depth || depth > 64) return errc::invalid_argument;
        if (width > std::vector<std::uint64_t>().max_size() / depth) return errc::too_large;
        return count_min_sketch(width, depth, seed);
    }

    std::uint64_t total() const noexcept { return total_; }

    // 为键累加非负权重 amount。
    // Adds nonnegative weight amount to key.
    result<void> add(std::string_view key, std::uint64_t amount = 1) {
        if (counters_.empty()) return errc::invalid_argument;
        if (amount > (std::numeric_limits<std::uint64_t>::max)() - total_) return errc::too_large;
        const auto h = detail::hash_key(key, seed_);
        for (unsigned i = 0; i < depth_; ++i) counters_[index(h, i)] += amount;
        total_ += amount;
        return {};
    }

    // 返回键频次的上界估计（各行计数器最小值）。
    // Returns conservative upper-bound frequency estimate (row min).
    std::uint64_t estimate(std::string_view key) const {
        if (counters_.empty()) return 0;
        const auto h = detail::hash_key(key, seed_);
        auto count = total_;
        for (unsigned i = 0; i < depth_; ++i)
            count = (std::min)(count, counters_[index(h, i)]);
        return count;
    }

    // 逐槽相加合并同参数草图。
    // Merges another sketch with matching dimensions and seed.
    result<void> merge(const count_min_sketch& other) {
        if (width_ != other.width_ || depth_ != other.depth_ || seed_ != other.seed_ ||
            counters_.size() != other.counters_.size()) return errc::invalid_argument;
        if (other.total_ > (std::numeric_limits<std::uint64_t>::max)() - total_)
            return errc::too_large;
        for (std::size_t i = 0; i < counters_.size(); ++i) counters_[i] += other.counters_[i];
        total_ += other.total_;
        return {};
    }
};

// Misra-Gries 频次确定性上下界 [lower, upper]。
// Exact frequency interval [lower, upper] guaranteed by Misra-Gries.
struct frequency_bounds {
    std::uint64_t lower, upper;
};

// Misra-Gries 确定性重击者追踪器（至多保存 capacity 个候选键）。
// Deterministic Misra-Gries heavy-hitter summary storing at most capacity candidates.
//
// Misra-Gries. A reduction discards one occurrence of capacity + 1 distinct
// keys. At most one occurrence of any particular key is lost in each round.
template<class Key, class Compare = std::less<>>
class heavy_hitters {
    std::size_t capacity_;
    std::map<Key, std::uint64_t, Compare> counts_;
    std::uint64_t total_ = 0, rounds_ = 0;

public:
    explicit heavy_hitters(std::size_t capacity, Compare before = {})
        : capacity_(capacity), counts_(std::move(before)) {}

    std::uint64_t total() const noexcept { return total_; }
    const std::map<Key, std::uint64_t, Compare>& candidates() const noexcept { return counts_; }

    // 观测流中一个键并更新候选表或触发一轮全体减 1。
    // Processes one stream item under Misra-Gries rules.
    result<void> add(Key key) {
        if (total_ == (std::numeric_limits<std::uint64_t>::max)()) return errc::too_large;
        auto found = counts_.find(key);
        if (found != counts_.end()) ++found->second;
        else if (counts_.size() < capacity_) counts_.emplace(std::move(key), 1);
        else {
            for (auto it = counts_.begin(); it != counts_.end(); ) {
                if (--it->second == 0) it = counts_.erase(it);
                else ++it;
            }
            ++rounds_;
        }
        ++total_;
        return {};
    }

    // 查询键的确定性频次上下界。
    // Returns guaranteed [lower, upper] frequency interval for key.
    frequency_bounds bounds(const Key& key) const {
        const auto it = counts_.find(key);
        const auto lower = it == counts_.end() ? std::uint64_t{0} : it->second;
        return {lower, lower + rounds_};
    }
};

// Vitter Algorithm R 等概率蓄水池抽样器。
// Uniform random reservoir sampler (Algorithm R) using mt19937_64.
//
// Reservoir sampling (Algorithm R). Only the stored sample depends on the
// requested capacity, not on the number of items observed so far.
template<class T>
class reservoir {
    std::size_t capacity_;
    std::uint64_t seen_ = 0;
    std::mt19937_64 engine_;
    std::vector<T> sample_;

public:
    // 构造指定样本容量与确定性随机种子的蓄水池。
    // Constructs reservoir sampler with capacity and PRNG seed.
    reservoir(std::size_t capacity, std::uint64_t seed) : capacity_(capacity), engine_(seed) {}

    std::uint64_t seen() const noexcept { return seen_; }
    const std::vector<T>& sample() const noexcept { return sample_; }

    // 流式摄入元素并以 capacity / (seen + 1) 概率均匀替换。
    // Streams one item, uniformly replacing a slot with probability capacity / (seen + 1).
    result<void> add(T value) {
        if (seen_ == (std::numeric_limits<std::uint64_t>::max)()) return errc::too_large;
        if (sample_.size() < capacity_) sample_.push_back(std::move(value));
        else if (capacity_) {
            const auto i = std::uniform_int_distribution<std::uint64_t>(0, seen_)(engine_);
            if (i < capacity_) sample_[static_cast<std::size_t>(i)] = std::move(value);
        }
        ++seen_;
        return {};
    }
};

} // namespace kaede::stream
