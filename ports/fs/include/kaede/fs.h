// fs.h 校验目录访问权限和相对路径，解析 C 接口使用的文件路径。
// fs.h validates directory permissions and relative paths for C file access.

#pragma once

#include <errno.h>
#include <stdio.h>
#include <string.h>
#include <sys/stat.h>
#ifdef __wasi__
#include <kaede/detail/slots.h>
#elif defined(_WIN32)
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#endif

enum { KAEDE_FS_NONE, KAEDE_FS_READ, KAEDE_FS_WRITE, KAEDE_FS_MANAGE };
enum { KAEDE_FS_PATH_CAP = 4096 };

// 沙盒目录句柄：保存根目录路径 root[4096] 与能力等级 level（KAEDE_FS_NONE/READ/WRITE/MANAGE）。
// Capability-bounded directory handle storing root path and access level.
typedef struct kaede_directory {
    char root[KAEDE_FS_PATH_CAP];
    int level;
} kaede_directory;

#ifdef _WIN32
// 使用 MB_ERR_INVALID_CHARS 将 UTF-8 路径严格转换为 UTF-16。失败时置 errno = EINVAL。
// Strict UTF-8 to UTF-16 path conversion.
static inline int kaede_fs_wide(const char *path, wchar_t *wide) {
    if (MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, path, -1, wide, KAEDE_FS_PATH_CAP)) return 1;
    errno = EINVAL;
    return 0;
}

// 检测 CON、AUX、PRN、NUL、COM0–9、LPT0–9、CONIN、CONOUT 等保留设备名（忽略尾随空格及扩展名）。
// Detects reserved device filenames regardless of extension or trailing spaces.
static inline int kaede_fs_device(const char *component) {
    size_t n = strcspn(component, "./");
    while (n && component[n-1] == ' ') --n;
    if (n == 3) return !_strnicmp(component, "CON", 3) || !_strnicmp(component, "AUX", 3)
        || !_strnicmp(component, "PRN", 3) || !_strnicmp(component, "NUL", 3);
    if (n == 4 && component[3] >= '0' && component[3] <= '9')
        return !_strnicmp(component, "COM", 3) || !_strnicmp(component, "LPT", 3);
    return (n == 6 && !_strnicmp(component, "CONIN$", 6))
        || (n == 7 && !_strnicmp(component, "CONOUT$", 7));
}
#endif

// 跨平台判定路径是否存在且为目录（Windows 用 GetFileAttributesW，POSIX/WASI 用 stat + S_ISDIR）。
// Checks whether path exists and is a directory.
static inline int kaede_fs_is_dir(const char *path) {
#ifdef _WIN32
    wchar_t wide[KAEDE_FS_PATH_CAP];
    if (!kaede_fs_wide(path, wide)) return 0;
    DWORD a = GetFileAttributesW(wide);
    return a != INVALID_FILE_ATTRIBUTES && (a & FILE_ATTRIBUTE_DIRECTORY) != 0;
#else
    struct stat st;
    return stat(path, &st) == 0 && S_ISDIR(st.st_mode);
#endif
}

// 验证 slot 名（1–63 字节 [0-9a-zA-Z_-]），WASI 绑定预打开槽 /<slot>，Native 绑定显式 native_root。
// 若目录不存在则降级 level = KAEDE_FS_NONE。
// Opens a capability handle for a WASI preopen slot or explicit native root.
//
// A native root is explicit. On WASI only the runtime's preopened slot exists.
static inline kaede_directory kaede_fs_dir(const char *slot, const char *native_root, int native_level) {
    kaede_directory d = {{0}, KAEDE_FS_NONE};
    if (!slot || !*slot || strlen(slot) > 63 ||
        strspn(slot, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ_-") != strlen(slot)) return d;
#ifdef __wasi__
    (void)native_root;
    (void)native_level;
    d.level = kaede_fs_declared(slot);
    d.root[0] = '/';
    strcpy(d.root + 1, slot);
#else
    if (!native_root || !*native_root || strlen(native_root) >= sizeof(d.root)
        || native_level < KAEDE_FS_READ || native_level > KAEDE_FS_MANAGE) return d;
    strcpy(d.root, native_root);
    d.level = native_level;
#endif
    if (!d.level || !kaede_fs_is_dir(d.root)) d.level = KAEDE_FS_NONE;
    return d;
}

// 校验句柄非空、具备非零权限等级且根目录当前仍可访问。
// Checks handle validity, nonzero level, and live root directory.
static inline int kaede_fs_available(const kaede_directory *dir) {
    return dir && dir->level && kaede_fs_is_dir(dir->root);
}

// 按目录权限和目标路径的各个分段进行校验，将结果写入调用方提供的缓冲区。
// Checks directory permissions and path components before writing the resolved path to the caller's
// buffer.
//
// Reject path escapes and existing native links. Native directories should be
// trusted by the caller. Only the VM enforces isolation against concurrent edits.
static inline int kaede_fs_resolve(const kaede_directory *dir, const char *relative, int need,
                                 char output[KAEDE_FS_PATH_CAP]) {
    if (!dir || !dir->level || dir->level < need) return EACCES;
    if (!relative || !*relative || strpbrk(relative, "\\:<>\"|*?")) return EINVAL;
    size_t used = strlen(dir->root);
    if (used + strlen(relative) + 2 > KAEDE_FS_PATH_CAP) return ENAMETOOLONG;
    memcpy(output, dir->root, used);
    for (const char *p = relative; ;) {
        size_t n = strcspn(p, "/");
        if (!n || p[n-1] == '.' || p[n-1] == ' ') return EINVAL;
        for (size_t i = 0; i < n; ++i) if ((unsigned char)p[i] < 32) return EINVAL;
        output[used++] = '/';
        memcpy(output + used, p, n);
        used += n;
        output[used] = 0;
#ifdef _WIN32
        if (kaede_fs_device(p)) return EINVAL;
        wchar_t wide[KAEDE_FS_PATH_CAP];
        if (!kaede_fs_wide(output, wide)) return EINVAL;
        DWORD attr = GetFileAttributesW(wide);
        if (attr != INVALID_FILE_ATTRIBUTES && (attr & FILE_ATTRIBUTE_REPARSE_POINT)) return EACCES;
#elif !defined(__wasi__)
        struct stat st;
        if (lstat(output, &st) == 0 && !S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode)) return EACCES;
#endif
        if (p[n] == 0) return 0;
        p += n + 1;
    }
}

// 调用 kaede_fs_resolve 做安全路径与权限检查后以二进制模式打开文件（Windows 用 _wfopen，其余
// fopen）。
// Resolves and opens a file inside dir in binary read or write mode.
static inline FILE *kaede_fs_file(const kaede_directory *dir, const char *relative, int write) {
    char path[KAEDE_FS_PATH_CAP];
    int rc = kaede_fs_resolve(dir, relative, write ? KAEDE_FS_WRITE : KAEDE_FS_READ, path);
    if (rc) { errno = rc; return NULL; }
#ifdef _WIN32
    wchar_t wide[KAEDE_FS_PATH_CAP];
    if (!kaede_fs_wide(path, wide)) return NULL;
    return _wfopen(wide, write ? L"wb" : L"rb");
#else
    return fopen(path, write ? "wb" : "rb");
#endif
}
