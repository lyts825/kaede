// test.hpp 在宿主机上跨构建或运行环境执行用例并记录断言结果。
// test.hpp runs cases across host build or execution environments and records assertion results.

#pragma once

#include <kaede/project.hpp>
#include <xxhash.h>
#include <memory>

namespace kaede::test {

namespace detail {
namespace files = std::filesystem;
using project::detail::temporary;

// 校验测试夹具/输出相对路径：拒绝空串、\/:/\0、根路径及 ./.. 分量。
// Validates safe relative fixture/output paths.
inline bool relative(const std::string& name) {
    if (name.empty() || name.find_first_of("\\:") != name.npos || name.find('\0') != name.npos) return false;
    auto path = files::u8path(name);
    if (path.has_root_path()) return false;
    for (const auto& part : path) if (part.empty() || part == "." || part == "..") return false;
    return true;
}

// 在临时工作目录内按需创建父目录并写入二进制测试夹具文件。
// Writes a binary fixture file inside the test workspace.
inline bool fixture(const files::path& dir, const std::string& name, const std::string& data) {
    if (!relative(name)) return false;
    auto path = dir / files::u8path(name);
    std::error_code ec;
    files::create_directories(path.parent_path(), ec);
    if (ec) return false;
    std::ofstream file(path, std::ios::binary);
    file.write(data.data(), data.size());
    file.close();
    return bool(file);
}

// 逐段检查 symlink_status 拒绝任何符号链接，确认普通文件后经 project::detail::read_file 读取（上限
// 32 MiB）。
// Safely reads a regular output file while rejecting symlinks at every segment.
inline bool output(const files::path& dir, const std::string& name, std::string& data) {
    if (dir.empty() || !relative(name)) return false;
    std::error_code ec;
    auto file = dir;
    for (const auto& part : files::u8path(name)) {
        file /= part;
        if (files::is_symlink(files::symlink_status(file, ec)) || ec) return false;
    }
    return files::is_regular_file(file, ec) && !ec && project::detail::read_file(file, data);
}

// 单个环境的执行记录：环境名、独占临时目录、命令结果、期望退出码、是否期望 WASI 拒绝启动、
// 失败列表及输出文件 XXH64 哈希表。
// Execution record for one environment matrix entry.
struct record {
    std::string env;
    std::unique_ptr<temporary> temp = std::make_unique<temporary>();
    project::command result;
    int expected_exit = 0;
    bool denied = false;
    std::vector<std::string> failures;
    std::map<std::string, std::uint64_t> hashes;

    // 判定单条用例是否通过：无失败消息，且（期望拒绝时 WASI_PERMISSION_DENIED 且无 child_exit。
    // 否则 child_exit == expected_exit）。
    // Checks whether this single environment case passed.
    bool passed() const {
        if (!failures.empty()) return false;
        if (denied) return !result.child_exit && result.code() == "WASI_PERMISSION_DENIED";
        return result.child_exit && *result.child_exit == expected_exit;
    }
};
} // namespace detail

// 流式测试套件主类，维护目标名、project::workspace、选定环境矩阵、夹具映射与累积历史记录。
// 任意配置变更会将 pending_ 置真并在下次断言时自动重跑。
// Fluent cross-environment matrix test runner.
class suite {
    using strings = std::vector<std::string>;
    std::string target_;
    project::workspace project_;
    strings selected_{""};
    project::run_options options_;
    std::map<std::string, std::string> files_;
    std::vector<detail::record> records_;
    size_t start_ = 0;
    bool pending_ = true;

