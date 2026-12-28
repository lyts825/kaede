// fault_result.hpp 在 kaede::result 和以 errc 为错误域的 kaede::outcome 之间转换。
// fault_result.hpp converts between kaede::result and kaede::outcome with the errc error domain.

#pragma once

#include <kaede/fault_outcome.hpp>
#include <kaede/result.hpp>

namespace kaede::fault {

template<> struct domain<kaede::errc> {
    static constexpr std::uint32_t id = 0x43505803;
    static constexpr std::string_view name = "kaede.core";
};

// 将传统 kaede::result<T> 升级为 outcome<T, kaede::errc>，保留 native 错误码并应用采集模式 m。
// Lifts a kaede::result<T> into outcome<T, kaede::errc>, preserving native.
template<class T>
outcome<T, kaede::errc> from_result(kaede::result<T> value, mode m = mode::standard) {
    if (!value) {
        const auto e = value.error();
        return kaede::fail(e.code, e.native, m);
    }
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

// 将单域 outcome<T, kaede::errc> 收窄回 kaede::result<T>。安全防线：若失败态意外携带 errc::ok，
// 强制映射为 errc::invalid_data，防止误触发成功提交事务。
// Narrows outcome<T, kaede::errc> back to kaede::result<T>, mapping an erroneous errc::ok to
// errc::invalid_data.
//
// Narrow only a single core domain. Never let errc::ok on a failure turn
// into a successful result<void> that might commit a transaction.
template<class T>
kaede::result<T> to_result(outcome<T, kaede::errc> value) {
    if (!value) {
        const auto code = *value.error().template get_if<kaede::errc>();
        return kaede::error{code == errc::ok ? errc::invalid_data : code, value.error().native()};
    }
    if constexpr (std::is_void_v<T>) return {};
    else return *std::move(value);
}

} // namespace kaede::fault
