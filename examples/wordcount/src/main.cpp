// wordcount 示例演示应用元数据（app）、内嵌资源（embed）、受限目录访问（fs）和并行映射（task）。
// wordcount example demonstrates app metadata (app), embedded resources (embed), scoped directory access (fs), and parallel map (task).
#include <kaede/app.hpp>
#include <kaede/embed.hpp>
#include <kaede/fs.hpp>
#include <kaede/task.hpp>

#include <cstdio>
#include <numeric>
#include <sstream>

// words 按空白字符分隔统计单行词数。
// Counts whitespace-delimited words in a single line.
size_t words(const std::string& line) {
    std::istringstream input(line);
    size_t count = 0;
    for (std::string word; input >> word;) ++count;
    return count;
}

// main 解析参数、读取内嵌或外部文本、并行统计行数与词数，并按需保存报告到 out 目录。
// Parses CLI arguments, loads embedded or external text, counts lines and words in parallel, and optionally saves the report.
int main(int argc, char** argv) {
    // 仅接受一个可选输入文件名和可选的 --save 开关。
    // Accept at most one optional input file name and the optional --save flag.
    bool save = false;
    std::string file;
    for (int i = 1; i < argc; ++i) {
        if (std::string_view(argv[i]) == "--save") save = true;
        else if (file.empty()) file = argv[i];
        else {
            std::fputs("usage: wordcount [filename] [--save]\n", stderr);
            return 2;
        }
    }
    // 未指定文件名时读取编译期内嵌示例文本；否则通过名为 input 的目录槽位读取外部文件（兼容 WASI）。
    // Load the compile-time embedded sample when no file is given; otherwise read via the "input" directory slot (WASI-compatible).
    auto text = file.empty() ? kaede::embed::text("example.txt")
                             : kaede::fs::dir("input", "./input").read_text(file);
    if (!text) {
        std::fputs("Cannot read input. Check the input directory and file name.\n", stderr);
        return 1;
    }
    // 按行拆分为独立任务后并行统计词数，再汇总总词数。
    // Split text into lines, count words per line in parallel via kaede::task::map, and sum the totals.
    std::istringstream input(*text);
    std::vector<std::string> lines;
    for (std::string line; std::getline(input, line);) lines.push_back(std::move(line));
    auto counts = kaede::task::map(lines, words);
    auto total = std::accumulate(counts.begin(), counts.end(), size_t{0});

    // 读取构建时注入的应用名称与版本号拼装报告。
    // Build the summary report using the application name and version injected at build time.
    auto app = kaede::app::current();
    std::string report = std::string(app.name()) + " " + std::string(app.version())
        + " lines=" + std::to_string(lines.size()) + " words=" + std::to_string(total) + "\n";
    // 请求保存时使用声明为只写访问的 out 目录槽位写出 report.txt。
    // When --save is requested, write report.txt through the write-only "out" directory slot.
    if (save) {
        auto out = kaede::fs::dir("out", "./out", kaede::fs::access::write);
        if (!out.write_text("report.txt", report)) {
            std::fputs("Cannot save report.txt. Check the out directory and write access.\n", stderr);
            return 1;
        }
    }
    std::fputs(report.c_str(), stdout);
}
