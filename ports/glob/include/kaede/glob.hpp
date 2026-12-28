// glob.hpp 在内存中匹配带通配符的 UTF-8 相对路径。
// glob.hpp matches UTF-8 relative paths with wildcards in memory.

#pragma once

#include <kaede/result.hpp>
#include <kaede/text.hpp>
#include <string>
#include <string_view>
#include <vector>

namespace kaede::glob {

namespace detail {

// 校验可移植相对路径：长度 1–4096、合法 UTF-8、无 \/:/\0、逐段非空且非 ./..。
// Validates a portable relative POSIX-style path.
//
// Treat names as portable relative paths. No filesystem access or normalization.
inline bool relative(std::string_view path) {
    if (path.empty() || path.size() > 4096 || path.find_first_of("\\:") != path.npos ||
        path.find('\0') != path.npos || !text::valid(path)) return false;
    while (true) {
        const auto slash = path.find('/');
        const auto part = path.substr(0, slash);
        if (part.empty() || part == "." || part == "..") return false;
        if (slash == path.npos) return true;
        path.remove_prefix(slash + 1);
    }
}

// 在已校验 UTF-8 字符串上跳过一个完整码点（跳过 0xc0 == 0x80 续字节）。
// Advances index i by one UTF-8 code point in a validated string.
//
// The full path is already validated. Move past one UTF-8 code point.
inline std::size_t advance(std::string_view part, std::size_t i) noexcept {
    ++i;
    while (i < part.size() && (static_cast<unsigned char>(part[i]) & 0xc0) == 0x80) ++i;
    return i;
}

// 线性回溯匹配单个路径段：* 匹配任意字符序列，? 精确匹配一个 UTF-8 码点。
// Backtracking matcher for one path component (* and UTF-8 ?).
inline bool component(std::string_view mask, std::string_view name) noexcept {
    std::size_t i = 0, j = 0, star = mask.npos, retry = 0;
    while (j < name.size()) {
        if (i < mask.size() && mask[i] == '*') {
            star = i++;
            retry = j;
        } else if (i < mask.size() && mask[i] == '?') {
            ++i;
            j = advance(name, j);
        } else if (i < mask.size() && mask[i] == name[j]) {
            ++i;
            ++j;
        } else if (star != mask.npos) {
            i = star + 1;
            retry = advance(name, retry);
            j = retry;
        } else return false;
    }
    while (i < mask.size() && mask[i] == '*') ++i;
    return i == mask.size();
}

} // namespace detail

// 已编译的 Glob 分段模式，仅由 compile 构造。
// Compiled segment-wise glob pattern.
class pattern {
    std::vector<std::string> parts_;
    pattern() = default;
    friend result<pattern> compile(std::string_view);

public:
    // 校验候选路径后按段匹配，整段 ** 使用回溯指针匹配 0 个或多个完整目录层级。
    // Matches a validated path against compiled segments with ** backtracking.
    bool matches(std::string_view path) const {
        if (!detail::relative(path)) return false;
        std::size_t i = 0, start = 0, star = path.npos, retry = 0;
        auto next = [&](std::size_t pos) {
            const auto end = path.find('/', pos);
            return end == path.npos ? path.size() : end + 1;
        };
        // A whole "**" component consumes zero or more complete path components.
        while (start < path.size()) {
            if (i < parts_.size() && parts_[i] == "**") {
                star = i++;
                retry = start;
                continue;
            }
            const auto slash = path.find('/', start);
            if (i < parts_.size() && detail::component(parts_[i], path.substr(start, slash - start))) {
                ++i;
                start = slash == path.npos ? path.size() : slash + 1;
            } else if (star != path.npos) {
                i = star + 1;
                start = retry = next(retry);
            } else return false;
        }
        while (i < parts_.size() && parts_[i] == "**") ++i;
        return i == parts_.size();
    }

    // 从路径列表中筛选所有匹配项并保持原顺序。
    // Filters a vector of paths preserving order.
    std::vector<std::string> select(const std::vector<std::string>& names) const {
        std::vector<std::string> out;
        for (const auto& name : names)
            if (matches(name)) out.push_back(name);
        return out;
    }
};

// 验证并切分模式。超 4096 字节返回 too_large，非法路径或段内混用 **（如 foo**bar）返回
// invalid_argument。
// Compiles a glob mask rejecting invalid paths and partial ** segments.
inline result<pattern> compile(std::string_view mask) {
    if (mask.size() > 4096) return errc::too_large;
    if (!detail::relative(mask)) return errc::invalid_argument;
    pattern out;
    while (true) {
        const auto slash = mask.find('/');
        const auto part = mask.substr(0, slash);
        if (part != "**" && part.find("**") != part.npos) return errc::invalid_argument;
        out.parts_.emplace_back(part);
        if (slash == mask.npos) break;
        mask.remove_prefix(slash + 1);
    }
    return out;
}

} // namespace kaede::glob
