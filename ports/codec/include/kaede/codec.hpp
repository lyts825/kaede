// codec.hpp 编解码十六进制、百分号转义、Base64 和 Base64url。
// codec.hpp encodes and decodes hex, percent escapes, Base64, and Base64url.

#pragma once

#include <kaede/result.hpp>
#include <cstdint>
#include <string>
#include <string_view>

namespace kaede::codec {

// 选择 Base64 字母表：standard（+/ 且强制 = 填充）或 url（-_ 且禁止填充）。
// Selects standard (+/, padded) or URL-safe (-_, unpadded) Base64 alphabet.
enum class alphabet { standard, url };

namespace detail {

// 将十六进制 ASCII 字符转为 0–15（大小写均接受），非法返回 -1。
// Converts one hex char to 0–15, or -1.
constexpr int digit(char c) noexcept {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

// 将两个十六进制字符合成为字节值 0–255，任一非法返回 -1。
// Decodes two hex digits into 0–255, or -1.
constexpr int byte(char high, char low) noexcept {
    int a = digit(high), b = digit(low);
    return a < 0 || b < 0 ? -1 : a * 16 + b;
}

// 将单个 Base64 字符按所选字母表解码为 0–63，非法返回 -1。
// Maps one Base64 char to its 6-bit value, or -1.
constexpr int sextet(char c, alphabet a) noexcept {
    if (c >= 'A' && c <= 'Z') return c - 'A';
    if (c >= 'a' && c <= 'z') return c - 'a' + 26;
    if (c >= '0' && c <= '9') return c - '0' + 52;
    if (c == (a == alphabet::url ? '-' : '+')) return 62;
    if (c == (a == alphabet::url ? '_' : '/')) return 63;
    return -1;
}

} // namespace detail

// 编码为小写十六进制字符串（预留 2 * size 空间）。
// Encodes raw bytes as lowercase hex.
inline std::string hex_encode(std::string_view bytes) {
    constexpr char digits[] = "0123456789abcdef";
    std::string out;
    out.reserve(bytes.size() * 2);
    for (unsigned char c : bytes) {
        out.push_back(digits[c >> 4]);
        out.push_back(digits[c & 15]);
    }
    return out;
}

// 严格解码十六进制：奇数长度或非法字符返回 invalid_data，输出超 limit 返回 too_large。
// Decodes hex with parity and output-size checks.
inline result<std::string> hex_decode(std::string_view src, std::size_t limit = std::string_view::npos) {
    if (src.size() % 2) return errc::invalid_data;
    if (src.size() / 2 > limit) return errc::too_large;
    std::string out;
    out.reserve(src.size() / 2);
    for (std::size_t i = 0; i < src.size(); i += 2) {
        int value = detail::byte(src[i], src[i + 1]);
        if (value < 0) return errc::invalid_data;
        out.push_back(static_cast<char>(value));
    }
    return out;
}

// 编码单个 URL 组件，仅保留非保留字符（A-Za-z0-9-._~），其余转大写 %XX（字面 + 也会被编码为 %2B）。
// RFC 3986 component percent-encoder (escapes +).
//
// Encode one URL component. A literal '+' is not a space.
inline std::string percent_encode(std::string_view bytes) {
    constexpr char digits[] = "0123456789ABCDEF";
    std::string out;
    out.reserve(bytes.size());
    for (unsigned char c : bytes) {
        if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
            c == '-' || c == '.' || c == '_' || c == '~') {
            out.push_back(static_cast<char>(c));
        } else {
            out.push_back('%');
            out.push_back(digits[c >> 4]);
            out.push_back(digits[c & 15]);
        }
    }
    return out;
}

// 解码 %XX 序列（不将 + 视作空格），残缺或非法转义返回 invalid_data，解码后达上限返回 too_large。
// Strict percent decoder preserving literal +.
inline result<std::string> percent_decode(std::string_view src, std::size_t limit = std::string_view::npos) {
    std::string out;
    out.reserve(src.size() < limit ? src.size() : limit);
    for (std::size_t i = 0; i < src.size(); ++i) {
        if (out.size() == limit) return errc::too_large;
        if (src[i] != '%') {
            out.push_back(src[i]);
        } else {
            if (src.size() - i < 3) return errc::invalid_data;
            int value = detail::byte(src[i + 1], src[i + 2]);
            if (value < 0) return errc::invalid_data;
            out.push_back(static_cast<char>(value));
            i += 2;
        }
    }
    return out;
}

// 按 6 位分组编码。standard 模式补 = 至 4 的倍数，url 模式无填充。
// Encodes bytes as standard padded or URL-safe unpadded Base64.
inline std::string base64_encode(std::string_view bytes, alphabet a = alphabet::standard) {
    const char* symbols = a == alphabet::url
        ? "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
        : "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    std::string out;
    out.reserve((bytes.size() / 3) * 4 + 4);
    std::uint32_t buffer = 0;
    unsigned bits = 0;
    for (unsigned char c : bytes) {
        buffer = (buffer << 8) | c;
        bits += 8;
        while (bits >= 6) {
            bits -= 6;
            out.push_back(symbols[(buffer >> bits) & 63]);
        }
    }
    if (bits) out.push_back(symbols[(buffer << (6 - bits)) & 63]);
    if (a == alphabet::standard)
        while (out.size() % 4) out.push_back('=');
    return out;
}

// 强制 standard 模式长度整除 4 且最多 2 个末尾 =，校验 src.size() % 4 != 1、解码大小 <= limit
// 且残余填充位必须全 0（防 Base64 可延展性攻击），否则返回 invalid_data / too_large。
// Requires length divisible by 4 with at most 2 trailing = in standard mode, checks src.size() % 4
// != 1, decoded size <= limit, and zeroed padding bits (prevents Base64 malleability). Returns
// invalid_data / too_large otherwise.
//
// Require canonical padding for standard Base64 and no padding for Base64url.
inline result<std::string> base64_decode(std::string_view src, alphabet a = alphabet::standard,
                                         std::size_t limit = std::string_view::npos) {
    if (a == alphabet::standard) {
        if (src.size() % 4) return errc::invalid_data;
        for (int i = 0; i < 2 && !src.empty() && src.back() == '='; ++i) src.remove_suffix(1);
    }
    if (src.size() % 4 == 1) return errc::invalid_data;
    const auto size = (src.size() / 4) * 3 + (src.size() % 4) * 3 / 4;
    if (size > limit) return errc::too_large;
    std::string out;
    out.reserve(size);
    std::uint32_t buffer = 0;
    unsigned bits = 0;
    for (char c : src) {
        int n = detail::sextet(c, a);
        if (n < 0) return errc::invalid_data;
        buffer = (buffer << 6) | static_cast<unsigned>(n);
        bits += 6;
        if (bits >= 8) {
            bits -= 8;
            out.push_back(static_cast<char>((buffer >> bits) & 255));
        }
    }
    if (buffer & ((1u << bits) - 1)) return errc::invalid_data;
    return out;
}

} // namespace kaede::codec
