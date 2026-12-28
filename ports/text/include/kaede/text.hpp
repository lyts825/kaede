// text.hpp 校验 UTF-8、清理空白和换行，并生成 Unicode 比较键。
// text.hpp validates UTF-8, cleans whitespace and line endings, and generates Unicode comparison
// keys.

#pragma once

#include <kaede/result.hpp>
#include <utf8proc.h>
#include <cstdlib>
#include <limits>
#include <memory>
#include <string>
#include <string_view>
#include <vector>

namespace kaede::text {

namespace detail {

// 封装 utf8proc_iterate 解码下一个码点（最多窥探 4 字节）。
// Decodes the next UTF-8 code point via utf8proc_iterate.
inline int next(std::string_view input, utf8proc_int32_t& cp) noexcept {
    return static_cast<int>(utf8proc_iterate(
        reinterpret_cast<const utf8proc_uint8_t*>(input.data()),
        static_cast<utf8proc_ssize_t>(input.size() < 4 ? input.size() : 4), &cp));
}

// 识别 ASCII 空白（9–13）、NEL（0x85）以及 Unicode Zs/Zl/Zp 类别空白。
// Checks Unicode whitespace categories plus ASCII control whitespace and NEL.
inline bool space(utf8proc_int32_t cp) noexcept {
    if ((cp >= 9 && cp <= 13) || cp == 0x85) return true;
    const auto category = utf8proc_category(cp);
    return category == UTF8PROC_CATEGORY_ZS || category == UTF8PROC_CATEGORY_ZL ||
           category == UTF8PROC_CATEGORY_ZP;
}

// 封装 utf8proc_map 并用 unique_ptr<..., &std::free> RAII 释放输出缓冲。映射 NOMEM/OVERFLOW 为
// too_large，其余负值为 invalid_data。
// RAII wrapper around utf8proc_map.
inline result<std::string> transform(std::string_view input, int flags) {
    if (input.empty()) return std::string{};
    if (input.size() > static_cast<std::size_t>((std::numeric_limits<utf8proc_ssize_t>::max)()))
        return errc::too_large;
    utf8proc_uint8_t* output = nullptr;
    const auto n = utf8proc_map(reinterpret_cast<const utf8proc_uint8_t*>(input.data()),
                                static_cast<utf8proc_ssize_t>(input.size()), &output,
                                static_cast<utf8proc_option_t>(flags));
    std::unique_ptr<utf8proc_uint8_t, decltype(&std::free)> owner(output, &std::free);
    if (n == UTF8PROC_ERROR_NOMEM || n == UTF8PROC_ERROR_OVERFLOW) return errc::too_large;
    if (n < 0) return errc::invalid_data;
    if (!n) return std::string{};
    return std::string(reinterpret_cast<const char*>(output), static_cast<std::size_t>(n));
}

} // namespace detail

// 逐码点校验整个字节视图是否为合法 UTF-8。
// Validates an entire UTF-8 byte sequence.
inline bool valid(std::string_view input) noexcept {
    utf8proc_int32_t cp;
    while (!input.empty()) {
        const int n = detail::next(input, cp);
        if (n <= 0) return false;
        input.remove_prefix(static_cast<std::size_t>(n));
    }
    return true;
}

// 移除首尾 Unicode 空白，完整保留内部空白与换行。途中遇非法 UTF-8 立即报错。
// Trims leading/trailing Unicode whitespace while preserving interior whitespace.
//
// Keep interior whitespace, including line breaks. All returned strings own their bytes.
inline result<std::string> trim(std::string_view input) {
    std::size_t start = input.size(), end = 0;
    for (std::size_t i = 0; i < input.size();) {
        utf8proc_int32_t cp;
        const int n = detail::next(input.substr(i), cp);
        if (n <= 0) return errc::invalid_data;
        if (!detail::space(cp)) {
            if (start == input.size()) start = i;
            end = i + n;
        }
        i += n;
    }
    if (!end) return std::string{};
    return std::string(input.substr(start, end - start));
}

// 先验证 UTF-8，剥离至多一个前导 BOM（\xef\xbb\xbf），并将所有 CRLF 与孤立 CR（含末行）
// 统一归一化为 LF。
// Validates UTF-8, strips one leading BOM, and normalizes CRLF/CR to LF.
//
// Strip one leading UTF-8 BOM and normalize CRLF and bare CR, including the last line.
inline result<std::string> clean(std::string_view input) {
    if (!valid(input)) return errc::invalid_data;
    if (input.substr(0, 3) == "\xef\xbb\xbf") input.remove_prefix(3);
    std::string out;
    out.reserve(input.size());
    for (std::size_t i = 0; i < input.size(); ++i) {
        if (input[i] == '\r') {
            out.push_back('\n');
            if (i + 1 < input.size() && input[i + 1] == '\n') ++i;
        } else out.push_back(input[i]);
    }
    return out;
}

// 应用 UTF8PROC_STABLE | UTF8PROC_COMPOSE 执行 Unicode NFC 规范合成。
// Applies Unicode NFC normalization.
inline result<std::string> nfc(std::string_view input) {
    return detail::transform(input, UTF8PROC_STABLE | UTF8PROC_COMPOSE);
}

// 应用稳定合成+兼容分解+大小写折叠+忽略可忽略字符并裁剪空白，产出用于分组/去重用户输入标签的规范比
// 较键（原串仍用于展示）。
// Produces a normalized NFKC+casefold comparison key for grouping labels.
//
// Comparison key for grouping user-entered labels. Keep the original for display.
inline result<std::string> key(std::string_view input) {
    auto folded = detail::transform(input, UTF8PROC_STABLE | UTF8PROC_COMPOSE | UTF8PROC_COMPAT |
                                           UTF8PROC_CASEFOLD | UTF8PROC_IGNORE);
    if (!folded) return folded.error();
    return trim(*folded);
}

// 按非空合法 UTF-8 分隔符切分合法 UTF-8 字符串，达 max_parts 返回 too_large。
// Splits valid UTF-8 text on a non-empty valid UTF-8 separator. Returns too_large when hitting
// max_parts.
inline result<std::vector<std::string>> split(std::string_view input, std::string_view separator,
                                              std::size_t max_parts = 100000) {
    if (separator.empty() || !valid(separator)) return errc::invalid_argument;
    if (!valid(input)) return errc::invalid_data;
    std::vector<std::string> parts;
    for (;;) {
        if (parts.size() == max_parts) return errc::too_large;
        const auto pos = input.find(separator);
        parts.emplace_back(input.substr(0, pos));
        if (pos == input.npos) break;
        input.remove_prefix(pos + separator.size());
    }
    return parts;
}

} // namespace kaede::text
