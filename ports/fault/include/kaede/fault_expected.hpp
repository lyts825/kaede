// fault_expected.hpp 在支持 std::expected 的标准库中提供它与 kaede::outcome 的双向转换。
// fault_expected.hpp converts between std::expected and kaede::outcome when the standard library
// provides std::expected.

#pragma once

#include <kaede/fault_outcome.hpp>

#if __has_include(<expected>) && (__cplusplus > 202002L || (defined(_MSVC_LANG) && _MSVC_LANG > 202002L))
#include <expected>
#endif

#if defined(__cpp_lib_expected) && __cpp_lib_expected >= 202202L
#define KAEDE_FAULT_HAS_EXPECTED 1

namespace kaede::fault {

// 将 outcome<T, E...> 移动转换为 std::expected<T, failure<E...>>，通过 if constexpr 统一处理 void
// 与值类型。
// Moves an outcome into a std::expected, handling void and object T.
template<class T, class... E>
std::expected<T, failure<E...>> to_expected(outcome<T, E...> value) {
    if (!value) return std::unexpected(std::move(value).error());
    if constexpr (std::is_void_v<T>) return {};
    else return std::expected<T, failure<E...>>(std::in_place, *std::move(value));
}

// 将携带完整 failure<E...> 的 std::expected 移动转回 outcome<T, E...>，完整保留上下文与原因链。
// Moves a std::expected<T, failure<E...>> back into outcome<T, E...>.
template<class T, class... E>
outcome<T, E...> from_expected(std::expected<T, failure<E...>> value) {
    if (!value) return std::move(value).error();
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

// 将携带裸枚举错误码 E 的 std::expected 包装为 outcome<T, E>（通过 kaede::fail 应用策略 m）。
// Wraps a std::expected<T, E> (scoped/unscoped enum error) into outcome<T, E>.
template<class T, class E, std::enable_if_t<std::is_enum_v<E>, int> = 0>
outcome<T, E> from_expected(std::expected<T, E> value, mode m = mode::standard) {
    if (!value) return kaede::fail(value.error(), m);
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

} // namespace kaede::fault
#else
#define KAEDE_FAULT_HAS_EXPECTED 0
#endif
