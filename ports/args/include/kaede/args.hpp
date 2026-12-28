// args.hpp 按声明解析长短选项、选项值和位置参数。
// args.hpp parses short and long options, option values, and positional arguments against a
// declared specification.

#pragma once

#include <kaede/result.hpp>
#include <functional>
#include <initializer_list>
#include <map>
#include <optional>
#include <string>
#include <string_view>
#include <vector>

namespace kaede::args {

// 选项基数类别：布尔开关 flag、单值 value（重复报错）、多值 many（允许多次出现）。
// Option cardinality: boolean flag, single value, or repeatable multi-value.
enum class kind { flag, value, many };

// 选项声明项：name、char alias = 0、kind type = kind::flag。
// Option specification entry.
struct option {
    std::string_view name;
    char alias = 0;
    kind type = kind::flag;
};

// 错误诊断结构：出错的 argv 下标 index（0 表示声明无效）与绝不包含用户值的静态描述 message。
// Parse error detail with argv index and static message (never echoes values).
struct issue {
    int index = 0;             // argv index, or 0 for invalid declarations
    std::string_view message;  // static text, never includes an option value
};

// 解析结果容器，以透明比较器 std::map<std::string, std::vector<std::string>, std::less<>>
// 存储选项并保留位置参数列表 positionals()。
// Parsed result holding options (heterogeneous lookup) and positional arguments.
class arguments {
    std::map<std::string, std::vector<std::string>, std::less<>> options_;
    std::vector<std::string> positional_;
    friend result<arguments> parse(int, const char* const*, std::initializer_list<option>, issue*);

public:
    // 检查选项是否在命令行出现（无需构造临时 std::string）。
    // Checks if option name was supplied.
    bool has(std::string_view name) const { return options_.find(name) != options_.end(); }

    // 返回指定选项的全部值。未出现时返回共享静态空向量。
    // Returns all values for name, or a static empty vector.
    const std::vector<std::string>& values(std::string_view name) const {
        static const std::vector<std::string> empty;
        const auto it = options_.find(name);
        return it == options_.end() ? empty : it->second;
    }

    // 返回指定选项的最后一个值视图（未出现返回 std::nullopt）。
    // Returns the last value view for name, if any.
    std::optional<std::string_view> get(std::string_view name) const {
        const auto& list = values(name);
        if (list.empty()) return std::nullopt;
        return list.back();
    }

    const std::vector<std::string>& positionals() const noexcept { return positional_; }
};

namespace detail {

// 判断 ASCII 字母 a-z/A-Z，用于约束选项名首字符与短选项别名。
// Checks ASCII letter for option name heads and short aliases.
constexpr bool letter(char c) noexcept {
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z');
}

// 校验选项声明合法性：名称须字母开头且仅含字母/数字/-/_，别名须为字母或 0，类型须为有效 kind。
// Validates option declaration syntax and kind.
inline bool valid(const option& opt) {
    if (opt.name.empty() || !letter(opt.name.front()) || (opt.alias && !letter(opt.alias)))
        return false;
    for (char c : opt.name)
        if (!letter(c) && !(c >= '0' && c <= '9') && c != '-' && c != '_') return false;
    return opt.type == kind::flag || opt.type == kind::value || opt.type == kind::many;
}

} // namespace detail

// 执行完整校验与解析。非法参数、空指针、重复/非法声明、未知选项、重复单值选项、缺失值均返回
// errc::invalid_argument。
// Performs full validation and parsing. Returns errc::invalid_argument on invalid args, null
// pointers, duplicate/invalid specs, unknown options, repeated single-value options, or missing
// values.
inline result<arguments> parse(int argc, const char* const* argv,
                               std::initializer_list<option> specs, issue* problem = nullptr) {
    if (problem) *problem = {};
    auto fail = [&](int i, std::string_view message) -> result<arguments> {
        if (problem) *problem = {i, message};
        return errc::invalid_argument;
    };
    if (argc < 0 || (argc && !argv)) return fail(0, "Invalid argument list");
    for (int i = 0; i < argc; ++i)
        if (!argv[i]) return fail(i, "Null argument");

    std::map<std::string_view, const option*> names;
    std::map<char, const option*> aliases;
    for (const auto& spec : specs) {
        if (!detail::valid(spec)) return fail(0, "Invalid option declaration");
        if (!names.emplace(spec.name, &spec).second ||
            (spec.alias && !aliases.emplace(spec.alias, &spec).second))
            return fail(0, "Duplicate option declaration");
    }

    arguments out;
    bool stopped = false;
    for (int i = 1; i < argc; ++i) {
        std::string_view token(argv[i]);
        if (stopped || token.size() < 2 || token.front() != '-') {
            out.positional_.emplace_back(token);
            continue;
        }
        if (token == "--") {
            stopped = true;
            continue;
        }
        const bool long_form = token[1] == '-';
        token.remove_prefix(long_form ? 2 : 1);
        while (!token.empty()) {
            const option* spec;
            if (long_form) {
                const auto split = token.find('=');
                const auto it = names.find(token.substr(0, split));
                if (it == names.end()) return fail(i, "Unknown option");
                spec = it->second;
                token = split == token.npos ? std::string_view{} : token.substr(split);
            } else {
                const auto it = aliases.find(token.front());
                if (it == aliases.end()) return fail(i, "Unknown short option");
                spec = it->second;
                token.remove_prefix(1);
            }
            auto entry = out.options_.try_emplace(std::string(spec->name));
            if (!entry.second && spec->type != kind::many) return fail(i, "Repeated option");
            if (spec->type == kind::flag) {
                if (long_form && !token.empty()) return fail(i, "Flag does not take a value");
                continue;
            }
            if (!token.empty()) {
                if (token.front() == '=') token.remove_prefix(1);
            } else {
                if (i + 1 == argc) return fail(i, "Missing option value");
                token = argv[i + 1];
                // Accept negative numbers. Use --key=-name for other leading dashes.
                if (token.size() > 1 && token[0] == '-' && !(token[1] >= '0' && token[1] <= '9'))
                    return fail(i, "Missing option value");
                ++i;
            }
            entry.first->second.emplace_back(token);
            break;
        }
    }
    return out;
}

} // namespace kaede::args
