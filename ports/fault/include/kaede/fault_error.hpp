// fault_error.hpp 定义类型化错误域、有界诊断附件和可转换为 C 状态值的失败对象。
// fault_error.hpp defines typed error domains, bounded diagnostic attachments, and failures
// convertible to C status values.

#pragma once

#include <kaede/fault.h>
#include <array>
#include <cstddef>
#include <cstdint>
#include <limits>
#include <memory>
#include <new>
#include <string_view>
#include <type_traits>
#include <utility>
#include <variant>

namespace kaede::fault {

// 错误域特质模板，默认 id = 0、name = "unregistered"。未特化枚举仍可作为独立 C++ 类型使用，
// 但无法导出为稳定 C ABI 状态（status() 会触发 static_assert）。
// Domain trait template. Specialize with a unique nonzero id and name for C ABI export.
//
// Specialize before first use. An unregistered enum still has a distinct
// C++ type, but cannot be exported as a stable C status.
template<class E>
struct domain {
    static constexpr std::uint32_t id = 0;
    static constexpr std::string_view name = "unregistered";
};

// 控制失败负载采集级别：minimal 不分配/不记录附件。standard 记录上下文/字段/文件名与行号。
// diagnostic 额外保留函数名并允许 attach_stack。
// Payload capture policy (minimal, standard, diagnostic).
enum class mode : std::uint8_t { minimal, standard, diagnostic };
// 标识每条 entry/record 的语义类别，供遍历与格式化器区分缩进与渲染方式。
// Entry category tag for context, key-value field, source location, or nested cause.
enum class kind : std::uint8_t { context, field, location, cause };
// 轻量源码位置值（file, function, line），配合 KAEDE_HERE 宏零开销传递。
// Lightweight source location record populated by KAEDE_HERE.
struct location {
    std::string_view file;
    std::string_view function;
    std::uint32_t line;
};

// 表示一条诊断附件的只读视图。failure 存活且内容保持原样时，视图有效。
// Read-only view of an attached diagnostic record, valid while the owning failure is alive and
// unchanged.
//
// Views are valid while the owning failure is alive and unchanged.
struct entry {
    kind type;
    unsigned depth;
    std::string_view key, text;
    std::int64_t code;
    std::int32_t native;
    std::uint32_t number; // source line or cause domain ID
};

inline constexpr std::size_t max_entries = 16;
inline constexpr std::size_t max_text_bytes = 768;

namespace detail {
template<class E, class... Set>
inline constexpr bool contains = (std::is_same_v<E, Set> || ...);

template<class...> inline constexpr bool unique_types = true;
template<class E, class... Rest>
inline constexpr bool unique_types<E, Rest...> = !contains<E, Rest...> && unique_types<Rest...>;

template<class E>
inline constexpr bool valid_domain =
    std::is_enum_v<E> && std::is_same_v<E, std::remove_cv_t<E>> &&
    !std::is_convertible_v<E, std::underlying_type_t<E>> &&
    std::numeric_limits<std::underlying_type_t<E>>::digits <= 63;

// 编译期校验错误域集合中非零 domain<Set>::id 是否两两互异。当 require_registered 为 true
// 时同时拒绝 id == 0 的未注册域。
// Compile-time uniqueness (and optional registration) check over domain IDs.
template<class... Set>
constexpr bool unique_ids(bool require_registered) {
    constexpr std::array<std::uint32_t, sizeof...(Set)> ids{domain<Set>::id...};
    for (std::size_t i = 0; i < ids.size(); ++i) {
        if (!ids[i]) {
            if (require_registered) return false;
            continue;
        }
        for (std::size_t j = i + 1; j < ids.size(); ++j)
            if (ids[i] == ids[j]) return false;
    }
    return true;
}

// block 内存储单条记录的紧致定长结构。采用 bytes 内偏移量（begin/middle/end）而非裸指针，
// 使拷贝可安全跨线程传递且无悬垂指针风险。
// Compact offset-based record stored inside block, avoiding borrowed pointers across
// copies/threads.
//
// Store offsets rather than borrowed pointers. Copies can travel to another
// thread and adding a cause takes a bounded snapshot, even for self-reference.
struct record {
    std::int64_t code;
    std::int32_t native;
    std::uint32_t number;
    std::uint16_t begin, middle, end;
    std::uint8_t depth;
    kind type;
};

// 固定容量附加载荷缓冲：rows[16] + bytes[768] + used/count 计数。
// Fixed-capacity attachment storage holding up to max_entries rows and max_text_bytes bytes.
struct block {
    std::array<record, max_entries> rows;
    std::array<char, max_text_bytes> bytes;
    std::uint16_t used = 0, count = 0;

