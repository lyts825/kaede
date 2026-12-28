// project.hpp 封装在宿主机上查询、构建和运行 Kaede 工作区所需的 CLI 调用。
// project.hpp wraps Kaede CLI calls for inspecting, building, and running a workspace on the host.

#pragma once

#include <kaede/process.hpp>
#include <nlohmann/json.hpp>
#include <algorithm>
#include <climits>
#include <map>
#include <optional>
#include <set>
#include <string_view>

namespace kaede::project {

using json = nlohmann::json;

// CLI 执行结果：status（kaede 自身退出码）、可选 child_exit（仅当应用实际启动并退出时设置）、
// out/err、解析后的 JSON data 与尾部 diagnostic。
// Result of invoking one kaede CLI command.
struct command {
    int status = -1;                    // kaede exit status
    std::optional<int> child_exit;      // set only when an application exited
    std::string out, err;
    json data, diagnostic;
    explicit operator bool() const { return status == 0; }
    // 从 diagnostic JSON 对象中提取诊断码字段 "code"，缺失返回空串。
    // Extracts the diagnostic code string, if any.
    std::string code() const {
        return diagnostic.is_object() ? diagnostic.value("code", "") : "";
    }
};

// workspace::run 参数包：环境名、子进程参数、stdin、工作目录、read/write/manage 沙盒目录授权、
// allow_env、max_threads 与 timeout。
// Launch options for workspace::run.
struct run_options {
    std::string environment;
    std::vector<std::string> args;
    std::string input;
    std::filesystem::path directory;
    std::map<std::string, std::string> read, write, manage;
    std::vector<std::string> allow_env;
    int max_threads = 0;
    std::string timeout;
};

// 去重后的依赖图节点摘要（id, name, version, 合并后的 features 集合）。
// Deduplicated dependency graph node summary.
class dependency {
    std::string id_, name_, version_;
    std::set<std::string> features_;
public:
    explicit dependency(const json& node) : id_(node.value("id", "")), name_(node.value("name", "")),
        version_(node.value("version", "")) {}
    // 返回依赖唯一 ID。
    // Returns dependency ID.
    const std::string& id() const { return id_; }
    // 返回依赖包名。
    // Returns dependency name.
    const std::string& name() const { return name_; }
    // 返回依赖版本号。
    // Returns dependency version.
    const std::string& version() const { return version_; }
    // 返回跨目标合并后的已启用特性集合。
    // Returns merged enabled features set.
    const std::set<std::string>& features() const { return features_; }
    // 将 JSON 节点中的 "features" 数组并入 features_。
    // Merges "features" entries from another graph occurrence.
    void merge_features(const json& node) {
        if (node.contains("features"))
            for (auto& f : node["features"]) features_.insert(f.get<std::string>());
    }
};

// 构建目标摘要：package, name, kind, triple, profile。
// Summary of one workspace build target.
struct target {
    std::string package, name, kind, triple, profile;
};

namespace detail {
// 构造本地合成失败 command（status = -1, err = message）。
// Constructs a synthetic failed command.
inline command failed(const std::string& message) {
    command c;
    c.err = message;
    return c;
}

// 校验环境/目标/包选择器：空或非 - 开头且仅含 [a-zA-Z0-9_.-/]，防止参数注入被 CLI 当作选项解析。
// Validates selectors to prevent leading-dash option injection.
inline bool selector(const std::string& text) {
    return text.empty() || (text.front() != '-' && text.find_first_not_of(
        "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-/") == text.npos);
}

// 在依赖图 nodes 中查找根节点 root 对应的包名。
// Resolves the root package name of a metadata graph.
inline std::string package_name(const json& graph) {
    for (auto& node : graph["nodes"])
        if (node["id"] == graph["root"]) return node.value("name", "");
    return graph.value("root", "");
}

// 从 stderr 尾部反向定位 kaede 针对当前命令输出的完整 JSON 诊断。若为 run 的
// RUN_FAILED/WASI_EXEC_FAILED 则提取 child_exit 并截去诊断后缀还原应用原始 stderr。
// Parses trailing CLI JSON diagnostic and separates child_exit from app stderr.
//
// Application stderr may end without a newline. Only consume a complete
// trailing diagnostic emitted by the manager for this exact command.
inline void diagnostic(command& c, const std::string& name) {
    for (size_t pos = c.err.rfind('{'); pos != std::string::npos;) {
        if (c.err.compare(pos, 8, "{\"code\":") == 0 || c.err.compare(pos, 17, "{\"compatibility\":") == 0) {
            auto v = json::parse(c.err.begin() + pos, c.err.end(), nullptr, false);
            if (v.is_object() && v.value("command", "") == name && v.contains("code")) {
                c.diagnostic = std::move(v);
                if (name == "run" && (c.code() == "RUN_FAILED" || c.code() == "WASI_EXEC_FAILED") &&
                    c.diagnostic.contains("child_exit") && c.diagnostic["child_exit"].is_number_integer()) {
                    auto exit = c.diagnostic["child_exit"].get<std::int64_t>();
                    if (exit >= 0 && exit <= INT_MAX) c.child_exit = static_cast<int>(exit);
                    c.err.resize(pos);
                }
                return;
            }
        }
        if (!pos) break;
        pos = c.err.rfind('{', pos - 1);
    }
}
} // namespace detail

// 绑定项目根目录、kaede 路径与默认环境的控制类，构造时自动拉取并校验 schema v2 元数据。
// Main workspace automation handle validating schema v2 metadata.
class workspace {
    using arguments = std::vector<std::string>;
    std::filesystem::path program_;
    std::string root_, environment_;
    command metadata_, last_test_;

