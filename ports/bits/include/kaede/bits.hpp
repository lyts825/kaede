// bits.hpp 实现按字存储的动态位集、异或线性基和子集和判定。
// bits.hpp implements a word-packed dynamic bitset, an XOR basis, and subset-sum reachability.

#pragma once

#include <kaede/result.hpp>
#include <algorithm>
#include <array>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <vector>

namespace kaede::bits {

// 封装固定逻辑长度的 64 位打包位数组，末尾无效位恒为零。
// Word-packed dynamic bitset keeping unused high bits in the final word masked to zero.
class dynamic_bitset {
    using word = std::uint64_t;
    static constexpr unsigned width = 64;
    std::size_t length_;
    std::vector<word> words_;

    // 私有工具：返回单字内 bit % 64 处的位掩码。
    // Private helper returning 1ULL << (bit % 64).
    static word mask(std::size_t bit) { return word{1} << (bit % width); }

    // 私有工具：清除最后一个 64 位字中超出 size() 的高位垃圾位。
    // Private helper clearing unused high bits in words_.back().
    void trim() {
        if (size() % width) words_.back() &= mask(size()) - 1;
    }

    // 私有工具：计算 64 位字中置 1 位的数量。
    // Private popcount helper using Kernighan's loop.
    static unsigned population(word x) {
        unsigned n = 0;
        for (; x; x &= x - 1) ++n;
        return n;
    }

    // 私有工具：统一实现左移赋值（keep=false）与移位并集（keep=true）。
    // Private helper backing both shift_left and or_shifted.
    //
    // Reading lower words before overwriting them allows both << and |= <<.
    void left(std::size_t amount, bool keep) {
        if (amount >= size()) {
            if (!keep) reset();
            return;
        }
        const auto whole = amount / width;
        const auto part = amount % width;
        for (auto end = words_.size(); end > whole; --end) {
            const auto src = end - 1 - whole;
            word shifted = words_[src] << part;
            if (part && src) shifted |= words_[src - 1] >> (width - part);
            if (keep) words_[end - 1] |= shifted;
            else words_[end - 1] = shifted;
        }
        if (!keep) std::fill_n(words_.begin(), whole, word{0});
        trim();
    }

public:
    // 构造指定比特长度的位图并可全置 0 或全置 1。
    // Constructs a bitset of bits length filled with fill.
    explicit dynamic_bitset(std::size_t bits, bool fill = false)
        : length_(bits), words_(bits / width + (bits % width != 0), fill ? ~word{0} : 0) {
        trim();
    }

    std::size_t size() const noexcept { return words_.empty() ? 0 : length_; }
    // 判断位图中是否存在至少一个置 1 位。
    // Returns whether any bit is set.
    bool any() const {
        return std::any_of(words_.begin(), words_.end(), [](word x) { return x != 0; });
    }
    // 将所有位清零。
    // Clears all bits to zero.
    void reset() { std::fill(words_.begin(), words_.end(), word{0}); }
    // 翻转所有有效位。
    // Inverts every active bit.
    void flip_all() {
        for (auto& x : words_) x = ~x;
        trim();
    }

    // 读取下标 bit 的布尔值。
    // Reads the bit at index bit.
    result<bool> test(std::size_t bit) const {
        if (bit >= size()) return errc::invalid_argument;
        return (words_[bit / width] & mask(bit)) != 0;
    }
    // 将下标 bit 设为指定布尔值。
    // Sets or clears the bit at bit.
    result<void> set(std::size_t bit, bool value = true) {
        if (bit >= size()) return errc::invalid_argument;
        auto& dst = words_[bit / width];
        if (value) dst |= mask(bit);
        else dst &= ~mask(bit);
        return {};
    }
    // 翻转下标 bit。
    // Toggles the bit at bit.
    result<void> flip(std::size_t bit) {
        if (bit >= size()) return errc::invalid_argument;
        words_[bit / width] ^= mask(bit);
        return {};
    }

    // 与等长位图执行原地按位与（交集）。
    // In-place bitwise AND with equal-size bitset.
    result<void> and_with(const dynamic_bitset& other) {
        if (size() != other.size()) return errc::invalid_argument;
        for (std::size_t i = 0; i < words_.size(); ++i) words_[i] &= other.words_[i];
        return {};
    }
    // 与等长位图执行原地按位或（并集）。
    // In-place bitwise OR with equal-size bitset.
    result<void> or_with(const dynamic_bitset& other) {
        if (size() != other.size()) return errc::invalid_argument;
        for (std::size_t i = 0; i < words_.size(); ++i) words_[i] |= other.words_[i];
        return {};
    }
    // 与等长位图执行原地按位异或（对称差）。
    // In-place bitwise XOR with equal-size bitset.
    result<void> xor_with(const dynamic_bitset& other) {
        if (size() != other.size()) return errc::invalid_argument;
        for (std::size_t i = 0; i < words_.size(); ++i) words_[i] ^= other.words_[i];
        return {};
    }

