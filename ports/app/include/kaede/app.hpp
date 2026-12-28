// app.hpp 以字符串视图和布尔值读取 app.h 提供的构建元数据。
// app.hpp reads the build metadata exposed by app.h as string views and booleans.

#pragma once

#include <kaede/app.h>
#include <string_view>

namespace kaede::app {

// 包装 const kaede_dependency*，提供安全 operator bool()、version() 与 revision()，
// 空指针时返回空视图与 0。
// Safe nullable wrapper over const kaede_dependency*.
class dependency_info {
    const kaede_dependency* entry_;
public:
    // 显式构造函数，接收 kaede_app_dependencies 表项指针或 nullptr。
    // Constructs from table entry pointer or nullptr.
    explicit dependency_info(const kaede_dependency* entry) : entry_(entry) {}
    explicit operator bool() const noexcept { return entry_ != nullptr; }
    std::string_view version() const noexcept { return entry_ ? entry_->version : ""; }
    unsigned revision() const noexcept { return entry_ ? entry_->revision : 0; }
};

// 无状态应用上下文门面，提供 name()、version()、target()、profile()、is_wasm()、has_feature(sv) 与
// dependency(sv)（直接用 string_view 比较避免构造空终止字符串）。
// Stateless facade returning string_view metadata and comparing feature/dependency names without
// C-string copies.
struct context {
    std::string_view name() const noexcept { return kaede_app_name(); }
    std::string_view version() const noexcept { return kaede_app_version(); }
    std::string_view target() const noexcept { return kaede_app_target(); }
    std::string_view profile() const noexcept { return kaede_app_profile(); }
    bool is_wasm() const noexcept { return kaede_app_is_wasm() != 0; }
    bool has_feature(std::string_view feature) const noexcept {
        for (auto p = kaede_app_features; *p; ++p)
            if (feature == *p) return true;
        return false;
    }
    dependency_info dependency(std::string_view name) const noexcept {
        for (auto p = kaede_app_dependencies; p->name; ++p)
            if (name == p->name) return dependency_info(p);
        return dependency_info(nullptr);
    }
};

// 返回默认构造的 context 实例作为统一访问入口。
// Returns the current application context.
inline context current() noexcept { return {}; }

} // namespace kaede::app
