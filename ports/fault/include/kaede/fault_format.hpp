// fault_format.hpp 将失败对象和诊断附件格式化为可读文本。
// fault_format.hpp formats a failure and its diagnostic attachments as readable text.

#pragma once

#include <kaede/fault_error.hpp>
#include <string>

namespace kaede::fault {

namespace detail {
// 严格校验 text 起始处的一个 UTF-8 序列（排除过长编码、UTF-16 代理项 0xed 0xa0+ 与超过 U+10FFFF
// 的序列），合法则返回字节长度 1–4，非法返回 0。
// Validates one leading UTF-8 code point sequence (rejecting overlong/surrogate/out-of-range
// encodings). Returns 1–4 or 0.
//
// Native exception messages can contain bytes in the system code page.
// Preserve valid UTF-8 and escape malformed sequences before rendering JSON.
inline std::size_t utf8_width(std::string_view text) noexcept {
    const auto first = static_cast<unsigned char>(text.front());
    if (first < 0x80) return 1;
    if (first < 0xc2 || first > 0xf4) return 0;
    const std::size_t n = first < 0xe0 ? 2 : first < 0xf0 ? 3 : 4;
    if (text.size() < n) return 0;
    for (std::size_t i = 1; i < n; ++i)
        if ((static_cast<unsigned char>(text[i]) & 0xc0) != 0x80) return 0;
    const auto second = static_cast<unsigned char>(text[1]);
    if ((first == 0xe0 && second < 0xa0) || (first == 0xed && second >= 0xa0) ||
        (first == 0xf0 && second < 0x90) || (first == 0xf4 && second >= 0x90)) return 0;
    return n;
}

// 追加文本到 out，保留合法 UTF-8 字符，转义 \ 为 \\，并将控制字符（<32、127）及非法 UTF-8
// 字节转义为 \xHH。
// Appends UTF-8 safely while escaping backslashes, control chars, and invalid byte sequences as
// \xHH.
inline void append_text(std::string& out, std::string_view text) {
    constexpr char digits[] = "0123456789abcdef";
    while (!text.empty()) {
        const auto c = static_cast<unsigned char>(text.front());
        const auto width = utf8_width(text);
        if (c < 32 || c == 127 || !width) {
            out += "\\x";
            out += digits[c >> 4];
            out += digits[c & 15];
            text.remove_prefix(1);
        } else {
            if (c == '\\') out += '\\';
            out.append(text.data(), width);
            text.remove_prefix(width);
        }
    }
}

// 格式化输出 <domain_name>:<code> 并在 native != 0 时追加 (native=<native>)。
// Formats <domain>:<code> with optional (native=<n>).
inline void append_code(std::string& out, std::string_view name, std::int64_t code, std::int32_t native) {
    append_text(out, name);
    out += ':' + std::to_string(code);
    if (native) out += " (native=" + std::to_string(native) + ')';
}
} // namespace detail

// 将 failure 渲染为多行缩进文本：首行为主错误码，其后按 depth 缩进渲染 caused by、at file:line [in
// func]、key=value 与上下文行。若 truncated() 则附加 [truncated]。
// Renders the full failure chain with depth-based indentation and truncation marker.
//
// Formatting is explicitly requested at the reporting boundary. Propagation
// itself neither constructs strings nor writes to any output stream.
template<class... E>
std::string describe(const failure<E...>& error) {
    std::string text;
    detail::append_code(text, error.domain_name(), error.code(), error.native());
    error.for_each([&](entry row) {
        text += '\n';
        text.append(2 * (row.depth + (row.type != kind::cause)), ' ');
        switch (row.type) {
        case kind::cause:
            text += "caused by ";
            detail::append_code(text, row.key, row.code, row.native);
            break;
        case kind::location:
            text += "at ";
            detail::append_text(text, row.key);
            text += ':' + std::to_string(row.number);
            if (!row.text.empty()) {
                text += " in ";
                detail::append_text(text, row.text);
            }
            break;
        case kind::field:
            detail::append_text(text, row.key);
            text += '=';
            [[fallthrough]];
        case kind::context:
            detail::append_text(text, row.text);
            break;
        }
    });
    if (error.truncated()) text += "\n  [truncated]";
    return text;
}

} // namespace kaede::fault