    // 布置夹具并创建授权目录。若目标三元组非 wasm32*，自动清空 WASI 专属授权项与 max_threads，再调
    // project_.run。
    // Prepares fixtures/grants (stripping WASI-only flags for native targets) and runs the target.
    project::command execute(detail::record& item) const {
        auto opt = options_;
        opt.environment = item.env;
        opt.directory = item.temp->path();
        if (opt.directory.empty()) return project::detail::failed("cannot create test workspace");
        for (auto& [name, data] : files_)
            if (!detail::fixture(opt.directory, name, data)) return project::detail::failed("invalid fixture: " + name);
        if (!opt.read.empty() || !opt.write.empty() || !opt.manage.empty() || !opt.allow_env.empty() || opt.max_threads) {
            auto meta = project_.metadata(item.env);
            if (!meta) return meta;
            auto triple = meta.data["environment"]["selection"]["settings"].value("target", "");
            if (triple.empty()) return project::detail::failed("missing environment target");
            for (auto grants : {&opt.read, &opt.write, &opt.manage}) {
                for (auto& [slot, name] : *grants) {
                    if (!detail::relative(name)) return project::detail::failed("invalid test directory: " + name);
                    auto dir = opt.directory / std::filesystem::u8path(name);
                    std::error_code ec;
                    std::filesystem::create_directories(dir, ec);
                    if (ec) return project::detail::failed("cannot create test directory: " + name);
                    name = project::detail::utf8(dir);
                }
            }
            // Native binaries use the temporary working directory directly.
            if (triple.compare(0, 6, "wasm32") != 0) {
                opt.read.clear(); opt.write.clear(); opt.manage.clear(); opt.allow_env.clear();
                opt.max_threads = 0;
            }
        }
        return project_.run(target_, opt);
    }

    // 断言辅助模板：若 pending_ 为真先自动执行 run()，再仅对最新批次 [start_, records_.size())
    // 运行比较回调。
    // Auto-runs if dirty and applies assertion lambda to the latest matrix batch.
    template<class F>
    suite& check(F compare) {
        if (pending_) run();
        for (size_t i = start_; i < records_.size(); ++i) compare(records_[i]);
        return *this;
    }
    // 标记配置已脏（pending_ = true）并返回 *this。
    // Marks configuration dirty for next assertion.
    suite& change() { pending_ = true; return *this; }

public:
    explicit suite(std::string target, const std::string& root = ".", const std::string& executable = {})
        : target_(std::move(target)), project_(root, executable) {}
    // 设置测试环境矩阵列表。
    // Sets environment matrix list.
    suite& environments(strings names) { selected_ = std::move(names); return change(); }
    // 单环境便捷配置。
    // Selects a single environment.
    suite& environment(std::string name) { return environments({std::move(name)}); }
    // 设置传给被测程序的 CLI 参数。
    // Sets target command-line arguments.
    suite& args(strings values) { options_.args = std::move(values); return change(); }
    // 设置标准输入文本。
    // Sets target stdin payload.
    suite& stdin_text(std::string data) { options_.input = std::move(data); return change(); }
    // 设置 WASI 目标线程上限。
    // Sets WASI thread quota.
    suite& max_threads(int n) { options_.max_threads = n; return change(); }
    // 设置运行超时字符串。
    // Sets execution timeout string.
    suite& timeout(std::string time) { options_.timeout = std::move(time); return change(); }
    // 注册一个输入测试夹具文件。
    // Registers a fixture file to be written before run.
    suite& file(const std::string& name, std::string contents) {
        files_[name] = std::move(contents);
        return change();
    }
    // 授予 WASI 只读目录槽权限。
    // Grants a read-only WASI directory slot.
    suite& allow_dir(const std::string& slot, const std::string& dir) {
        options_.read[slot] = dir; return change();
    }
    // 授予 WASI 读写目录槽权限。
    // Grants a writable WASI directory slot.
    suite& allow_write_dir(const std::string& slot, const std::string& dir) {
        options_.write[slot] = dir; return change();
    }
    // 授予 WASI 管理级目录槽权限（含重命名/原子写）。
    // Grants a manage-level WASI directory slot.
    suite& allow_manage_dir(const std::string& slot, const std::string& dir) {
        options_.manage[slot] = dir; return change();
    }
    // 向 WASI 环境变量白名单追加变量名。
    // Allows forwarding an env var to WASI.
    suite& allow_env(std::string name) {
        options_.allow_env.push_back(std::move(name)); return change();
    }
    // 清空当前运行选项与夹具（保留历史报告记录）。
    // Resets options and fixtures while keeping recorded results.
    suite& reset() { options_ = {}; files_.clear(); return change(); }

