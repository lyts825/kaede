// fault_diag.hpp 把错误链转换成可由诊断库输出的报告。
// fault_diag.hpp converts an error chain into a report for the diagnostics library.

#pragma once

#include <kaede/diag.hpp>
#include <kaede/fault_format.hpp>

namespace kaede::fault {

// 调用 kaede::diag::error(code) 并以 describe(error) 作为诊断消息体，
// 保留原有错误码/原因链/位置/字段并允许调用方继续链式设置 .hint(...) 或 .json()。
// Converts a failure<E...> into a kaede::diag::diagnostic with describe(error) as its message.
template<class... E>
kaede::diag::diagnostic diagnostic(const failure<E...>& error, std::string_view code = "KAEDE_FAULT") {
    auto output = kaede::diag::error(code);
    output.message(describe(error));
    return output;
}

} // namespace kaede::fault
