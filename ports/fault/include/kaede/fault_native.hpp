// fault_native.hpp 读取原生错误，并在启用异常时将回调异常转换为带类型的失败。
// fault_native.hpp reads native errors and converts callback exceptions to typed failures when
// exceptions are enabled.

#pragma once

#include <kaede/fault_outcome.hpp>
#include <exception>
#include <system_error>

#if defined(__cpp_exceptions) || defined(_CPPUNWIND)
#define KAEDE_FAULT_HAS_EXCEPTIONS 1
#else
#define KAEDE_FAULT_HAS_EXCEPTIONS 0
#endif

namespace kaede::fault {

// 异常与系统错误领域枚举（对应 domain ID 0x43505802 / "kaede.exception"），区分内存分配失败、
// 系统错误、标准异常与未知异常。
// Error enum for captured exceptions and std::error_code (kaede.exception).
enum class exception_errc { allocation = 1, system, standard, unknown };
template<> struct domain<exception_errc> {
    static constexpr std::uint32_t id = 0x43505802;
    static constexpr std::string_view name = "kaede.exception";
};

inline outcome<void, exception_errc>
// 若 !ec 返回成功。否则封装为 exception_errc::system 并保存 ec.value()，在非 minimal 模式下附加
// category 字段。
// Converts std::error_code into outcome<void, exception_errc>, attaching the category name unless
// mode::minimal.
from_error_code(std::error_code ec, mode m = mode::standard) noexcept {
    if (!ec) return {};
    auto error = kaede::fail(exception_errc::system, ec.value(), m);
    if (m != mode::minimal) error.field("category", ec.category().name());
    return error;
}

} // namespace kaede::fault

#if KAEDE_FAULT_HAS_EXCEPTIONS
namespace kaede {

// Put a boundary around a call into an exception-enabled dependency.
// Keep allocation failures on the minimal path, even in diagnostic mode.
template<class F, class T = std::decay_t<std::invoke_result_t<F>>>
[[nodiscard]] outcome<T, fault::exception_errc>
// 捕获传入回调抛出的异常，并返回类型化错误。内存不足时只保留最小错误信息。
// Captures exceptions thrown by the callable as typed errors. Allocation failure keeps minimal
// error information.
capture(F&& call, fault::mode m = fault::mode::standard) noexcept {
    using code = fault::exception_errc;
    try {
        if constexpr (std::is_void_v<T>) {
            std::invoke(std::forward<F>(call));
            return {};
        } else {
            return std::invoke(std::forward<F>(call));
        }
    } catch (const std::bad_alloc&) {
        return fail(code::allocation, fault::mode::minimal);
    } catch (const std::system_error& e) {
        auto error = fail(code::system, e.code().value(), m);
        if (m != fault::mode::minimal)
            error.field("category", e.code().category().name()).context(e.what());
        return error;
    } catch (const std::exception& e) {
        auto error = fail(code::standard, m);
        if (m != fault::mode::minimal) error.context(e.what());
        return error;
    } catch (...) {
        return fail(code::unknown, m);
    }
}

inline outcome<void, fault::exception_errc>
// 重载版本：重新抛出非空 std::exception_ptr 并复用上一重载完成分类与捕获。
// Re-throws a non-null std::exception_ptr inside capture to convert it into outcome<void,
// exception_errc>.
capture(std::exception_ptr p, fault::mode m = fault::mode::standard) noexcept {
    return capture([&p] { if (p) std::rethrow_exception(p); }, m);
}

} // namespace kaede
#endif
