// worklog 示例演示命令行解析、通配筛选、目录读取、CSV/TSV 解析、日期按周归并、
// 定点小数汇总、防公式注入报表导出以及可选的 Base64 输出。
// worklog example demonstrates CLI parsing, glob filtering, directory listing, CSV/TSV parsing, weekly grouping,
// fixed-point decimal aggregation, formula-injection-safe report export, and optional Base64 output.
#include <kaede/process_args.hpp>
#include <kaede/codec.hpp>
#include <kaede/date.hpp>
#include <kaede/decimal.hpp>
#include <kaede/diag.hpp>
#include <kaede/fs.hpp>
#include <kaede/glob.hpp>
#include <kaede/table.hpp>
#include <kaede/text.hpp>

#include <algorithm>
#include <cstdio>
#include <map>
#include <optional>
#include <string>
#include <vector>
#ifdef _WIN32
#include <fcntl.h>
#include <io.h>
#endif

// hours 使用精确到 0.01 小时的定点十进制类型，避免累计工时产生浮点误差。
// Fixed-point decimal type with 0.01-hour precision to prevent floating-point drift when summing hours.
using hours = kaede::decimal::fixed<2>;

// group 保存同一周、同一归一化项目键下的汇总信息。
// Aggregated totals for a single (week, normalized project key) bucket.
struct group {
    // 保留首次出现的项目原始展示名称（已去首尾空白）。
    // Preserves the trimmed display name from the first occurrence of the project.
    std::string label;
    std::size_t count = 0;
    hours sum;
};

// fail 以统一错误码和退出码 2 输出结构化诊断并结束调用。
// Emits a structured diagnostic with the given code and exits with status 2.
static int fail(const char* code, const std::string& message) {
    return kaede::diag::error(code).message(message).exit(2);
}

