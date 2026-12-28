// app.h 通过 C 接口读取构建时写入的应用名称、版本、目标、依赖和特性。
// app.h exposes build-time application metadata, dependencies, and features through a C API.

#pragma once

#include <stddef.h>
#include <string.h>

// 依赖元信息描述符：const char *name、const char *version、unsigned revision。静态表以 name ==
// NULL 哨兵结尾。
// Descriptor for one resolved dependency (name, version, revision) in the null-terminated table.
typedef struct kaede_dependency {
    const char *name;
    const char *version;
    unsigned revision;
} kaede_dependency;

#ifdef __cplusplus
#define KAEDE_APP_DATA inline constexpr
#else
#define KAEDE_APP_DATA static
#endif
#include <kaede/detail/application.h>
#undef KAEDE_APP_DATA

// 返回构建时注入的 KAEDE_APP_NAME 字符串。
// Returns build-time KAEDE_APP_NAME.
static inline const char *kaede_app_name(void) { return KAEDE_APP_NAME; }
// 返回构建时注入的 KAEDE_APP_VERSION 字符串。
// Returns build-time KAEDE_APP_VERSION.
static inline const char *kaede_app_version(void) { return KAEDE_APP_VERSION; }
// 返回构建目标三元组 KAEDE_APP_TARGET。
// Returns build-time KAEDE_APP_TARGET.
static inline const char *kaede_app_target(void) { return KAEDE_APP_TARGET; }
// 返回当前构建配置名 KAEDE_APP_PROFILE（如 debug / release，亦用于 kaede::config 自动发现配置资源）。
// Returns build-time KAEDE_APP_PROFILE (also drives kaede::config profile asset discovery).
static inline const char *kaede_app_profile(void) { return KAEDE_APP_PROFILE; }
// 编译期依据 __wasi__ 宏返回 1（WASI 目标）或 0（Native 目标）。
// Returns 1 under __wasi__, otherwise 0.
static inline int kaede_app_is_wasm(void) {
#ifdef __wasi__
    return 1;
#else
    return 0;
#endif
}

// 线性扫描 kaede_app_dependencies 哨兵表查找指定名称的依赖项。name 为空或未找到时返回 NULL。
// Linearly searches kaede_app_dependencies by name.
static inline const kaede_dependency *kaede_app_dependency(const char *name) {
    for (const kaede_dependency *p = kaede_app_dependencies; p->name; ++p)
        if (name && !strcmp(p->name, name)) return p;
    return NULL;
}

// 线性扫描 kaede_app_features 检查某特性开关是否已启用。
// Checks whether name is present in kaede_app_features.
static inline int kaede_app_has_feature(const char *name) {
    for (const char *const *p = kaede_app_features; *p; ++p)
        if (name && !strcmp(*p, name)) return 1;
    return 0;
}