    // Only the initialized prefixes are visible. A short message need not
    // clear or copy the entire reserve on the failure path.
    block() noexcept = default;
    // 自定义拷贝构造函数，仅拷贝已初始化的 count 条记录与 used 字节前缀，
    // 避免失败路径上无意义的整块 768 字节拷贝。
    // Prefix-only copy constructor avoiding full-buffer copies for short error messages.
    block(const block& src) noexcept : used(src.used), count(src.count) {
        for (std::size_t i = 0; i < count; ++i) rows[i] = src.rows[i];
        std::char_traits<char>::copy(bytes.data(), src.bytes.data(), used);
    }
};

// 管理 native_、mode_、truncated_ 及惰性分配的 std::unique_ptr<block>。在 nothrow
// 分配失败或超容量时仅置 truncated_ = true，永不抛异常。
// Manages native code, mode, truncation flag, and lazily allocated block under noexcept guarantees.
class payload {
    std::int32_t native_;
    mode mode_;
    bool truncated_ = false;
    std::unique_ptr<block> data_;

    // 向 block::bytes 追加字节。若剩余空间不足，按 UTF-8 多字节续字节掩码 0xc0 == 0x80
    // 回退边界后截断，并标记 truncated_ = true，避免破坏 UTF-8 完整性。
    // Appends bytes to block::bytes, truncating cleanly at a UTF-8 code point boundary if full.
    void append(std::string_view s) noexcept {
        auto& b = *data_;
        const std::size_t room = b.bytes.size() - b.used;
        if (s.size() > room) {
            std::size_t n = room;
            while (n && (static_cast<unsigned char>(s[n]) & 0xc0) == 0x80) --n;
            s = s.substr(0, n);
            truncated_ = true;
        }
        if (!s.empty()) {
            std::char_traits<char>::copy(b.bytes.data() + b.used, s.data(), s.size());
            b.used += static_cast<std::uint16_t>(s.size());
        }
    }

public:
    // 构造空载荷，不立即分配 block。
    // Constructs an empty payload with zero heap allocation.
    payload(std::int32_t native, mode m) noexcept : native_(native), mode_(m) {}
    payload(payload&&) noexcept = default;
    payload& operator=(payload&&) noexcept = default;
    // 使用 new (std::nothrow) 深拷贝 block。若源有数据但分配失败，将 truncated_ 设为 true 而不抛出
    // bad_alloc。
    // Nothrow deep-copy constructor that marks truncated_ if allocation fails.
    payload(const payload& src) noexcept
        : native_(src.native_), mode_(src.mode_), truncated_(src.truncated_),
          data_(src.data_ ? new (std::nothrow) block(*src.data_) : nullptr) {
        if (src.data_ && !data_) truncated_ = true;
    }
    payload& operator=(const payload& src) noexcept {
        if (this != &src) *this = payload(src);
        return *this;
    }

    std::int32_t native() const noexcept { return native_; }
    mode policy() const noexcept { return mode_; }
    std::size_t size() const noexcept { return data_ ? data_->count : 0; }
    bool truncated() const noexcept { return truncated_; }
    // 显式置 truncated_ = true，用于合并已截断的 cause 时向上游传递截断语义。
    // Marks payload as truncated (used when propagating truncated causes).
    void truncate() noexcept { truncated_ = true; }

    // 首次写入时通过 new (std::nothrow) block 惰性分配。若已截断、分配失败或达到 max_entries
    // 上限则置 truncated_ 并返回 false。否则依次写入 key/text 并追加 record。
    // Lazily allocates block and appends one entry. Returns false and marks truncated on OOM or
    // overflow.
    bool push(entry e) noexcept {
        if (!data_ && !truncated_) data_.reset(new (std::nothrow) block);
        if (!data_ || data_->count == max_entries) {
            truncated_ = true;
            return false;
        }
        auto& b = *data_;
        const auto begin = b.used;
        append(e.key);
        const auto middle = b.used;
        append(e.text);
        b.rows[b.count++] = {e.code, e.native, e.number, begin, middle, b.used,
                             static_cast<std::uint8_t>(e.depth), e.type};
        return true;
    }

    entry get(std::size_t i) const noexcept {
        const auto& r = data_->rows[i];
        const std::string_view bytes(data_->bytes.data(), data_->used);
        return {r.type, r.depth, bytes.substr(r.begin, r.middle - r.begin),
                bytes.substr(r.middle, r.end - r.middle), r.code, r.native, r.number};
    }
};
} // namespace detail

template<class... Errors>
class [[nodiscard]] failure {
    static_assert(sizeof...(Errors) > 0, "declare at least one error domain");
    static_assert((detail::valid_domain<Errors> && ...),
                  "error domains must be scoped enums representable as int64_t");
    static_assert(detail::unique_types<Errors...>, "duplicate fault domain type");
    static_assert(detail::unique_ids<Errors...>(false), "duplicate fault domain ID");
    template<class...> friend class failure;
    using codes = std::variant<Errors...>;
    codes code_;
    detail::payload info_;

    // failure 内部辅助方法：仅在 policy() != mode::minimal 时调用 info_.push(item)，保证 minimal
    // 模式严格零分配。
    // Appends an entry only when policy() != mode::minimal.
    void add(entry item) noexcept {
        if (policy() != mode::minimal) info_.push(item);
    }

public:
    // 从错误域集合内的单个枚举值 code 构造 failure<Errors...>。通过 SFINAE 限制 E 必须属于
    // Errors...。
    // Constructs a failure from a member enum code in Errors....
    template<class E, std::enable_if_t<detail::contains<E, Errors...>, int> = 0>
    explicit failure(E code, std::int32_t native = 0, mode m = mode::standard) noexcept
        : code_(code), info_(native, m) {}

