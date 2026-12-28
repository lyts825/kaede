// table.hpp 解析和导出矩形 CSV 或 TSV 表格，也可渲染为 Markdown。
// table.hpp parses and writes rectangular CSV or TSV tables and renders them as Markdown.

#pragma once

#include <kaede/result.hpp>
#include <kaede/text.hpp>
#include <set>
#include <string>
#include <string_view>
#include <utility>
#include <vector>

namespace kaede::table {

using row = std::vector<std::string>;

// 资源配额：默认 bytes = 16 MiB、rows = 100000（不含表头）、columns = 256、cells = 500000（含表头）。
// Resource caps protecting memory and parse time.
struct limits {
    std::size_t bytes = 16u << 20;
    std::size_t rows = 100000; // data rows, excluding the header
    std::size_t columns = 256;
    std::size_t cells = 500000; // including the header
};

// 错误定位（1-based record 与 column，表头为第 1 行）及静态原因 message。
// 1-based error location and static diagnostic message.
struct issue {
    std::size_t record = 0, column = 0; // one-based, header is record 1
    std::string_view message;
};

// 导出 CSV/TSV 时是否对潜在公式前缀加单引号 ' 转义防 CSV 注入。
// Controls spreadsheet formula-injection neutralization on export.
enum class formulas { preserve, prefix_apostrophe };

namespace detail {

// 向调用方提供的 issue 填入错误位置和说明，然后返回错误码。
// Records the location and message in the caller's issue object when supplied, then returns the
// error code.
inline errc fail(issue* problem, std::size_t record, std::size_t column, std::string_view why,
                 errc code = errc::invalid_data) {
    if (problem) *problem = {record, column, why};
    return code;
}

// 检查单元格是否以 \t/\r/\n 开头，或经 text::trim 去空白后首字符属于 =+-@。
// Detects spreadsheet formula trigger characters.
inline bool needs_prefix(std::string_view s) {
    if (s.empty()) return false;
    if (s[0] == '\t' || s[0] == '\r' || s[0] == '\n') return true;
    auto trimmed = text::trim(s);
    return trimmed && !trimmed->empty() && std::string_view("=+-@").find((*trimmed)[0]) != s.npos;
}

// 仅在含分隔符、引号、换行、UTF-8 BOM、空串或需加公式前缀时加双引号（内部 " 加倍）。
// Quotes and escapes one CSV/TSV field, optionally prefixing '.
inline void field(std::string& out, const std::string& s, char sep, formulas mode) {
    const bool prefix = mode == formulas::prefix_apostrophe && needs_prefix(s);
    if (!prefix && !s.empty() && s.find(sep) == s.npos && s.find_first_of("\"\r\n") == s.npos &&
        // 给以 UTF-8 BOM 开头的字段加引号，保留字段内容。
        // Quote fields beginning with a UTF-8 BOM to preserve their contents.
        s.compare(0, 3, "\xef\xbb\xbf") != 0) {
        out += s;
        return;
    }
    out += '"';
    if (prefix) out += '\'';
    for (char c : s) {
        if (c == '"') out += '"';
        out += c;
    }
    out += '"';
}

// 为 Markdown 单元格转义标记字符，并将换行写为 br 标签。
// Escapes markup characters in a Markdown cell and writes line breaks as br tags.
inline void markdown_field(std::string& out, std::string_view s) {
    for (std::size_t i = 0; i < s.size(); ++i) {
        switch (s[i]) {
        case '\r':
            if (i + 1 < s.size() && s[i + 1] == '\n') ++i;
            out += "<br>";
            break;
        case '\n': out += "<br>"; break;
        case '|': out += "&#124;"; break;
        case '&': out += "&amp;"; break;
        case '<': out += "&lt;"; break;
        case '>': out += "&gt;"; break;
        case '\\': case '*': case '_': case '~': case '\x60': case '[': case ']':
            out += '\\';
            out += s[i];
            break;
        default: out += s[i]; break;
        }
    }
}

} // namespace detail

// 强不变式矩形表格容器（表头唯一非空、所有数据行等宽、全表有效 UTF-8 且无 \0）。
// Validated rectangular table enforcing schema and resource caps.
class sheet {
    row header_;
    std::vector<row> rows_;
    limits cap_;
    std::size_t bytes_ = 0;

