// diag.hpp 用链式接口构建诊断，并复用 C 接口输出文本或 JSON。
// diag.hpp builds diagnostics with a fluent interface and writes text or JSON through the C API.

#pragma once

#include <kaede/diag.h>
#include <string>
#include <string_view>

namespace kaede::diag {

// C++ 输出格式枚举（文本或 JSON）。
// Output format enum.
enum class format { text, json };

// 保存级别、诊断码、详细消息、提示与格式，支持链式配置并输出至任意 FILE*。
// Fluent builder for emitting structured diagnostics.
class diagnostic {
    kaede_diag_level level_;
    std::string code_, detail_, hint_;
    format format_ = format::text;
public:
    // 构造函数，指定级别与诊断码。
    // Constructs with level and diagnostic code.
    diagnostic(kaede_diag_level level, std::string_view code) : level_(level), code_(code) {}
    // 设置详细描述文本并返回 *this。
    // Sets detail text and returns *this.
    diagnostic& message(std::string_view text) { detail_ = text; return *this; }
    // 设置修复建议文本并返回 *this。
    // Sets optional hint text and returns *this.
    diagnostic& hint(std::string_view text) { hint_ = text; return *this; }
    // 指定输出模式（text 或 json）。
    // Selects output format (text or json).
    diagnostic& output(format mode) { format_ = mode; return *this; }
    // output(format::json) 的便捷方法。
    // Shorthand for output(format::json).
    diagnostic& json() { return output(format::json); }
    // 委派 kaede_diag_write 将诊断写入 out（默认 stderr）。
    // Writes the diagnostic via kaede_diag_write.
    bool emit(FILE* out = stderr) const {
        return kaede_diag_write(out, format_ == format::json ? KAEDE_DIAG_JSON : KAEDE_DIAG_TEXT, level_,
                              code_.data(), code_.size(), detail_.data(), detail_.size(),
                              hint_.data(), hint_.size()) == 0;
    }
    // 输出至 stderr 并返回退出码 status（标记 [[nodiscard]] 引导从 main 返回而非强杀进程）。
    // Emits to stderr and returns status so callers return cleanly from main.
    //
    // Returning from main preserves automatic cleanup and transaction rollback.
    [[nodiscard]] int exit(int status = 1) const { emit(); return status; }
};

// 工厂函数：构造 KAEDE_DIAG_ERROR 级别诊断。
// Creates an error-level diagnostic.
inline diagnostic error(std::string_view code) { return {KAEDE_DIAG_ERROR, code}; }
// 工厂函数：构造 KAEDE_DIAG_WARNING 级别诊断。
// Creates a warning-level diagnostic.
inline diagnostic warning(std::string_view code) { return {KAEDE_DIAG_WARNING, code}; }
// 工厂函数：构造 KAEDE_DIAG_NOTE 级别诊断。
// Creates a note-level diagnostic.
inline diagnostic note(std::string_view code) { return {KAEDE_DIAG_NOTE, code}; }

} // namespace kaede::diag