    // 宽化移动构造函数：仅当源错误域集合 From... 是当前 Errors... 的子集时可用，
    // 实现编译期穷举错误域向上传播。
    // Widening move constructor allowing conversion when From... is a subset of Errors....
    //
    // A callee's complete error set must be covered by the caller.
    template<class... From, std::enable_if_t<(detail::contains<From, Errors...> && ...), int> = 0>
    failure(failure<From...>&& src) noexcept
        : code_(src.visit([](auto e) -> codes { return e; })),
          info_(std::move(src.info_)) {}

    template<class F>
    decltype(auto) visit(F&& f) const {
        return std::visit(std::forward<F>(f), code_);
    }

    template<class E>
    const E* get_if() const noexcept {
        static_assert(detail::contains<E, Errors...>, "undeclared fault domain");
        return std::get_if<E>(&code_);
    }

    template<auto Code>
    bool is() const noexcept {
        const auto* p = get_if<decltype(Code)>();
        return p && *p == Code;
    }

    std::string_view domain_name() const noexcept {
        return visit([](auto e) -> std::string_view { return domain<decltype(e)>::name; });
    }
    std::uint32_t domain_id() const noexcept {
        return visit([](auto e) -> std::uint32_t { return domain<decltype(e)>::id; });
    }
    std::int64_t code() const noexcept {
        return visit([](auto e) { return static_cast<std::int64_t>(e); });
    }
    std::int32_t native() const noexcept { return info_.native(); }
    mode policy() const noexcept { return info_.policy(); }
    bool truncated() const noexcept { return info_.truncated(); }
    std::size_t size() const noexcept { return info_.size(); }

    // 按插入顺序遍历所有已记录的 entry 并回调 f(entry)，零拷贝暴露视图。
    // Iterates attached entries in order, invoking f(entry) with zero-copy views.
    template<class F>
    void for_each(F&& f) const {
        const auto count = size();
        for (std::size_t i = 0; i < count; ++i) f(info_.get(i));
    }

    failure& context(std::string_view text) & noexcept {
        add({kind::context, 0, {}, text, 0, 0, 0});
        return *this;
    }
    failure&& context(std::string_view text) && noexcept {
        return std::move(context(text));
    }
    failure& field(std::string_view key, std::string_view value) & noexcept {
        add({kind::field, 0, key, value, 0, 0, 0});
        return *this;
    }
    failure&& field(std::string_view key, std::string_view value) && noexcept {
        return std::move(field(key, value));
    }
    failure& at(location site) & noexcept {
        if (policy() != mode::minimal) {
            const auto pos = site.file.find_last_of("/\\");
            if (pos != site.file.npos) site.file.remove_prefix(pos + 1);
            add({kind::location, 0, site.file, policy() == mode::diagnostic ? site.function :
                 std::string_view{}, 0, 0, site.line});
        }
        return *this;
    }
    failure&& at(location site) && noexcept { return std::move(at(site)); }

    template<class... Other>
    failure& cause(const failure<Other...>& src) & noexcept {
        if (policy() == mode::minimal) return *this;
        const auto count = src.size();
        if (!info_.push({kind::cause, 1, src.domain_name(), {}, src.code(),
                         src.native(), src.domain_id()})) return *this;
        for (std::size_t i = 0; i < count; ++i) {
            auto item = src.info_.get(i);
            ++item.depth;
            if (!info_.push(item)) break;
        }
        if (src.truncated()) info_.truncate();
        return *this;
    }
    template<class... Other>
    failure&& cause(const failure<Other...>& src) && noexcept {
        return std::move(cause(src));
    }

    kaede_fault_status status() const noexcept {
        static_assert(detail::unique_ids<Errors...>(true),
                      "register a nonzero domain ID for every C ABI error");
        return {code(), domain_id(), native()};
    }
};

} // namespace kaede::fault

namespace kaede {
// kaede::fail 简洁工厂（native = 0），推导出单域 failure<E>。
// Convenience factory creating failure<E> with native = 0.
template<class E>
[[nodiscard]] fault::failure<E> fail(E e, fault::mode m = fault::mode::standard) noexcept {
    return fault::failure<E>(e, 0, m);
}
// kaede::fail 重载，支持同时绑定底层原生错误码 native。
// Overload capturing a native error code alongside e.
template<class E>
[[nodiscard]] fault::failure<E> fail(E e, std::int32_t native, fault::mode m = fault::mode::standard) noexcept {
    return fault::failure<E>(e, native, m);
}
} // namespace kaede

// 展开为调用处的源码位置，供错误对象保存。
// Expands to the caller's source location for a failure to record.
#define KAEDE_HERE ::kaede::fault::location{__FILE__, __func__, __LINE__}
// 创建失败对象，并记录调用处的文件、函数和行号。
// Creates a failure with the caller's file, function, and line number.
#define KAEDE_FAIL(...) ::kaede::fail(__VA_ARGS__).at(KAEDE_HERE)
