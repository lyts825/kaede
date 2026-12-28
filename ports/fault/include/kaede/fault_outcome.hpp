// fault_outcome.hpp 在 kaede::outcome 中保存成功值或类型化错误，并提供错误传播和结果组合。
// fault_outcome.hpp stores successful values or typed errors in kaede::outcome and provides
// propagation and composition.

#pragma once

#include <kaede/fault_error.hpp>
#include <cstdlib>
#include <functional>

namespace kaede {

template<class T, class... Errors> class outcome;

namespace fault::detail {
template<class T> inline constexpr bool is_failure = false;
template<class... E> inline constexpr bool is_failure<failure<E...>> = true;
template<class T> inline constexpr bool is_outcome = false;
template<class T, class... E> inline constexpr bool is_outcome<outcome<T, E...>> = true;

template<class... F> struct cases : F... { using F::operator()...; };
template<class... F> cases(F...) -> cases<F...>;

// outcome::recover 的内部适配：同时支持带参 handler(cause) 与无参 handler()，并通过 static_assert
// 要求非 void 结果的恢复函数必须返回替代值。
// Adapts recovery handlers accepting either (const error_type&) or (). Enforces returning a
// replacement value when T is non-void.
template<class Result, class F>
Result recover_value(F&& handler, const typename Result::error_type& cause) {
    auto call = [&]() -> decltype(auto) {
        if constexpr (std::is_invocable_v<F, const typename Result::error_type&>)
            return std::invoke(std::forward<F>(handler), cause);
        else
            return std::invoke(std::forward<F>(handler));
    };
    if constexpr (std::is_void_v<decltype(call())>) {
        static_assert(std::is_void_v<typename Result::value_type>,
                      "recovery of a value must supply a replacement");
        call();
        return {};
    } else {
        return call();
    }
}
} // namespace fault::detail

template<class T, class... Errors>
class [[nodiscard]] outcome {
    static_assert(std::is_void_v<T> || (std::is_object_v<T> && !std::is_array_v<T>),
                  "store a value or void, use reference_wrapper for borrowed objects");
    static_assert(!fault::detail::is_failure<std::remove_cv_t<T>>, "a failure cannot be the success type");
    using stored = std::conditional_t<std::is_void_v<T>, std::monostate, T>;
public:
    using value_type = T;
    using error_type = fault::failure<Errors...>;

private:
    std::variant<stored, error_type> data_;

    template<std::size_t I, class Self>
    static decltype(auto) checked(Self&& self) noexcept {
        if (self.data_.index() != I) std::abort();
        return std::get<I>(std::forward<Self>(self).data_);
    }

    template<class Self, class F>
    static decltype(auto) apply(Self&& self, F&& f) {
        if constexpr (std::is_void_v<T>) {
            return std::invoke(std::forward<F>(f));
        } else {
            return std::invoke(std::forward<F>(f), std::forward<Self>(self).value());
        }
    }

    template<class Self, class F, class G>
    static decltype(auto) dispatch(Self&& self, F&& ok, G&& fail) {
        static_assert((std::is_invocable_v<G, const Errors&> && ...),
                      "match must handle every error domain");
        if (self) return apply(std::forward<Self>(self), std::forward<F>(ok));
        return self.error().visit(std::forward<G>(fail));
    }

    // outcome::and_then 的静态实现：静态断言后续返回值也是 outcome 且能兼容承接当前全部错误域。
    // 失败时短路宽化传播原错误。
    // Implements and_then, statically verifying that downstream outcomes cover all incoming error
    // domains.
    template<class Self, class F>
    static auto bind(Self&& self, F&& f) {
        using next = std::decay_t<decltype(apply(std::forward<Self>(self), std::forward<F>(f)))>;
        static_assert(fault::detail::is_outcome<next> && std::is_convertible_v<error_type, next>,
                      "and_then must propagate all incoming error domains");
        if (!self) return next(std::forward<Self>(self).error());
        return apply(std::forward<Self>(self), std::forward<F>(f));
    }

public:
    // Never switch alternatives in place: throwing assignment of T must not
    // leave a third, valueless state in a result.
    outcome(const outcome&) = default;
    outcome(outcome&&) = default;
    outcome& operator=(const outcome&) = delete;
    outcome& operator=(outcome&&) = delete;