    command call(arguments args, const std::string& env = {}, bool result_json = true,
                 const run_options* run = nullptr) const {
        if (root_.empty()) return detail::failed("invalid project path");
        const auto& selected = env.empty() && args.front() != "lock" && args.front() != "clean"
            ? environment_ : env;
        if (!detail::selector(selected)) return detail::failed("invalid environment name");
        args.insert(args.end(), {"--project", root_, "--diagnostic-format=json", "--quiet"});
        if (!selected.empty()) args.insert(args.end(), {"--env-name", selected});
        if (run && !run->args.empty()) {
            args.push_back("--");
            args.insert(args.end(), run->args.begin(), run->args.end());
        }
        command c;
        c.status = detail::invoke(program_, args, run ? run->directory : std::filesystem::path{},
                                  run ? run->input : std::string{}, c.out, c.err);
        if (c.status > 0) detail::diagnostic(c, args.front());
        if (c && run) c.child_exit = 0;
        if (result_json && (c || !c.out.empty())) {
            c.data = json::parse(c.out, nullptr, false);
            if (c && !c.data.is_object()) return detail::failed("invalid kaede JSON response");
        }
        return c;
    }

    // 私有辅助：组装 build --frozen --json [target] [--bundle --sbom]。
    // Builds frozen build/bundle CLI invocations.
    command build_command(const std::string& env, const std::string& target, bool bundle) const {
        if (!detail::selector(target)) return detail::failed("invalid build target");
        arguments args{"build", "--frozen", "--json"};
        if (!target.empty()) args.push_back(target);
        if (bundle) args.insert(args.end(), {"--bundle", "--sbom"});
        return call(std::move(args), env);
    }

public:
    explicit workspace(const std::string& root, const std::string& executable = {},
                       const std::string& env = {}) : program_(detail::executable(executable)), environment_(env) {
        std::error_code ec;
        if (!root.empty() && root.find('\0') == root.npos) {
            auto path = std::filesystem::absolute(std::filesystem::u8path(root), ec);
            if (!ec) root_ = detail::utf8(path);
        }
        refresh();
    }
    // 重新执行 metadata --format-version 2 --offline 并校验 schema_version == 2 与必备字段。
    // Refreshes and validates cached workspace metadata.
    bool refresh() {
        metadata_ = metadata();
        if (metadata_ && (metadata_.data.value("schema_version", 0) != 2 ||
                          !metadata_.data.contains("workspace") || !metadata_.data.contains("graphs")))
            metadata_ = detail::failed("expected kaede metadata format 2");
        return bool(metadata_);
    }
    explicit operator bool() const { return bool(metadata_); }
    // 返回最近一次元数据命令结果。
    // Returns cached metadata command.
    const command& info() const { return metadata_; }
    command metadata(const std::string& env = {}) const {
        return call({"metadata", "--format-version", "2", "--offline"}, env);
    }
    // 返回规范化工作区根目录路径。
    // Returns workspace root path.
    std::string root() const {
        if (!*this) return root_;
        return metadata_.data["workspace"].value("root", root_);
    }
    // 返回工作区成员列表。
    // Returns workspace member names.
    arguments members() const {
        if (!*this) return {};
        return metadata_.data["workspace"].value("members", arguments{});
    }
    // 返回工作区定义的环境名称列表。
    // Returns declared environment names.
    arguments environments() const {
        if (!*this) return {};
        return metadata_.data["workspace"].value("environments", arguments{});
    }
    // 从各环境依赖图中提取根包的目标清单。
    // Lists resolved build targets from metadata graphs.
    std::vector<target> targets() const {
        std::vector<target> result;
        if (*this) for (auto& g : metadata_.data["graphs"]) {
            for (auto& p : g["packages"]) {
                if (p["id"] != g["root"]) continue;
                for (auto& t : p["targets"]) if (t["name"] == g["target_name"])
                    result.push_back({detail::package_name(g), t.value("name", ""), t.value("kind", ""),
                                      g.value("target", ""), g.value("profile", "")});
            }
        }
        return result;
    }
    // 跨所有图汇总去重非根依赖并合并启用的 features。
    // Lists deduplicated dependencies with merged feature sets.
    std::vector<dependency> dependencies() const {
        std::map<std::string, dependency> unique;
        if (*this) for (auto& g : metadata_.data["graphs"]) {
            for (auto& n : g["nodes"]) if (n["id"] != g["root"]) {
                auto it = unique.try_emplace(n.value("id", ""), n).first;
                it->second.merge_features(n);
            }
        }
        std::vector<dependency> result;
        for (auto& item : unique) result.push_back(std::move(item.second));
        return result;
    }
    command tree(const std::string& name = {}) const {
        if (!detail::selector(name)) return detail::failed("invalid package name");
        arguments args{"tree", "--json", "--offline"};
        if (!name.empty()) args.push_back(name);
        return call(std::move(args));
    }
    // 内部调用 tree(name) 提取从根包到目标依赖的所有引入路径链。
    // Returns all dependency chains explaining why name is included.
    std::vector<arguments> why(const std::string& name) const {
        std::vector<arguments> paths;
        if (name.empty() || !*this) return paths;
        auto matches = tree(name);
        if (matches) for (auto& g : matches.data["graphs"]) {
            std::string root = g.value("root", "");
            for (auto& graph : metadata_.data["graphs"])
                if (graph["root"] == root) { root = detail::package_name(graph); break; }
            for (auto& match : g["matches"]) {
                arguments path{root};
                for (auto& edge : match["path"]) path.push_back(edge.value("name", ""));
                paths.push_back(std::move(path));
            }
        }
        return paths;
    }

