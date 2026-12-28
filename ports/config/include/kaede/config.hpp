// config.hpp 按优先级合并嵌入资源、配置文件、环境变量和命令行设置，并记录每项来源。
// config.hpp merges embedded resources, files, environment variables, and command-line settings in
// precedence order and tracks each setting's source.

#pragma once

#include <kaede/app.hpp>
#include <kaede/embed.hpp>
#include <kaede/fs.hpp>
#include <nlohmann/json.hpp>
#include <toml++/toml.hpp>
#include <cmath>
#include <cstdlib>
#include <limits>
#include <map>
#include <set>
#include <type_traits>

namespace kaede::config {

// 配置源描述符：defaults/profile（空则自动发现）、可选 fs::directory 与 file、环境变量白名单映射
// environment（配置键→变量名）以及 argc/argv。
// Configuration source specification.
struct options {
    // Empty selections discover config/default and config/<profile> in the asset index.
    std::string defaults, profile;
    std::optional<fs::directory> directory;
    std::string file;
    std::map<std::string, std::string> environment; // key -> permitted variable
    int argc = 0;
    char** argv = nullptr;
};

namespace detail {
using json = nlohmann::json;

// 校验点分配置键：非空、首尾非 .、无 ..、仅含 [a-zA-Z0-9_-.]。
// Validates dotted configuration key syntax.
inline bool key_valid(std::string_view key) {
    return !key.empty() && key.front() != '.' && key.back() != '.' &&
           key.find("..") == key.npos && key.find_first_not_of(
               "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.") == key.npos;
}

// 类型安全标量提取模板（支持 string、bool、有/无符号整型及浮点），严格校验整型范围与浮点有限性（
// isfinite）。
// Strictly extracts a typed scalar (string, bool, integer, float) with range/finiteness checks.
template<class T>
result<T> scalar(const json& v) {
    if constexpr (std::is_same_v<T, std::string>) {
        if (auto s = v.get_ptr<const std::string*>()) return *s;
    } else if constexpr (std::is_same_v<T, bool>) {
        if (v.is_boolean()) return v.get<bool>();
    } else if constexpr (std::is_integral_v<T>) {
        if (v.is_number_unsigned()) {
            const auto i = v.get<std::uint64_t>();
            if (i <= std::uint64_t(std::numeric_limits<T>::max())) return static_cast<T>(i);
        } else if (v.is_number_integer()) {
            const auto i = v.get<std::int64_t>();
            if constexpr (std::is_signed_v<T>) {
                if (i >= std::numeric_limits<T>::min() && i <= std::numeric_limits<T>::max())
                    return static_cast<T>(i);
            } else if (i >= 0 && std::uint64_t(i) <= std::numeric_limits<T>::max()) {
                return static_cast<T>(i);
            }
        }
    } else {
        static_assert(std::is_floating_point_v<T>, "expected string, boolean or number");
        if (v.is_number()) {
            const double number = v.get<double>();
            if (std::isfinite(number) && std::abs(number) <= std::numeric_limits<T>::max())
                return static_cast<T>(number);
        }
    }
    return errc::invalid_data;
}
} // namespace detail

// 不可变配置快照对象，记录每个键的值、覆盖来源 source 与是否原始字符串 raw，提供 operator bool()
// 检错。
// Loaded configuration snapshot retaining value provenance (source).
class settings {
    using json = detail::json;
    // 内部表项：json value、std::string source、bool raw。
    // Internal stored value with source tag and raw-string flag.
    struct entry {
        json value;
        std::string source;
        bool raw;
    };
    std::map<std::string, entry, std::less<>> values_;
    kaede::error failure_{errc::ok};
    std::string problem_;

