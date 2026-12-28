// gen.h 通过 C 接口查找和打开生成器声明的输入与输出。
// gen.h looks up and opens declared generator inputs and outputs through a C API.

#pragma once

#include <errno.h>
#include <stdio.h>
#include <string.h>

// 轻量上下文值对象，保存生成器入口的 int argc 与 char **argv。
// Holds generator argc/argv.
typedef struct kaede_gen_context {
    int argc;
    char **argv;
} kaede_gen_context;

// 校验声明相对逻辑名：禁止空串、\:<>\"|*?、空分量、尾随点/空格及 <32 控制字符。
// Validates a declared relative logical asset name.
static inline int kaede_gen_valid_name(const char *name) {
    if (!name || !*name || strpbrk(name, "\\:<>\"|*?")) return 0;
    for (const char *p = name;;) {
        size_t n = strcspn(p, "/");
        if (!n || p[n-1] == '.' || p[n-1] == ' ') return 0;
        for (size_t i = 0; i < n; ++i) if ((unsigned char)p[i] < 32) return 0;
        if (!p[n]) return 1;
        p += n + 1;
    }
}

// 遍历 argv[1..argc-1] 查找与 (prefix + name) 完全一致的参数（Windows 下将 \ 视同 /）。未找到置
// errno = ENOENT。
// Matches the exact CLI argument declared for an input or output name.
//
// Match the complete argument passed for a declaration. Never construct an
// absolute host path or fall back to opening the caller's string directly.
static inline const char *kaede_gen_path(kaede_gen_context ctx, const char *name, int output) {
    if (!ctx.argv || !kaede_gen_valid_name(name)) { errno = EINVAL; return NULL; }
#ifdef __wasi__
    const char *prefix = output ? "/out/" : "/in/";
#else
    const char *prefix = output ? "" : "../input/";
#endif
    size_t n = strlen(prefix);
    for (int i = 1; i < ctx.argc; ++i) {
        const char *arg = ctx.argv[i];
        if (!arg) continue;
        size_t j = 0;
        while (arg[j]) {
            char c = arg[j];
#ifdef _WIN32
            if (c == '\\') c = '/';
#endif
            if (c != (j < n ? prefix[j] : name[j-n])) break;
            ++j;
        }
        if (!arg[j] && j >= n && !name[j-n]) return arg;
    }
    errno = ENOENT;
    return NULL;
}

// 匹配输入声明路径并以 "rb" 打开。
// Opens a declared generator input for binary reading.
static inline FILE *kaede_gen_input(kaede_gen_context ctx, const char *name) {
    const char *path = kaede_gen_path(ctx, name, 0);
    return path ? fopen(path, "rb") : NULL;
}

// 匹配输出声明路径并以 "wb" 打开。
// Opens a declared generator output for binary writing.
static inline FILE *kaede_gen_output(kaede_gen_context ctx, const char *name) {
    const char *path = kaede_gen_path(ctx, name, 1);
    return path ? fopen(path, "wb") : NULL;
}