    // 仅在 T 为 void 时启用的默认构造函数，构造成功态 std::monostate。
    // Default constructor enabled only for outcome<void, Errors...>.
    template<class U = T, std::enable_if_t<std::is_void_v<U>, int> = 0>
    outcome() noexcept : data_(std::in_place_index<0>) {}

    template<class U, std::enable_if_t<!fault::detail::is_failure<std::decay_t<U>> &&
                                       std::is_convertible_v<U&&, T>, int> = 0>
    // 从可转换为 T 的非 failure 对象隐式构造成功态，避免与错误构造重载歧义。
    // Implicit value constructor excluded for failure types.
    outcome(U&& value) noexcept(std::is_nothrow_constructible_v<T, U&&>)
        : data_(std::in_place_index<0>, std::forward<U>(value)) {}

    template<class... Args, std::enable_if_t<std::is_constructible_v<T, Args...>, int> = 0>
    explicit outcome(std::in_place_t, Args&&... args)
        noexcept(std::is_nothrow_constructible_v<T, Args...>)
        : data_(std::in_place_index<0>, std::forward<Args>(args)...) {}

    template<class... From, std::enable_if_t<
        (fault::detail::contains<From, Errors...> && ...), int> = 0>
    // 从子集错误域 failure<From...> 构造失败态，支持在函数返回处自动宽化错误域。
    // Converting error constructor widening From... into Errors....
    outcome(fault::failure<From...> error) noexcept
        : data_(std::in_place_index<1>, std::move(error)) {}

    bool has_value() const noexcept { return data_.index() == 0; }
    explicit operator bool() const noexcept { return has_value(); }
    // 非中止式指针探测（另有 const 重载），成功时返回指向值的指针，失败返回 nullptr。
    // Non-aborting pointer accessor returning nullptr on failure (has const overload).
    T* value_if() noexcept { return std::get_if<0>(&data_); }
    const T* value_if() const noexcept { return std::get_if<0>(&data_); }
    // 非中止式错误指针探测（另有 const 重载），失败时返回指向 error_type 的指针，成功返回 nullptr。
    // Non-aborting error pointer accessor returning nullptr on success.
    error_type* error_if() noexcept { return std::get_if<1>(&data_); }
    const error_type* error_if() const noexcept { return std::get_if<1>(&data_); }
    error_type& error() & noexcept { return checked<1>(*this); }
    const error_type& error() const & noexcept { return checked<1>(*this); }
    error_type&& error() && noexcept { return checked<1>(std::move(*this)); }

    decltype(auto) value() & noexcept {
        if constexpr (std::is_void_v<T>) (void)checked<0>(*this);
        else return checked<0>(*this);
    }
    decltype(auto) value() const & noexcept {
        if constexpr (std::is_void_v<T>) (void)checked<0>(*this);
        else return checked<0>(*this);
    }
    decltype(auto) value() && noexcept {
        if constexpr (std::is_void_v<T>) (void)checked<0>(*this);
        else return checked<0>(std::move(*this));
    }
    decltype(auto) operator*() & noexcept { return value(); }
    decltype(auto) operator*() const & noexcept { return value(); }
    decltype(auto) operator*() && noexcept { return std::move(*this).value(); }
    // 返回成功值的地址。失败时访问值会中止程序。
    // Returns the address of the successful value. Accessing a value on failure aborts the program.
    T* operator->() noexcept { return std::addressof(value()); }
    const T* operator->() const noexcept { return std::addressof(value()); }

    template<class F, class G>
    decltype(auto) match(F&& ok, G&& fail) const & {
        return dispatch(*this, std::forward<F>(ok), std::forward<G>(fail));
    }
    template<class F, class G>
    decltype(auto) match(F&& ok, G&& fail) && {
        return dispatch(std::move(*this), std::forward<F>(ok), std::forward<G>(fail));
    }

    template<auto Code, class F>
    outcome recover(F&& handler) const & {
        if (!*this && error().template is<Code>())
            return fault::detail::recover_value<outcome>(std::forward<F>(handler), error());
        return *this;
    }
    template<auto Code, class F>
    outcome recover(F&& handler) && {
        if (!*this && error().template is<Code>())
            return fault::detail::recover_value<outcome>(std::forward<F>(handler), error());
        return std::move(*this);
    }