// main 解析参数、读取并汇总匹配的工时表格，然后按指定格式导出、可选保存并支持 Base64 输出。
// Parses options, aggregates matching timesheet tables, formats the report, optionally saves it, and supports Base64 encoding.
int main(int argc, char** argv) {
    // 1. 解析命令行选项与开关。
    // 1. Parse command-line options and flags.
    using kaede::args::kind;
    kaede::args::issue issue;
    auto args = kaede::args::parse_main(argc, argv, {
        {"help", 'h'}, {"week", 'w', kind::value}, {"match", 'm', kind::many},
        {"format", 'f', kind::value}, {"input", 'i', kind::value}, {"base64", 'b'}, {"save", 's'}
    }, &issue);
    if (!args) return fail("ARGUMENT", std::string(issue.message) + " at argument " + std::to_string(issue.index));
    if (args->has("help")) {
        std::puts("worklog [--week YYYY-MM-DD] [--match GLOB]... [--format md|csv|tsv]\n"
                  "        [--input DIR (native only)] [--base64] [--save]");
        return 0;
    }
    if (!args->positionals().empty()) return fail("ARGUMENT", "Unexpected argument. Use --help.");
    const std::string format(args->get("format").value_or("md"));
    if (format != "md" && format != "csv" && format != "tsv")
        return fail("FORMAT", "Choose md, csv or tsv.");
    // 若指定 --week，将其归一化为该日期所在自然周的周一，用于后续按周过滤。
    // When --week is provided, normalize it to the Monday of that calendar week for filtering.
    std::optional<kaede::date::day> week;
    if (auto value = args->get("week")) {
        auto date = kaede::date::parse(*value);
        if (!date) return fail("WEEK", "Expected a date in YYYY-MM-DD format.");
        week = date->start_of_week();
    }

    // 2. 编译文件名通配模式；禁止含 '/'，确保只匹配目录内的直接文件名。
    // 2. Compile filename glob patterns; disallow '/' so only direct filenames inside the directory match.
    auto patterns = args->values("match");
    if (patterns.empty()) patterns.emplace_back("*.csv");
    std::vector<kaede::glob::pattern> filters;
    for (const auto& mask : patterns) {
        auto pattern = kaede::glob::compile(mask);
        if (!pattern || mask.find('/') != mask.npos)
            return fail("PATTERN", "Use a file name pattern without directories.");
        filters.push_back(std::move(*pattern));
    }
#ifdef __wasi__
    // WASI 下不允许程序自行指定宿主目录路径，必须由宿主通过 --allow-dir input=DIR 授权。
    // WASI disallows arbitrary host paths; the host must grant the directory via --allow-dir input=DIR.
    if (args->has("input")) return fail("INPUT", "Use --allow-dir input=DIR on the host.");
#endif
    auto input = kaede::fs::dir("input", std::string(args->get("input").value_or("input")));
    auto names = input.list();
    if (!names) return fail("INPUT", "Cannot list the input directory. Check read access.");

    // 3. 遍历匹配的数据文件，按 (周起始日, 归一化项目键) 汇总记录数与工时。
    // 3. Process matching files and accumulate entry counts and hours per (week start, normalized project key).
    std::map<std::pair<kaede::date::day, std::string>, group> groups;
    std::size_t files = 0, entries = 0;
    hours total;
    for (const auto& name : *names) {
        if (std::none_of(filters.begin(), filters.end(), [&](const auto& f) { return f.matches(name); }))
            continue;
        ++files;
        auto data = input.read_text(name);
        if (!data) return fail("READ", "Cannot read " + name);
        // 根据扩展名选择制表符或逗号作为列分隔符。
        // Choose tab or comma as the column delimiter based on the file extension.
        const bool tsv = name.size() >= 4 && name.compare(name.size() - 4, 4, ".tsv") == 0;
        kaede::table::issue where;
        auto sheet = kaede::table::parse(*data, tsv ? '\t' : ',', &where);
        if (!sheet) return fail("TABLE", name + " record " + std::to_string(where.record) +
            ", column " + std::to_string(where.column) + ": " + std::string(where.message));
        auto date_col = sheet->column("date");
        auto project_col = sheet->column("project");
        auto hours_col = sheet->column("hours");
        if (!date_col || !project_col || !hours_col)
            return fail("HEADER", name + " requires date, project and hours.");

        // record 从 1（表头）开始递增，报错时输出的是面向用户的 1-based 行号。
        // Start record at 1 (the header row) so error messages report 1-based row numbers to users.
        std::size_t record = 1;
        for (const auto& row : sheet->rows()) {
            ++record;
            auto date = kaede::date::parse(row[*date_col]);
            auto label = kaede::text::trim(row[*project_col]);
            auto key = kaede::text::key(row[*project_col]);
            auto value = hours::parse(row[*hours_col]);
            // 单条记录工时必须在 0.00 到 24.00 小时（units 为百分之一小时）之间。
            // Each entry must be between 0.00 and 24.00 hours (units are hundredths of an hour).
            if (!date || !label || !key || key->empty() || !value ||
                value->units() < 0 || value->units() > 2400)
                return fail("ENTRY", name + " record " + std::to_string(record) +
                    " needs a valid date, a project name and 0.00 to 24.00 hours.");
            const auto monday = date->start_of_week();
            if (week && *week != monday) continue;
            auto& bucket = groups[{monday, *key}];
            // 仅在创建新分组时记录展示名称，合并大小写或空白变体时保留首次写法。
            // Record the display label only when creating the bucket, preserving the first casing/spacing variant.
            if (!bucket.count) bucket.label = std::move(*label);
            auto subtotal = bucket.sum.add(*value);
            auto sum = total.add(*value);
            if (!subtotal || !sum) return fail("SUM", "Hours exceed the supported range.");
            bucket.sum = *subtotal;
            total = *sum;
            ++bucket.count;
            ++entries;
        }
    }
    if (!files) return fail("INPUT", "No file matched the selected patterns.");

    // 4. 构建报表并追加总计行；CSV/TSV 导出时启用单引号前缀防护电子表格公式注入。
    // 4. Build the report sheet with a Total row; prefix apostrophes on CSV/TSV cells to mitigate spreadsheet formula injection.
    auto report = kaede::table::sheet::make({"week", "project", "entries", "hours"});
    if (!report) return fail("REPORT", "Cannot create the report.");
    for (const auto& [key, bucket] : groups) {
        if (!report->append({key.first.str(), bucket.label, std::to_string(bucket.count), bucket.sum.str()}))
            return fail("REPORT", "Report exceeds the table limits.");
    }
    if (!report->append({"", "Total", std::to_string(entries), total.str()}))
        return fail("REPORT", "Cannot append the total.");
    const auto prefix = kaede::table::formulas::prefix_apostrophe;
    std::string output = format == "csv" ? report->csv(prefix) :
                         format == "tsv" ? report->tsv(prefix) : report->markdown();
    // 5. 可选原子写入 out/weekly.<format>（要求宿主为 out 槽位授予 manage 权限）。
    // 5. Optionally atomically save out/weekly.<format> (requires manage access on the "out" directory slot).
    if (args->has("save")) {
        auto out = kaede::fs::dir("out", "out", kaede::fs::access::manage);
        if (!out.atomic_write("weekly." + format, output))
            return fail("WRITE", "Create out and grant manage access before saving.");
    }
    // Base64 编码仅影响标准输出，不改变已保存到磁盘的报表原文。
    // Base64 encoding applies only to stdout and leaves the saved disk file untouched.
    if (args->has("base64")) output = kaede::codec::base64_encode(output) + "\n";
#ifdef _WIN32
    // Windows 下切换 stdout 到二进制模式，避免 LF 被转换为 CRLF 破坏逐字节输出。
    // Switch stdout to binary mode on Windows to prevent LF-to-CRLF conversion from altering exact byte output.
    if (_setmode(_fileno(stdout), _O_BINARY) < 0) return 3;
#endif
    return std::fwrite(output.data(), 1, output.size(), stdout) == output.size() &&
           std::fflush(stdout) == 0 ? 0 : 3;
}