    // 释放上一批次的临时目录（仅保留报告数据），按 selected_ 逐一执行并记录结果。
    // 空矩阵记录一条失败。
    // Releases previous batch temp dirs and executes the new environment matrix.
    suite& run() {
        // Assertions address only the latest matrix. Retain reports, not the
        // previous matrix's files, once a new run begins.
        for (size_t i = start_; i < records_.size(); ++i) records_[i].temp.reset();
        start_ = records_.size();
        pending_ = false;
        if (selected_.empty()) {
            records_.emplace_back().failures.push_back("empty environment matrix");
            return *this;
        }
        for (auto& name : selected_) {
            auto& item = records_.emplace_back();
            item.env = name;
            item.result = execute(item);
        }
        return *this;
    }
    // 断言被测程序正常退出且退出码等于 code。
    // Asserts child exited with code.
    suite& expect_exit(int code) {
        return check([&](auto& item) {
            item.expected_exit = code;
            if (!item.result.child_exit || *item.result.child_exit != code)
                item.failures.push_back("expected exit " + std::to_string(code));
        });
    }
    // 断言被测程序在启动前即被策略拦截（WASI_PERMISSION_DENIED 且无 child_exit）。
    // Asserts launch was blocked with WASI_PERMISSION_DENIED.
    suite& expect_denied() {
        return check([](auto& item) {
            item.denied = true;
            if (item.result.child_exit || item.result.code() != "WASI_PERMISSION_DENIED")
                item.failures.push_back("expected WASI permission denial before launch");
        });
    }
    // 断言标准输出精确等于 text。
    // Asserts exact stdout equality.
    suite& expect_stdout(std::string_view text) {
        return check([&](auto& item) { if (item.result.out != text) item.failures.push_back("stdout differs"); });
    }
    // 断言标准错误输出精确等于 text。
    // Asserts exact stderr equality.
    suite& expect_stderr(std::string_view text) {
        return check([&](auto& item) { if (item.result.err != text) item.failures.push_back("stderr differs"); });
    }
    // 断言最新矩阵所有环境的 stdout 与首环境完全一致。
    // Asserts identical stdout across all environments in the latest batch.
    suite& compare_stdout() {
        return check([&](auto& item) {
            if (item.result.out != records_[start_].result.out) item.failures.push_back("stdout differs across environments");
        });
    }
    // 安全读取输出文件并断言其字节内容精确等于 expected。
    // Asserts exact contents of a regular output file.
    suite& expect_file(const std::string& name, std::string_view expected) {
        return check([&](auto& item) {
            std::string data;
            if (!detail::output(item.temp->path(), name, data) || data != expected)
                item.failures.push_back("missing or different file: " + name);
        });
    }
    // 计算每个环境该输出文件的 XXH64 哈希存入报告，并断言所有环境文件内容完全一致。
    // Records XXH64 hash and asserts byte-identical output file across environments.
    suite& compare_file(const std::string& name) {
        std::optional<std::string> first;
        return check([&](auto& item) {
            std::string data;
            if (!detail::output(item.temp->path(), name, data)) {
                item.failures.push_back("cannot read file: " + name);
                return;
            }
            item.hashes[name] = XXH64(data.data(), data.size(), 0);
            if (!first) first = std::move(data);
            else if (*first != data) item.failures.push_back("file differs across environments: " + name);
        });
    }

    // 判定整个测试套件是否全部通过且非挂起、非空。
    // True iff not pending, non-empty, and every recorded case passed.
    bool passed() const {
        return !pending_ && !records_.empty() &&
            std::all_of(records_.begin(), records_.end(), [](auto& item) { return item.passed(); });
    }
    // 全部通过返回 0，否则返回 1。
    // Returns 0 if passed, else 1.
    int exit_code() const { return passed() ? 0 : 1; }
    // 生成包含 target、passed 与每条用例详情（environment, status, code, stdout, stderr, passed,
    // failures, xxh64, 可选 exit_code）的结构化 JSON 报告。
    // Builds structured JSON report for all recorded cases.
    project::json report() const {
        auto cases = project::json::array();
        for (auto& item : records_) {
            auto& r = item.result;
            project::json entry = {{"environment", item.env}, {"status", r.status}, {"code", r.code()},
                {"stdout", r.out}, {"stderr", r.err}, {"passed", item.passed()},
                {"failures", item.failures}, {"xxh64", item.hashes}};
            if (r.child_exit) entry["exit_code"] = *r.child_exit;
            cases.push_back(std::move(entry));
        }
        return {{"target", target_}, {"passed", passed()}, {"cases", std::move(cases)}};
    }
    // 将报告序列化为紧凑 JSON（对非法 UTF-8 启用 error_handler_t::replace 防抛异常）。
    // Serializes report() with UTF-8 replacement safety.
    std::string report_text() const {
        return report().dump(-1, ' ', false, project::json::error_handler_t::replace);
    }
};

} // namespace kaede::test