    // 逻辑左移 amount 位（低位补 0，高位截断）。
    // Logical left shift by amount.
    void shift_left(std::size_t amount) { left(amount, false); }
    // 等价于 *this |= (*this << amount) 的原地移位合并。
    // Computes *this |= (*this << amount) in place.
    void or_shifted(std::size_t amount) { left(amount, true); }
    // 逻辑右移 amount 位（高位补 0）。
    // Logical right shift by amount.
    void shift_right(std::size_t amount) {
        if (amount >= size()) return reset();
        const auto whole = amount / width;
        const auto part = amount % width;
        for (std::size_t src = whole; src < words_.size(); ++src) {
            word shifted = words_[src] >> part;
            if (part && src + 1 < words_.size()) shifted |= words_[src + 1] << (width - part);
            words_[src - whole] = shifted;
        }
        std::fill_n(words_.rbegin(), whole, word{0});
    }

    // 统计半开前缀 [0, end) 中置 1 的位数。
    // Counts set bits in half-open prefix [0, end).
    result<std::size_t> rank(std::size_t end) const {
        if (end > size()) return errc::invalid_argument;
        std::size_t n = 0;
        for (std::size_t i = 0; i < end / width; ++i) n += population(words_[i]);
        if (end % width) n += population(words_[end / width] & (mask(end) - 1));
        return n;
    }
    // 返回全位图置 1 总数。
    // Returns total number of set bits.
    std::size_t count() const { return *rank(size()); }

    // 返回第 k（0-based）个置 1 位的下标。
    // Finds the index of the k-th (zero-based) set bit.
    //
    // Zero-based selection among the set bits, lowest index first.
    result<std::size_t> select(std::size_t k) const {
        for (std::size_t i = 0; i < words_.size(); ++i) {
            auto x = words_[i];
            const auto n = population(x);
            if (k >= n) {
                k -= n;
                continue;
            }
            while (k) {
                x &= x - 1;
                --k;
            }
            return i * width + population((x & (word{0} - x)) - 1);
        }
        return errc::not_found;
    }
};

// GF(2) 上 64 位整数集合的异或线性基。
// Linear basis over GF(2) for 64-bit unsigned integers.
//
// One pivot per bit. Each combination corresponds to the XOR of a subset.
class xor_basis {
    using word = std::uint64_t;
    std::array<word, 64> rows_{};
    unsigned rank_ = 0;

    // 私有工具：用当前基从高位到低位消元 x。
    // Private Gaussian reduction of x from MSB to LSB.
    word reduce(word x) const {
        for (unsigned i = 64; i; --i) x = (std::min)(x, x ^ rows_[i - 1]);
        return x;
    }

public:
    unsigned rank() const noexcept { return rank_; }
    // 判断 value 是否属于当前线性基张成的异或子空间。
    // Tests whether value lies in the XOR span.
    bool contains(word value) const { return reduce(value) == 0; }

    // 向线性基插入一个向量。
    // Inserts a vector into the basis.
    bool insert(word value) {
        value = reduce(value);
        if (!value) return false;
        unsigned bit = 0;
        for (auto x = value; x > 1; x >>= 1) ++bit;
        rows_[bit] = value;
        ++rank_;
        return true;
    }

    // 将另一线性基的全部主元并入当前基。
    // Merges another basis into this one.
    void merge(const xor_basis& other) {
        for (auto x : other.rows_)
            if (x) insert(x);
    }

    // 从初始值 seed 出发求与基中子集异或所能得到的最大值。
    // Maximizes seed ^ span over all subsets of the basis.
    word maximum(word seed = 0) const {
        for (unsigned i = 64; i; --i) seed = (std::max)(seed, seed ^ rows_[i - 1]);
        return seed;
    }
};

// 基于 dynamic_bitset::or_shifted 判定非负整数子集和是否可达 target，超 max_target（默认
// 10'000'000）返 errc::too_large，O(n·target/64)。
// Bitset DP subset-sum solver via dynamic_bitset::or_shifted. Target > max_target (default
// 10'000'000) returns errc::too_large. O(n·target/64).
inline result<bool> subset_sum(const std::vector<std::size_t>& values, std::size_t target,
                               std::size_t max_target = 10'000'000) {
    if (target > max_target || target == (std::numeric_limits<std::size_t>::max)())
        return errc::too_large;
    if (!target) return true;
    dynamic_bitset possible(target + 1);
    (void)possible.set(0);
    for (auto value : values) {
        if (!value || value > target) continue;
        possible.or_shifted(value);
        if (*possible.test(target)) return true;
    }
    return false;
}

} // namespace kaede::bits