    template<class F>
    auto and_then(F&& f) const & { return bind(*this, std::forward<F>(f)); }
    template<class F>
    auto and_then(F&& f) && { return bind(std::move(*this), std::forward<F>(f)); }
};

namespace fault {

// 经典 overloaded 辅助工厂，构造 detail::cases<F...> 供 outcome::match 穷举分派多错误域。
// Constructs an overload-set visitor for exhaustive match dispatch.
template<class... F>
auto handlers(F... f) { return detail::cases{std::move(f)...}; }

// C ABI 状态码解码失败时的专用错误域（id = 0x43505801, "kaede.status"），表示未知域 ID
// 或枚举值越界。
// Error domain (kaede.status) reported when decoding an unknown or out-of-range kaede_fault_status.
enum class status_errc { invalid = 1 };
template<> struct domain<status_errc> {
    static constexpr std::uint32_t id = 0x43505801;
    static constexpr std::string_view name = "kaede.status";
};

namespace detail {
// 递归匹配 s.domain 与候选域 E, Rest... 的 domain<E>::id，并在转换前严格检查 s.code 是否落在 E
// 底层整型 [min, max] 范围内。
// Recursively matches s.domain against declared domain IDs and bounds-checks s.code against the
// enum's underlying integer range.
template<class Result, class E, class... Rest>
Result decode_status(kaede_fault_status s) noexcept {
    if (s.domain != domain<E>::id) {
        if constexpr (sizeof...(Rest)) return decode_status<Result, Rest...>(s);
        else return kaede::fail(status_errc::invalid);
    }
    using limits = std::numeric_limits<std::underlying_type_t<E>>;
    if (s.code < static_cast<std::int64_t>((limits::min)()) ||
        s.code > static_cast<std::int64_t>((limits::max)()))
        return kaede::fail(status_errc::invalid);
    return kaede::fail(static_cast<E>(s.code), s.native);
}
} // namespace detail

// C ABI 入口校验：静态断言所有声明域已注册非零唯一 ID，成功状态返回空 outcome，否则交由
// decode_status 转换为强类型失败。
// Decodes a C ABI kaede_fault_status into a typed outcome, ensuring unknown values become
// status_errc::invalid.
//
// The C side can supply unknown IDs and values. Validate the domain and
// representable range before converting the integer to a scoped enum.
template<class E, class... Rest>
outcome<void, E, Rest..., status_errc> from_status(kaede_fault_status s) noexcept {
    static_assert(detail::unique_ids<E, Rest...>(true),
                  "register distinct nonzero domain IDs for the C ABI");
    if (kaede_fault_is_ok(s)) return {};
    using result = outcome<void, E, Rest..., status_errc>;
    return detail::decode_status<result, E, Rest...>(s);
}
} // namespace fault
} // namespace kaede

// 声明结果变量、判错并附加 KAEDE_HERE 后提前返回，成功则解包绑定为 auto name。因展开含多条语句，在
// if/else 中须加花括号。
// Early-return try macro attaching KAEDE_HERE on error and binding name on success (wrap in braces
// inside conditionals).
//
// A declaration followed by a guard and a second declaration. Like any
// declaration block KAEDE_TRY must be enclosed in braces in conditional bodies.
#define KAEDE_TRY(name, ...) \
    auto kaede_fault_result_##name = (__VA_ARGS__); \
    if (!kaede_fault_result_##name) \
        return std::move(kaede_fault_result_##name).error().at(KAEDE_HERE); \
    auto name = std::move(kaede_fault_result_##name).value()

// 针对 outcome<void, ...> 的安全传播宏（do { ... } while (false) 包裹），static_assert 强制
// value_type 必须为 void。
// Void-only counterpart of KAEDE_TRY wrapped in do/while(false) with a static_assert.
#define KAEDE_TRYV(...) \
    do { \
        auto kaede_fault_void_result = (__VA_ARGS__); \
        static_assert(std::is_void_v<typename decltype(kaede_fault_void_result)::value_type>, \
                      "use KAEDE_TRY to bind a non-void value"); \
        if (!kaede_fault_void_result) \
            return std::move(kaede_fault_void_result).error().at(KAEDE_HERE); \
    } while (false)