    // 记录首个错误及其来源位置并恒返回 false。
    // Records the first load error and its provenance, returning false.
    bool fail(kaede::error e, std::string where) {
        failure_ = e;
        problem_ = std::move(where);
        return false;
    }
    // 校验键名与标量类型（禁止对象/数组/null/NaN/Inf）后写入或覆盖 values_。
    // Validates and inserts/overrides one configuration entry.
    bool put(const std::string& key, json value, const std::string& source, bool raw = false) {
        if (!detail::key_valid(key) || !(value.is_string() || value.is_boolean() || value.is_number()) ||
            (value.is_number_float() && !std::isfinite(value.get<double>())))
            return fail({errc::invalid_data}, source + " " + key);
        values_.insert_or_assign(key, entry{std::move(value), source, raw});
        return true;
    }
    // 递归扁平化 TOML 表为点分键（拒绝键段内自带 . 及非标量值）。
    // Recursively flattens a toml::table into dotted keys.
    bool table(const toml::table& object, const std::string& prefix, const std::string& source) {
        for (const auto& [name, node] : object) {
            const auto key = prefix + std::string(name.str());
            if (!detail::key_valid(key) || name.str().find('.') != std::string_view::npos)
                return fail({errc::invalid_data}, source + " " + key);
            if (auto child = node.as_table()) {
                if (!table(*child, key + ".", source)) return false;
                continue;
            }
            json value;
            if (auto p = node.as_string()) value = p->get();
            else if (auto p = node.as_boolean()) value = p->get();
            else if (auto p = node.as_integer()) value = p->get();
            else if (auto p = node.as_floating_point()) value = p->get();
            if (!put(key, std::move(value), source)) return false;
        }
        return true;
    }
    // 递归扁平化 JSON 对象为点分键（拒绝非对象根节点与含 . 的键段）。
    // Recursively flattens a JSON object into dotted keys.
    bool object(const json& root, const std::string& prefix, const std::string& source) {
        if (!root.is_object()) return fail({errc::invalid_data}, source);
        for (auto it = root.begin(); it != root.end(); ++it) {
            auto key = prefix + it.key();
            if (!detail::key_valid(key) || it.key().find('.') != std::string::npos)
                return fail({errc::invalid_data}, source + " " + key);
            if (it->is_object()) {
                if (!object(*it, key + ".", source)) return false;
            } else if (!put(key, *it, source)) return false;
        }
        return true;
    }
    // 带 SAX 钩子的严格 JSON 解析：拒绝 \0、深度 > 64、任何数组以及同层重复键。
    // Strict JSON parser rejecting NUL, nesting > 64, arrays, and duplicate keys.
    bool parse_json(const std::string& data, const std::string& source) {
        // Check keys before the JSON DOM could silently overwrite a duplicate.
        using event = json::parse_event_t;
        std::vector<std::set<std::string>> keys;
        bool valid = data.find('\0') == data.npos;
        auto check = [&](int depth, event kind, json& value) {
            if (!valid || depth > 64 || kind == event::array_start) return valid = false;
            if (kind == event::object_start) keys.emplace_back();
            if (kind == event::object_end) keys.pop_back();
            if (kind == event::key && !keys.back().insert(value.get<std::string>()).second)
                valid = false;
            return valid;
        };
        auto root = json::parse(data, check, false);
        if (!valid) return fail({errc::invalid_data}, source);
        return object(root, "", source);
    }
    // 依据扩展名（仅 .json 或 .toml）分发解析，兼顾 TOML_EXCEPTIONS 开/关两种构建配置。
    // Dispatches .json or .toml parsing (exception-safe and no-exception builds).
    bool parse(result<std::string> data, const std::string& source) {
        if (!data) return fail(data.error(), source);
        auto dot = source.rfind('.');
        if (dot == source.npos) return fail({errc::invalid_argument}, source);
        if (source.compare(dot, source.npos, ".json") == 0)
            return parse_json(*data, source);
        if (source.compare(dot, source.npos, ".toml") != 0)
            return fail({errc::invalid_argument}, source);
#if TOML_EXCEPTIONS
        try {
            return table(toml::parse(*data), "", source);
        } catch (const toml::parse_error&) {
            return fail({errc::invalid_data}, source);
        }
#else
        auto doc = toml::parse(*data);
        if (!doc) return fail({errc::invalid_data}, source);
        return table(doc.table(), "", source);
#endif
    }
    // 若 name 为空则自动探测 base.toml 与 base.json。若两者同时存在报错 invalid_data 消除歧义。
    // Discovers an embedded TOML or JSON asset (fails if both exist).
    bool asset(std::string name, const std::string& base) {
        if (name.empty()) {
            for (const char* ext : {".toml", ".json"}) {
                if (!embed::find(base + ext)) continue;
                if (!name.empty()) return fail({errc::invalid_data}, "embed:" + base);
                name = base + ext;
            }
        }
        return name.empty() || parse(embed::text(name), "embed:" + name);
    }
    // 按固定 5 层优先级依次加载：默认资源 → profile 资源 → 沙盒文件 → 白名单环境变量 → CLI --set。
    // Loads all 5 configuration layers in fixed precedence order.
    void read(const options& opt) {
        if (!asset(opt.defaults, "config/default") ||
            !asset(opt.profile, "config/" + std::string(app::current().profile()))) return;
        if (!opt.file.empty()) {
            if (!opt.directory) {
                fail({errc::invalid_argument}, "file:" + opt.file);
                return;
            }
            if (!parse(opt.directory->read_text(opt.file), "file:" + opt.file)) return;
        }
        for (const auto& [key, name] : opt.environment) {
            if (!detail::key_valid(key) || name.empty() || name.find('=') != name.npos ||
                // 环境变量映射只接受普通变量名。
                // Accept only plain environment variable names in the mapping.
                name.find('\0') != name.npos) {
                fail({errc::invalid_argument}, "env:" + name);
                return;
            }
            if (auto value = std::getenv(name.c_str()))
                if (!put(key, value, "env:" + name, true)) return;
        }
        if (opt.argc < 0 || (opt.argc && !opt.argv)) {
            fail({errc::invalid_argument}, "argv");
            return;
        }
        for (int i = 1; i < opt.argc; ++i) {
            std::string arg(opt.argv[i]);
            if (arg == "--") break;
            if (arg == "--set" && i + 1 < opt.argc) arg = opt.argv[++i];
            else if (arg.compare(0, 6, "--set=") == 0) arg.erase(0, 6);
            else if (arg != "--set") continue;
            auto eq = arg.find('=');
            if (eq == arg.npos || !detail::key_valid(arg.substr(0, eq))) {
                fail({errc::invalid_argument}, "argv --set");
                return;
            }
            if (!put(arg.substr(0, eq), arg.substr(eq + 1), "argv", true)) return;
        }
    }
public:
    // 构造函数，立即执行 read(opt)。
    // Constructs and immediately loads configuration.
    explicit settings(const options& opt) { read(opt); }
    explicit operator bool() const { return failure_.code == errc::ok; }
    // 返回加载错误（成功为 errc::ok）。
    // Returns load error status.
    kaede::error error() const { return failure_; }
    // 返回出错的来源及键定位串（如 file:app.toml 或 argv --set）。
    // Returns offending source/key description.
    const std::string& problem() const { return problem_; }
    // 查询某个键最终生效的来源标签（如 env:PORT、argv）。
    // Returns provenance label for key, or empty if absent.
    std::string_view source(std::string_view key) const {
        auto it = values_.find(key);
        if (it == values_.end()) return {};
        return it->second.source;
    }
    // 读取必填键并按 T 解码。raw 字符串读作非字符串时会拒绝 [/{/" 前缀防止注入复杂结构。
    // Reads a required typed key. Parses raw strings strictly as JSON scalars when T !=
    // std::string.
    template<class T>
    result<T> require(std::string_view key) const {
        if (!*this) return failure_;
        if (!detail::key_valid(key)) return errc::invalid_argument;
        auto it = values_.find(key);
        if (it == values_.end()) return errc::not_found;
        auto& e = it->second;
        if (e.raw && !std::is_same_v<T, std::string>) {
            auto& text = e.value.get_ref<const std::string&>();
            if (text.find_first_of("[{\"") != text.npos) return errc::invalid_data;
            return detail::scalar<T>(json::parse(text, nullptr, false));
        }
        return detail::scalar<T>(e.value);
    }
    // require<T>(key) 的同义封装。
    // Alias for require<T>(key).
    template<class T>
    result<T> get(std::string_view key) const { return require<T>(key); }
    // 读取可选键。仅当配置本身加载成功且该键为 not_found 时返回 fallback（类型错误仍报错）。
    // Returns fallback only when the key is missing on a valid configuration.
    template<class T>
    result<T> get(std::string_view key, T fallback) const {
        auto value = require<T>(key);
        if (*this && value.error().code == errc::not_found) return fallback;
        return value;
    }
};

// 推荐入口工厂函数。
// Recommended entry-point factory functions.
inline settings load(const options& opt = {}) { return settings(opt); }
// 推荐入口工厂函数。
// Recommended entry-point factory functions.
inline settings load(int argc, char** argv, options opt = {}) {
    opt.argc = argc;
    opt.argv = argv;
    return load(opt);
}

} // namespace kaede::config
