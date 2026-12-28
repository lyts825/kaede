// fault_stack.hpp 在标准库支持时为诊断模式的失败对象附加调用栈。
// fault_stack.hpp attaches a stack trace to diagnostic-mode failures when the standard library
// supports it.

#pragma once

#include <kaede/fault_native.hpp>

#if __has_include(<stacktrace>) && (__cplusplus > 202002L || (defined(_MSVC_LANG) && _MSVC_LANG > 202002L))
#include <stacktrace>
#endif

#if KAEDE_FAULT_HAS_EXCEPTIONS && defined(__cpp_lib_stacktrace) && __cpp_lib_stacktrace >= 202011L
#define KAEDE_FAULT_HAS_STACKTRACE 1

namespace kaede::fault {

// 仅在 mode::diagnostic 且未截断时捕获最多 min(limit, max_entries - error.size())
// 层调用栈帧（跳过自身 1 层）。符号化异常被吞掉，保证不会替换原始错误。
// Opt-in noexcept stacktrace capture (diagnostic mode only, bounded by remaining entry slots).
// Swallows capture exceptions to preserve the original failure.
//
// Explicit opt-in. Symbolization may allocate and may require extra link flags.
// A missing or incomplete native stack must not replace the original failure.
template<class... E>
bool attach_stack(failure<E...>& error, std::size_t limit = 6) noexcept {
    if (!limit || error.policy() != mode::diagnostic || error.truncated()) return false;
    const auto room = max_entries - error.size();
    if (!room) return false;
    try {
        const auto frames = std::stacktrace::current(1, limit < room ? limit : room);
        for (const auto& frame : frames) {
            error.at({frame.source_file(), frame.description(), frame.source_line()});
            if (error.truncated()) return false;
        }
        return !frames.empty();
    } catch (...) {
        return false;
    }
}

} // namespace kaede::fault
#else
#define KAEDE_FAULT_HAS_STACKTRACE 0
#endif
