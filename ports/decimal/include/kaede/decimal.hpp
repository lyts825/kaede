// decimal.hpp 以有符号整数保存定点十进制数，并提供溢出检查和舍入。
// decimal.hpp stores fixed-point decimals in signed integers and provides checked arithmetic and
// rounding.

#pragma once

#include <kaede/result.hpp>
#include <cstdint>
#include <limits>
#include <string>
#include <string_view>

namespace kaede::decimal {

// 舍入模式：exact（非零余数即失败）、向零截断、四舍五入远离零、银行家舍入（半偶）。
// Rounding strategy for parse and divide.
enum class rounding { exact, toward_zero, half_away, half_even };

// Scale 位定点十进制数模板（编译期限制 <= 18），提供 units()、scale 常量及全套比较运算符。
// Fixed-point decimal class backed by int64_t with 0 <= Scale <= 18.
template<unsigned Scale>
class fixed {
    static_assert(Scale <= 18, "a decimal scale must be between 0 and 18");
    using integer = std::int64_t;
    using magnitude = std::uint64_t;
    static constexpr integer lo = (std::numeric_limits<integer>::min)();
    static constexpr integer hi = (std::numeric_limits<integer>::max)();
    integer units_ = 0;

    // 私有构造函数，直接包装已缩放整数。
    // Private constructor from scaled integer units.
    explicit constexpr fixed(integer units) noexcept : units_(units) {}

    // 无符号化绝对值（magnitude(0) - magnitude(n)），安全处理 INT64_MIN。
    // UB-free unsigned magnitude computation including INT64_MIN.
    //
    // The magnitude of INT64_MIN fits in an unsigned, but not a signed, integer.
    static constexpr magnitude abs_units(integer n) noexcept {
        return n < 0 ? magnitude(0) - static_cast<magnitude>(n) : static_cast<magnitude>(n);
    }
    // 返回负值上限 |INT64_MIN| 或正值上限 INT64_MAX。
    // Returns max valid magnitude for the given sign.
    static constexpr magnitude limit(bool negative) noexcept {
        return negative ? abs_units(lo) : static_cast<magnitude>(hi);
    }
    // 将无符号幅值与符号还原为 fixed，越界返回 too_large，特判 |INT64_MIN| 避免有符号溢出。
    // Converts (magnitude, sign) back to fixed with exact INT64_MIN handling.
    static result<fixed> restore(magnitude n, bool negative) {
        if (n > limit(negative)) return errc::too_large;
        if (n == abs_units(lo)) return fixed(lo);
        return fixed(negative ? -static_cast<integer>(n) : static_cast<integer>(n));
    }
    // 统一舍入引擎：half 为 -1/0/+1 表示余数低于/等于/高于一半。按 mode 进位后调 restore。
    // Shared rounding engine for parse and divide.
    //
    // half is -1, 0, or +1 for a remainder below, at, or above a tie.
    static result<fixed> rounded(magnitude n, bool negative, bool remainder, int half, rounding mode) {
        if (remainder) {
            switch (mode) {
            case rounding::exact: return errc::invalid_data;
            case rounding::toward_zero: break;
            case rounding::half_away: n += half >= 0; break;
            case rounding::half_even: n += half > 0 || (half == 0 && n % 2); break;
            default: return errc::invalid_argument;
            }
        }
        return restore(n, negative);
    }

public:
    constexpr fixed() noexcept = default;
    // 公开工厂，直接从底层缩放整数构造 fixed。
    // Constructs directly from raw scaled units.
    static constexpr fixed from_units(integer units) noexcept { return fixed(units); }
    constexpr integer units() const noexcept { return units_; }
    static constexpr unsigned scale = Scale;

    // 严格解析带可选正负号的小数串（拒绝空串、前/后导点与非数字）。超 Scale 位使用 guard+sticky
    // 双位跟踪精准判定 tie。
    // Parses decimal text using guard/sticky tracking for exact rounding beyond Scale digits.
    static result<fixed> parse(std::string_view value, rounding mode = rounding::exact) {
        const bool negative = !value.empty() && value.front() == '-';
        if (negative || (!value.empty() && value.front() == '+')) value.remove_prefix(1);
        if (value.empty() || value.front() == '.' || value.back() == '.') return errc::invalid_data;
        magnitude n = 0;
        bool point = false, sticky = false;
        unsigned fraction = 0;
        int guard = -1;
        for (char c : value) {
            if (c == '.' && !point) { point = true; continue; }
            if (c < '0' || c > '9') return errc::invalid_data;
            const int digit = c - '0';
            if (point && fraction == Scale) {
                if (guard < 0) guard = digit;
                else sticky = sticky || digit != 0;
                continue;
            }
            if (n > (limit(negative) - digit) / 10) return errc::too_large;
            n = n * 10 + digit;
            if (point) ++fraction;
        }
        for (; fraction < Scale; ++fraction) {
            if (n > limit(negative) / 10) return errc::too_large;
            n *= 10;
        }
        const int half = guard < 5 ? -1 : (guard > 5 || sticky ? 1 : 0);
        return rounded(n, negative, guard > 0 || sticky, half, mode);
    }

    // 格式化为固定 Scale 位小数的十进制字符串（Scale == 0 时无小数点）。
    // Formats with exact Scale fractional digits.
    std::string str() const {
        std::string s = std::to_string(abs_units(units_));
        if constexpr (Scale != 0) {
            if (s.size() <= Scale) s.insert(0, Scale + 1 - s.size(), '0');
            s.insert(s.size() - Scale, 1, '.');
        }
        if (units_ < 0) s.insert(0, 1, '-');
        return s;
    }

    // 溢出检查加法。
    // Checked addition.
    result<fixed> add(fixed other) const {
        const integer b = other.units_;
        if ((b > 0 && units_ > hi - b) || (b < 0 && units_ < lo - b)) return errc::too_large;
        return fixed(units_ + b);
    }
    // 溢出检查减法。
    // Checked subtraction.
    result<fixed> subtract(fixed other) const {
        const integer b = other.units_;
        if ((b > 0 && units_ < lo + b) || (b < 0 && units_ > hi + b)) return errc::too_large;
        return fixed(units_ - b);
    }
    // 以无符号除法预检溢出后与整数因子相乘。
    // Checked multiplication by an integer factor.
    result<fixed> multiply(integer factor) const {
        const bool negative = (units_ < 0) != (factor < 0);
        const auto n = abs_units(units_), f = abs_units(factor);
        if (f && n > limit(negative) / f) return errc::too_large;
        return restore(n * f, negative);
    }
    // 除零检查并用 r vs d - r 无溢出比较半值位置后委派 rounded。
    // Checked integer division with overflow-free tie comparison.
    result<fixed> divide(integer divisor, rounding mode = rounding::exact) const {
        if (!divisor) return errc::invalid_argument;
        const auto n = abs_units(units_), d = abs_units(divisor), r = n % d;
        const int half = r < d - r ? -1 : (r > d - r ? 1 : 0);
        return rounded(n / d, (units_ < 0) != (divisor < 0), r != 0, half, mode);
    }

    friend bool operator==(fixed a, fixed b) noexcept { return a.units_ == b.units_; }
    friend bool operator!=(fixed a, fixed b) noexcept { return !(a == b); }
    friend bool operator<(fixed a, fixed b) noexcept { return a.units_ < b.units_; }
    friend bool operator>(fixed a, fixed b) noexcept { return b < a; }
    friend bool operator<=(fixed a, fixed b) noexcept { return !(b < a); }
    friend bool operator>=(fixed a, fixed b) noexcept { return !(a < b); }
};

} // namespace kaede::decimal
