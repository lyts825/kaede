// totals.hpp 以宽整数累加有符号值，查询时检查结果能否表示为 int64_t。
// totals.hpp accumulates signed values in a wide integer and checks whether queried results fit in
// int64_t.

#pragma once

#include <kaede/result.hpp>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <vector>

namespace kaede::totals {

// 128 位有符号累加器（高/低两个 uint64_t 补码字）。
// Two-limb 128-bit signed running total (uint64_t high/low words).
//
// Two unsigned limbs encode a signed 128-bit running total. Check sign
// changes before committing either limb, including self-add and self-subtract.
class accumulator {
    using word = std::uint64_t;
    static constexpr word sign = word{1} << 63;
    word high_ = 0, low_ = 0;

public:
    constexpr accumulator() noexcept = default;
    // 由 int64_t 符号扩展构造 128 位累加器。
    // Sign-extending constructor from int64_t.
    explicit constexpr accumulator(std::int64_t value) noexcept
        : high_(value < 0 ? ~word{0} : 0), low_(static_cast<word>(value)) {}

    // 128 位有符号加法（溢出前拒绝提交）。
    // Checked 128-bit addition.
    result<void> add(accumulator x) {
        const word low = low_ + x.low_;
        const word high = high_ + x.high_ + (low < low_);
        if ((~(high_ ^ x.high_) & (high_ ^ high) & sign) != 0) return errc::too_large;
        low_ = low;
        high_ = high;
        return {};
    }
    // 128 位有符号减法（溢出前拒绝提交）。
    // Checked 128-bit subtraction.
    result<void> subtract(accumulator x) {
        const word low = low_ - x.low_;
        const word high = high_ - x.high_ - (low_ < x.low_);
        if (((high_ ^ x.high_) & (high_ ^ high) & sign) != 0) return errc::too_large;
        low_ = low;
        high_ = high;
        return {};
    }
    // int64_t 加法便利重载。
    // Overload adding a signed 64-bit value.
    result<void> add(std::int64_t value) { return add(accumulator(value)); }
    // int64_t 减法便利重载。
    // Overload subtracting a signed 64-bit value.
    result<void> subtract(std::int64_t value) { return subtract(accumulator(value)); }

    // 当结果落在 int64_t 范围内时安全缩窄返回。
    // Narrows 128-bit total back to int64_t if representable.
    result<std::int64_t> value() const {
        if (high_ == 0 && low_ < sign) return static_cast<std::int64_t>(low_);
        if (high_ == ~word{0} && low_ >= sign) return -1 - static_cast<std::int64_t>(~low_);
        return errc::too_large;
    }
    friend bool operator==(accumulator a, accumulator b) {
        return a.high_ == b.high_ && a.low_ == b.low_;
    }
    friend bool operator<(accumulator a, accumulator b) {
        if (a.high_ != b.high_) return (a.high_ ^ sign) < (b.high_ ^ sign);
        return a.low_ < b.low_;
    }
};

// 对 int64_t 向量做精确求和（允许中间值临时越过 64 位再抵消）。
// Exact array sum tolerating intermediate 64-bit overflow when final sum fits.
//
// An addressable vector of signed 64-bit values cannot exceed the wide range.
inline result<std::int64_t> sum(const std::vector<std::int64_t>& values) {
    accumulator total;
    for (auto value : values) (void)total.add(value);
    return total.value();
}

// 存储 128 位前缀和的不可变查询表。
// Immutable prefix-sum table storing exact 128-bit running totals.
class prefix_table {
    std::vector<accumulator> prefix_;
public:
    // 构造长度为 n+1 的 128 位前缀表。
    // Builds (n+1)-entry 128-bit prefix table.
    explicit prefix_table(const std::vector<std::int64_t>& values) {
        prefix_.reserve(values.size() + 1);
        prefix_.emplace_back();
        for (auto x : values) {
            auto next = prefix_.back();
            (void)next.add(x);
            prefix_.push_back(next);
        }
    }
    std::size_t size() const noexcept { return prefix_.empty() ? 0 : prefix_.size() - 1; }
    // 查询半开区间 [first, last) 的精确和。
    // Queries exact range sum [first, last) via 128-bit subtraction.
    result<std::int64_t> sum(std::size_t first, std::size_t last) const {
        if (first > last || last > size()) return errc::invalid_argument;
        if (first == last) return std::int64_t{0};
        auto total = prefix_[last];
        (void)total.subtract(prefix_[first]);
        return total.value();
    }
};

} // namespace kaede::totals
