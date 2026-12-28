// settings 示例演示分层配置加载（kaede::config）、本地键值库事务与迁移（kaede::store）及诊断输出（kaede::diag）。
// settings example demonstrates layered configuration (kaede::config), transactional key-value storage with migrations (kaede::store), and diagnostics (kaede::diag).
#include <kaede/config.hpp>
#include <kaede/diag.hpp>
#include <kaede/store.hpp>
#include <cstdio>
#include <limits>
#ifdef _WIN32
#include <fcntl.h>
#include <io.h>
#endif

// 简化数据库句柄类型别名。
// Convenient alias for the key-value database handle.
using kaede::store::database;

// save 在单个事务内执行 schema 迁移并批量写入配置。
// persist 为 true（save 模式）时递增保存计数，preview 模式仅演练写入且不增加计数。
// Executes schema migration and writes configuration keys inside one transaction; increments "saves" only when persist is true.
static kaede::result<void> save(database& db, int port, const std::string& theme, bool persist) {
    return db.transaction([&](database& tx) -> kaede::result<void> {
        // 首次建库或旧版本升级时初始化 saves 计数器为 0。
        // Initialize the saves counter to 0 on initial schema creation or upgrade.
        auto migration = tx.migrate(1, [](database& rows, int, int) { return rows.set("saves", 0); });
        if (!migration) return migration;
        auto saves = tx.get<int>("saves");
        if (!saves) return saves.error();
        // 防止保存计数溢出 int 上限。
        // Guard against signed integer overflow when incrementing the counter.
        if (*saves == std::numeric_limits<int>::max()) return kaede::errc::too_large;
        return tx.batch({{"port", port}, {"theme", theme}, {"saves", *saves + int(persist)}});
    });
}

// print 将当前数据库内容导出为 JSON 文本写到标准输出。
// Exports the current database state as JSON text to stdout.
static int print(database& db) {
    auto text = db.export_json();
    if (!text) return kaede::diag::error("EXPORT_FAILED").message("Cannot export the settings.").exit(4);
#ifdef _WIN32
    // Windows 下切到二进制模式，避免 JSON 换行符被自动转换为 CRLF。
    // Switch stdout to binary mode on Windows to prevent LF-to-CRLF translation in JSON output.
    _setmode(_fileno(stdout), _O_BINARY);
#endif
    return std::puts(text->c_str()) < 0 ? 4 : 0;
}

// main 协调命令行预解析、snapshot 只读导出以及 preview/save 模式的配置校验与写入。
// Orchestrates CLI pre-scanning, read-only snapshot export, and config validation/storage for preview and save modes.
int main(int argc, char** argv) {
    // 声明允许通过环境变量覆盖的配置键映射。
    // Declare configuration keys that may be overridden via environment variables.
    kaede::config::options opt;
    opt.environment = {{"display.theme", "SETTINGS_THEME"}};
    std::string mode = "preview";
    bool json = false;
    // fail 按当前输出模式（文本或 JSON）发射结构化错误诊断并返回退出码。
    // Emits a structured diagnostic error in text or JSON format and returns the exit status.
    auto fail = [&](int status, const char* code, std::string message, const char* hint) {
        auto error = kaede::diag::error(code);
        if (json) error.json();
        return error.message(message).hint(hint).exit(status);
    };
    // 首个非选项参数作为子命令（默认 preview），其后为选项。
    // Treat the first non-option argument as the subcommand (defaulting to "preview").
    int first = 1;
    if (argc > 1 && argv[1][0] != '-') {
        mode = argv[1];
        first = 2;
    }
    // 预扫描命令行参数以确定错误输出格式、配置文件来源并拦截非法选项。
    // Pre-scan CLI arguments to configure error format, config file source, and reject invalid options.
    for (int i = first; i < argc; ++i) {
        std::string arg(argv[i]);
        if (arg == "--json-errors") json = true;
        else if (arg == "--file" && i + 1 < argc && mode != "snapshot") {
            opt.directory = kaede::fs::dir("input", "input");
            opt.file = argv[++i];
        } else if (mode != "snapshot" && arg == "--set" && i + 1 < argc) ++i;
        else if (mode == "snapshot" || arg.compare(0, 6, "--set=") != 0)
            return fail(2, "INVALID_OPTION", "Invalid option.", "Use --file NAME or --set KEY=VALUE.");
    }
    // snapshot 模式只读打开 input/settings.db 静态快照并直接导出 JSON。
    // In snapshot mode, open input/settings.db read-only and export it directly as JSON.
    if (mode == "snapshot") {
        auto db = kaede::store::snapshot("settings", {"input", "input"});
        if (!db) return fail(3, "NO_SNAPSHOT", "Cannot open the snapshot.", "Supply a closed copy in input/settings.db.");
        return print(db);
    }
    if (mode != "preview" && mode != "save")
        return fail(2, "INVALID_MODE", "Unknown command.", "Use preview, save or snapshot.");
    // 由 kaede::config 按文件、环境变量和 --set 覆盖的优先级合并配置并校验类型与业务范围。
    // Load and merge configuration by precedence (file, env, --set) via kaede::config, then validate value ranges.
    auto config = kaede::config::load(argc, argv, opt);
    if (!config) return fail(2, "CONFIG_INVALID", config.problem(), "Check the file, directory grant and overrides.");
    auto port = config.require<int>("server.port");
    auto theme = config.require<std::string>("display.theme");
    if (!port || *port < 1 || *port > 65535)
        return fail(2, "INVALID_PORT", std::string(config.source("server.port")), "Use an integer from 1 to 65535.");
    if (!theme || (*theme != "light" && *theme != "dark"))
        return fail(2, "INVALID_THEME", std::string(config.source("display.theme")), "Choose light or dark.");

    // save 模式持久化到 store 目录；preview 模式使用纯内存库避免产生副作用。
    // Persist to the "store" directory in save mode; use an in-memory database in preview mode to avoid side effects.
    bool persist = mode == "save";
    auto db = persist ? kaede::store::open("settings", {"store", "store"}) : kaede::store::memory();
    if (!db || !save(db, *port, *theme, persist))
        return fail(3, "STORE_UNAVAILABLE", "Cannot save the settings.", "Check the database and manage access to store.");
    return print(db);
}
