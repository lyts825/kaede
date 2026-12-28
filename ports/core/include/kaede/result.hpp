// result.hpp 定义 Kaede 各库共享的错误码、原生错误值和结果类型。
// result.hpp defines the error codes, native error values, and result types shared by Kaede
// libraries.

#pragma once

#include <optional>
#include <utility>

namespace kaede {

// 列出各库通用的成功和失败类别。
// Lists the success and failure categories shared by the libraries.
enum class errc {
    ok, invalid_argument, not_found, unavailable, permission_denied,
    already_exists, too_large, io_error, invalid_data, no_worker
};

// 用 code 跨平台判断失败类型。native 可记录底层接口返回的错误码。
// Use code to handle failures portably. native can carry an error code from the underlying API.
struct error {
    errc code;
    int native = 0;
};

// 成功时包含一个 T。检查布尔转换后再使用 * 或 -> 访问值。
// Holds a T on success. Check the boolean conversion before accessing the value with * or ->.
//
// Check the result before dereferencing it. No throwing accessors are needed.
template<class T>
class [[nodiscard]] result {
    std::optional<T> value_;
    kaede::error error_;
public:
    result(T value) : value_(std::move(value)), error_{errc::ok} {}
    result(errc code, int native = 0) : error_{code, native} {}
    // result<T> 的错误值构造函数，允许直接将 kaede::error 隐式转换为失败结果，
    // 使内部错误透传无需解包重构。
    // Converting error constructor for result<T> enabling zero-boilerplate error propagation.
    result(kaede::error e) : error_(e) {}
    explicit operator bool() const noexcept { return value_.has_value(); }
    kaede::error error() const noexcept { return error_; }
    const T& operator*() const & noexcept { return *value_; }
    T& operator*() & noexcept { return *value_; }
    T&& operator*() && noexcept { return std::move(*value_); }
    const T* operator->() const noexcept { return &*value_; }
    T* operator->() noexcept { return &*value_; }
};

// 不返回值的操作使用这个特化。默认构造表示成功。
// Use this specialization for operations that return no value. Default construction indicates
// success.
template<>
class [[nodiscard]] result<void> {
    kaede::error error_;
public:
    result(errc code = errc::ok, int native = 0) : error_{code, native} {}
    // result<void> 特化的错误值构造函数，统一无返回值操作的错误透传写法。
    // Converting error constructor for the result<void> specialization.
    result(kaede::error e) : error_(e) {}
    explicit operator bool() const noexcept { return error_.code == errc::ok; }
    kaede::error error() const noexcept { return error_; }
};

} // namespace kaede
