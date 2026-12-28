// ledger 示例演示 SQLite 记账、只读不可变快照导出、JSON 校验（UTF-8/XXH3）与 Zstd 压缩，
// 并同时兼容原生平台、单线程 WASI 与启用 atomics 的多线程 WASI。
// ledger example demonstrates SQLite bookkeeping, read-only immutable snapshot export, UTF-8/XXH3 JSON verification,
// and Zstd compression across native platforms, single-threaded WASI, and multi-threaded WASI with atomics.
#include <charconv>
#include <cstdio>
#include <fstream>
#include <memory>
#include <string>
#include <string_view>
#include <vector>
#ifdef __wasm_atomics__
#include <thread>
#endif

#include <fmt/format.h>
#include <nlohmann/json.hpp>
#include <sqlite3.h>
#include <utf8.h>
#include <xxhash.h>
#include <zstd.h>

using namespace std::string_view_literals;
// Statement 使用自定义删除器自动释放预编译 SQLite 语句句柄。
// RAII wrapper that automatically finalizes a prepared SQLite statement handle via sqlite3_finalize.
using Statement = std::unique_ptr<sqlite3_stmt, decltype(&sqlite3_finalize)>;

// prepare 编译一条 SQL 语句并返回托管句柄；失败时内部指针为空。
// Compiles a SQL statement into a managed handle; the underlying pointer is null on failure.
Statement prepare(sqlite3* db, const char* sql) {
    sqlite3_stmt* stmt = nullptr;
    sqlite3_prepare_v2(db, sql, -1, &stmt, nullptr);
    return Statement(stmt, sqlite3_finalize);
}

// add 使用参数绑定插入一条账目；SQLITE_TRANSIENT 确保 SQLite 立即拷贝 note 内容。
// Inserts a ledger entry using bound parameters; SQLITE_TRANSIENT instructs SQLite to copy the note immediately.
bool add(sqlite3* db, int amount, std::string_view note) {
    auto insert = prepare(db, "INSERT INTO entries(amount, note) VALUES (?, ?)");
    return insert
        && sqlite3_bind_int(insert.get(), 1, amount) == SQLITE_OK
        && sqlite3_bind_text(insert.get(), 2, note.data(), static_cast<int>(note.size()), SQLITE_TRANSIENT) == SQLITE_OK
        && sqlite3_step(insert.get()) == SQLITE_DONE;
}

// export_json 读取账目表并导出为 Zstd 压缩 JSON，同时计算原始 JSON 的 XXH3 校验值。
// 限制导出行数和备注字节数，使内存占用适配单/多线程 WASI 目标。
// Reads entries and exports them as Zstd-compressed JSON while computing an XXH3-64 checksum of the raw JSON.
// Row count and note length limits keep memory usage bounded for single- and multi-threaded WASI targets.
bool export_json(sqlite3* db, const char* path) {
    // 多取 1 行（LIMIT 4097），便于在超出 4096 行上限时立即报错而不是静默截断。
    // Fetch one extra row (LIMIT 4097) so exceeding the 4096-row cap triggers an explicit error instead of silent truncation.
    auto rows = prepare(db, "SELECT amount, note FROM entries ORDER BY rowid LIMIT 4097");
    if (!rows) return false;
    auto data = nlohmann::json::array();
    int rc;
    while ((rc = sqlite3_step(rows.get())) == SQLITE_ROW) {
        auto p = sqlite3_column_text(rows.get(), 1);
        int n = sqlite3_column_bytes(rows.get(), 1);
        // 校验行上限、备注字节上限与 UTF-8 合法性。
        // Enforce row limit, note byte cap, and UTF-8 validity.
        if (!p || n > 128 || data.size() >= 4096 || !utf8::is_valid(p, p + n)) {
            fmt::print(stderr, "Export limit: 4096 rows, each note up to 128 UTF-8 bytes.\n");
            return false;
        }
        data.push_back({{"amount", sqlite3_column_int(rows.get(), 0)},
                        {"note", std::string(reinterpret_cast<const char*>(p), n)}});
    }
    if (rc != SQLITE_DONE) return false;

    const std::string json = data.dump();
    std::vector<char> bytes(ZSTD_compressBound(json.size()));
    size_t size = 0;
    // 定义 Zstd 压缩闭包，便于在多线程 WASI 下并发执行。
    // Define the Zstd compression closure so it can run concurrently on multi-threaded WASI.
    auto compress = [&] {
        size = ZSTD_compress(bytes.data(), bytes.size(), json.data(), json.size(), 3);
    };
#ifdef __wasm_atomics__
    // 多线程 WASI 下把压缩与 XXH3 摘要计算并行执行，两者只读共享 json 缓冲区。
    // On multi-threaded WASI, run compression and XXH3 hashing in parallel sharing the read-only json buffer.
    std::thread worker(compress);
#else
    compress();
#endif
    const auto checksum = XXH3_64bits(json.data(), json.size());
#ifdef __wasm_atomics__
    worker.join();
#endif
    if (ZSTD_isError(size)) return false;
    // 以二进制模式写出压缩后的快照文件。
    // Write the compressed snapshot payload in binary mode.
    std::ofstream output(path, std::ios::binary);
    output.write(bytes.data(), static_cast<std::streamsize>(size));
    output.close();
    if (!output) return false;
    fmt::print("{} rows={} bytes={} json-xxh3={:016x}\n", path, data.size(), size, checksum);
    return true;
}

