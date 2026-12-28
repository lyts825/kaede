// versiongen 示例作为构建期代码生成器，从声明的输入文件校验版本号并输出 C/C++ 头文件。
// Build-time code generator example that validates a version string from a declared input file and emits a C/C++ header.
#include <kaede/diag.hpp>
#include <kaede/gen.hpp>

// main 读取并校验版本号文件，然后生成包含 APP_VERSION 宏的头文件。
// Reads and validates the version input file, then writes the generated header defining APP_VERSION.
int main(int argc, char** argv) {
    // context 绑定构建系统传入的输入/输出权限与路径映射。
    // Binds input/output permissions and path mappings supplied by the build system.
    kaede::gen::context gen(argc, argv);
    // 限制单次读取最多 128 字节，避免异常大文件进入生成器。
    // Cap input reads at 128 bytes to prevent unexpectedly large files from entering the generator.
    auto version = gen.input("data/version.txt", 128);
    if (!version) return kaede::diag::error("INPUT_FAILED").message("Cannot read data/version.txt.").exit(1);

    // 仅去掉末尾的 CR/LF 换行符，保留其余空白字符以便后续白名单校验拒绝非法输入。
    // Strip only trailing CR/LF characters so other whitespace is caught and rejected by the allowlist check.
    while (!version->empty() && (version->back() == '\n' || version->back() == '\r')) version->pop_back();
    // 只允许常见的版本号字符集，防止生成头文件时发生宏注入或字符串转义破坏。
    // Allow only safe version characters to prevent macro injection or broken string literals in the generated header.
    constexpr auto allowed = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ.+-";
    if (version->empty() || version->find_first_not_of(allowed) != std::string::npos)
        return kaede::diag::error("INVALID_VERSION").message("Invalid version string.").exit(2);

    // 写出声明为生成器输出目标的版本头文件。
    // Write the version header to the declared generator output target.
    auto written = gen.output("generated/version.h").write("#pragma once\n#define APP_VERSION \"" + *version + "\"\n");
    if (!written) return kaede::diag::error("OUTPUT_FAILED").message("Cannot write generated/version.h.").exit(3);
    return 0;
}