    // 执行 lock --check --offline --json 校验锁文件一致性。
    // Runs offline lockfile verification.
    command lock_check() const { return call({"lock", "--check", "--offline", "--json"}); }
    // 执行 lock --dry-run --offline --json [--upgrade] 并验证响应含 dry_run: true。
    // Previews lockfile changes without modifying disk.
    command lock_diff(bool upgrade = false) const {
        arguments args{"lock", "--dry-run", "--offline", "--json"};
        if (upgrade) args.push_back("--upgrade");
        auto preview = call(std::move(args));
        if (preview && !preview.data.value("dry_run", false)) return detail::failed("expected lock preview");
        return preview;
    }
    // 无参重载，等价于 lock_diff()。
    // Shorthand for lock_diff().
    command diff() const { return lock_diff(); }
    // 对比两个环境的元数据图快照，返回 RFC 6902 json::diff 补丁。
    // Computes JSON Patch diff between two environment metadata snapshots.
    command diff(const std::string& before, const std::string& after) const {
        auto a = metadata(before);
        if (!a) return a;
        auto b = metadata(after);
        if (!b) return b;
        auto snapshot = [](const json& doc) {
            json result = json::object();
            for (auto& g : doc["graphs"])
                result[g.value("root", "")][g.value("target_name", "")] =
                    {{"target", g["target"]}, {"profile", g["profile"]}, {"nodes", g["nodes"]}};
            return result;
        };
        command changes;
        changes.status = 0;
        changes.data = json::diff(snapshot(a.data), snapshot(b.data));
        changes.out = changes.data.dump();
        return changes;
    }

    command env_check(const std::string& env = {}) const {
        return call({"env", "check", "--offline", "--json"}, env);
    }
    command build(const std::string& env = {}, const std::string& target = {}) const {
        return build_command(env, target, false);
    }
    command bundle(const std::string& env = {}, const std::string& target = {}) const {
        return build_command(env, target, true);
    }
    // 执行 clean [--dist] 清理构建产物或分发目录。
    // Runs kaede clean (optionally --dist).
    command clean(bool dist = false) const {
        arguments args{"clean"};
        if (dist) args.push_back("--dist");
        return call(std::move(args), {}, false);
    }
    command test(const std::string& env = {}, const std::string& target = {}) {
        if (!detail::selector(target)) return last_test_ = detail::failed("invalid test target");
        arguments args{"test", "--json", "--frozen"};
        if (!target.empty()) args.push_back(target);
        return last_test_ = call(std::move(args), env);
    }
    // 返回最近一次 test() 的 "tests" JSON 数组（未运行返回空数组）。
    // Returns "tests" array from the latest test() call.
    json test_results() const {
        return last_test_.data.is_object() ? last_test_.data.value("tests", json::array()) : json::array();
    }

    command run(const std::string& target, const run_options& opt = {}) const {
        if (!detail::selector(target)) return detail::failed("invalid run target");
        arguments args{"run", "--frozen"};
        if (!target.empty()) args.push_back(target);
        if (opt.max_threads) args.insert(args.end(), {"--max-threads", std::to_string(opt.max_threads)});
        if (!opt.timeout.empty()) args.push_back("--timeout=" + opt.timeout);
        for (auto& [k, v] : opt.read) args.push_back("--allow-dir=" + k + "=" + v);
        for (auto& [k, v] : opt.write) args.push_back("--allow-write-dir=" + k + "=" + v);
        for (auto& [k, v] : opt.manage) args.push_back("--allow-manage-dir=" + k + "=" + v);
        for (auto& k : opt.allow_env) args.push_back("--allow-env=" + k);
        return call(std::move(args), opt.environment, false, &opt);
    }
};

// 绑定工作区目录、可执行文件和可选环境，供后续 CLI 调用。
// Binds a workspace root, executable, and optional environment for subsequent CLI calls.
inline workspace open(const std::string& root = ".", const std::string& executable = {},
                      const std::string& env = {}) {
    return workspace(root, executable, env);
}

} // namespace kaede::project