// main 解析子命令、打开相应 SQLite 数据库或静态快照，并执行记账、统计或压缩导出。
// Parses subcommands, opens the appropriate SQLite database or immutable snapshot, and executes insert, report, or export.
int main(int argc, char** argv) {
    // 1. 解析并校验子命令模式（无参为 demo 内存演示模式）。
    // 1. Parse and validate the subcommand mode (no arguments runs the in-memory demo mode).
    const auto mode = argc == 1 ? "demo"sv : std::string_view(argv[1]);
    const bool insert = mode == "add", snapshot = mode == "snapshot" || mode == "export";
    if (!(argc == 1 || (insert && argc == 4) || (argc == 2 && (mode == "report" || snapshot)))) {
        fmt::print(stderr, "usage: ledger [add INTEGER NOTE | report | snapshot | export]\n");
        return 2;
    }
    // add 模式严格校验金额可完整解析为 32 位有符号整数，且备注为 1..128 字节的合法 UTF-8。
    // In add mode, strictly validate a signed 32-bit integer amount and a 1..128-byte valid UTF-8 note.
    int amount = 0;
    std::string_view note;
    if (insert) {
        std::string_view number(argv[2]);
        note = argv[3];
        const char* end = number.data() + number.size();
        auto [pos, ec] = std::from_chars(number.data(), end, amount);
        if (ec != std::errc{} || pos != end || note.empty() || note.size() > 128
            || !utf8::is_valid(note.begin(), note.end())) {
            fmt::print(stderr, "Use a signed 32-bit integer and 1 to 128 valid UTF-8 bytes.\n");
            return 2;
        }
    }

    // 2. 根据运行环境映射数据库与导出文件路径；WASI 使用预授权的逻辑挂载点。
    // 2. Map database and export paths for the target environment; WASI uses pre-opened logical mount points.
#ifdef __wasi__
    const char* store = "/store/ledger.db";
    const char* input = "file:/input/ledger.db?immutable=1";
    const char* output = "/out/ledger.json.zst";
#else
    const char* store = "ledger.db";
    const char* input = "file:ledger.db?immutable=1";
    const char* output = "ledger.json.zst";
#endif
    // immutable=1 仅在读取已关闭且不再修改的静态快照时安全，可绕过锁文件和日志检测。
    // immutable=1 is safe only for closed static snapshots and bypasses locking and journal checks.
    const char* name = argc == 1 ? ":memory:" : snapshot ? input : store;
    const int flags = snapshot ? SQLITE_OPEN_READONLY | SQLITE_OPEN_URI
        : SQLITE_OPEN_READWRITE | (mode == "report" ? 0 : SQLITE_OPEN_CREATE);
    sqlite3* handle = nullptr;
    int rc = sqlite3_open_v2(name, &handle, flags, nullptr);
    std::unique_ptr<sqlite3, decltype(&sqlite3_close)> db(handle, sqlite3_close);
    // fail 输出 SQLite 错误文本与权限检查提示并返回退出码 1。
    // Prints the SQLite error message with a permission hint and returns exit code 1.
    auto fail = [&] {
        fmt::print(stderr, "ledger: {}. Check the database and directory permissions.\n",
                   handle ? sqlite3_errmsg(handle) : sqlite3_errstr(rc));
        return 1;
    };
    if (rc != SQLITE_OK) return fail();
    // 3. 在 demo 或 add 模式下建表并写入记录（demo 固定写入两条示例数据）。
    // 3. Create the schema and insert rows in demo or add mode (demo inserts two fixed sample rows).
    if (insert || argc == 1) {
        const char* sql = "CREATE TABLE IF NOT EXISTS entries(amount INTEGER NOT NULL, note TEXT NOT NULL)";
        if (sqlite3_exec(handle, sql, nullptr, nullptr, nullptr) != SQLITE_OK) return fail();
        if (insert) {
            if (!add(handle, amount, note)) return fail();
        } else if (!add(handle, 20, "tea") || !add(handle, 22, "bread")) {
            return fail();
        }
    }
    // 4. export 模式写出压缩快照；其他模式统计总行数与金额合计。
    // 4. Export a compressed snapshot in export mode; otherwise report total row count and amount sum.
    if (mode == "export") {
        if (export_json(handle, output)) return 0;
        fmt::print(stderr, "Cannot export snapshot. Check the input and output directories.\n");
        return 1;
    }
    auto result = prepare(handle, "SELECT count(*), coalesce(sum(amount), 0) FROM entries");
    if (!result || sqlite3_step(result.get()) != SQLITE_ROW) return fail();
    fmt::print("count={} total={}\n", sqlite3_column_int64(result.get(), 0), sqlite3_column_int64(result.get(), 1));
}