    // 私有构造函数。
    // Private constructor binding resource limits.
    explicit sheet(limits cap) : cap_(cap) {}

    // 内部统一导出器：CSV 使用 \r\n 行尾（RFC 4180），TSV 使用 \n。
    // Renders delimited text using CRLF for CSV and LF for TSV.
    std::string delimited(char sep, formulas mode) const {
        std::string out;
        auto write = [&](const row& values) {
            for (std::size_t i = 0; i < values.size(); ++i) {
                if (i) out += sep;
                detail::field(out, values[i], sep, mode);
            }
            out += sep == ',' ? "\r\n" : "\n";
        };
        write(header_);
        for (const auto& values : rows_) write(values);
        return out;
    }

public:
    // 验证非空、无重复、无空空白/NUL 表头并创建空表格。
    // Validates non-empty, unique, non-blank, NUL-free headers and constructs an empty table.
    static result<sheet> make(row names, limits cap = {}, issue* problem = nullptr) {
        if (problem) *problem = {};
        if (names.empty()) return detail::fail(problem, 1, 1, "Missing header");
        if (names.size() > cap.columns || names.size() > cap.cells)
            return detail::fail(problem, 1, 0, "Too many columns", errc::too_large);
        sheet out(cap);
        std::set<std::string_view> seen;
        for (std::size_t i = 0; i < names.size(); ++i) {
            const auto& name = names[i];
            if (name.size() > cap.bytes - out.bytes_)
                return detail::fail(problem, 1, i + 1, "Header too large", errc::too_large);
            auto trimmed = text::trim(name);
            if (!trimmed || trimmed->empty() || name.find('\0') != name.npos)
                return detail::fail(problem, 1, i + 1, "Empty or invalid column name");
            if (!seen.insert(name).second)
                return detail::fail(problem, 1, i + 1, "Duplicate column name");
            out.bytes_ += name.size();
        }
        out.header_ = std::move(names);
        return out;
    }

    const row& header() const noexcept { return header_; }
    const std::vector<row>& rows() const noexcept { return rows_; }

    // 按列名精确查找 0-based 列下标。
    // Looks up column index by exact header name.
    result<std::size_t> column(std::string_view name) const {
        for (std::size_t i = 0; i < header_.size(); ++i)
            if (header_[i] == name) return i;
        return errc::not_found;
    }

    // 追加一行数据，严格校验列宽、行/单元格上限、总字节上限、UTF-8 合法性与无 \0。
    // Appends one row after width, quota, UTF-8, and NUL checks.
    result<void> append(row values, issue* problem = nullptr) {
        if (problem) *problem = {};
        const auto record = rows_.size() + 2, width = header_.size();
        if (values.size() != width || !width)
            return detail::fail(problem, record, (values.size() < width ? values.size() : width) + 1,
                                "Wrong field count");
        if (rows_.size() >= cap_.rows || record > cap_.cells / width)
            return detail::fail(problem, record, 1, "Row or cell limit exceeded", errc::too_large);
        auto total = bytes_;
        for (std::size_t i = 0; i < width; ++i) {
            if (values[i].size() > cap_.bytes - total)
                return detail::fail(problem, record, i + 1, "Table too large", errc::too_large);
            if (values[i].find('\0') != std::string::npos || !text::valid(values[i]))
                return detail::fail(problem, record, i + 1, "Invalid UTF-8 or NUL");
            total += values[i].size();
        }
        rows_.push_back(std::move(values));
        bytes_ = total;
        return {};
    }

    // 导出 RFC 4180 CSV（逗号分隔、\r\n 换行）。
    // Exports CSV.
    std::string csv(formulas mode = formulas::preserve) const { return delimited(',', mode); }
    // 导出 TSV（制表符分隔、\n 换行）。
    // Exports TSV.
    std::string tsv(formulas mode = formulas::preserve) const { return delimited('\t', mode); }

    // 渲染带 --- 分隔行的 GitHub Flavored Markdown 表格。
    // Renders a GFM Markdown table.
    std::string markdown() const {
        std::string out;
        auto write = [&](const row& values) {
            out += '|';
            for (const auto& value : values) {
                out += ' ';
                detail::markdown_field(out, value);
                out += " |";
            }
            out += '\n';
        };
        write(header_);
        out += '|';
        for (std::size_t i = 0; i < header_.size(); ++i) out += " --- |";
        out += '\n';
        for (const auto& values : rows_) write(values);
        return out;
    }
};

// 严格解析 CSV/TSV（仅支持 , 或 \t，剥离前导 BOM，保留引号字段内原始换行，
// 拒绝未闭合引号与引号后尾随字符）。
// Strictly parses CSV/TSV (supports , or \t only, strips leading BOM, preserves newlines inside
// quoted fields, rejects unclosed quotes and trailing chars after closing quotes).
//
// Strict rectangular CSV or TSV. Keep line endings inside quoted fields verbatim.
inline result<sheet> parse(std::string_view input, char delimiter = ',', issue* problem = nullptr,
                           limits cap = {}) {
    if (problem) *problem = {};
    if (delimiter != ',' && delimiter != '\t')
        return detail::fail(problem, 0, 0, "Unsupported delimiter", errc::invalid_argument);
    if (input.size() > cap.bytes) return detail::fail(problem, 0, 0, "Input too large", errc::too_large);
    if (input.substr(0, 3) == "\xef\xbb\xbf") input.remove_prefix(3);
    result<sheet> out = errc::invalid_data;
    auto newline = [&](std::size_t& pos) {
        if (input[pos++] == '\r' && pos < input.size() && input[pos] == '\n') ++pos;
    };
    std::size_t pos = 0, record = 1;
    while (pos < input.size()) {
        if (input[pos] == '\r' || input[pos] == '\n') {
            newline(pos);
            continue;
        }
        row fields;
        for (;;) {
            const auto col = fields.size() + 1;
            if (col > cap.columns || col > cap.cells)
                return detail::fail(problem, record, col, "Too many columns", errc::too_large);
            std::string value;
            if (pos < input.size() && input[pos] == '"') {
                ++pos;
                for (;;) {
                    const auto end = input.find('"', pos);
                    if (end == input.npos) return detail::fail(problem, record, col, "Unclosed quote");
                    value.append(input.data() + pos, end - pos);
                    pos = end + 1;
                    if (pos == input.size() || input[pos] != '"') break;
                    value += '"';
                    ++pos;
                }
                if (pos < input.size() && input[pos] != delimiter && input[pos] != '\r' && input[pos] != '\n')
                    return detail::fail(problem, record, col, "Text after closing quote");
            } else {
                const auto start = pos;
                while (pos < input.size() && input[pos] != delimiter &&
                       input[pos] != '\r' && input[pos] != '\n') {
                    if (input[pos] == '"') return detail::fail(problem, record, col, "Quote in unquoted field");
                    ++pos;
                }
                value.assign(input.data() + start, pos - start);
            }
            fields.push_back(std::move(value));
            if (pos == input.size() || input[pos] != delimiter) break;
            ++pos;
        }
        if (pos < input.size()) newline(pos);
        if (!out) {
            out = sheet::make(std::move(fields), cap, problem);
            if (!out) return out.error();
        } else {
            auto added = out->append(std::move(fields), problem);
            if (!added) return added.error();
        }
        ++record;
    }
    if (!out) return detail::fail(problem, 1, 1, "Missing header");
    return out;
}

} // namespace kaede::table
