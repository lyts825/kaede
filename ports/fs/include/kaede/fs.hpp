// fs.hpp 通过目录能力读写文件、列出目录项和原子替换文件。
// fs.hpp reads and writes files, lists entries, and replaces files atomically through a directory
// capability.

#pragma once

#include <kaede/fs.h>
#include <kaede/result.hpp>
#include <algorithm>
#include <array>
#include <memory>
#ifdef _WIN32
#include <direct.h>
#endif
#include <string>
#include <string_view>
#include <vector>
#ifdef __wasi__
#include <dirent.h>
#include <wasi/api.h>
#else
#include <filesystem>
#endif

namespace kaede::fs {

// 对应底层能力等级的强类型枚举：read / write / manage（含重命名与原子替换）。
// Strong enum mapping capability levels.
enum class access { read = KAEDE_FS_READ, write = KAEDE_FS_WRITE, manage = KAEDE_FS_MANAGE };

namespace detail {

// 将 errno / WASI 错误码映射为 kaede::error（保留 native）。
// Maps OS/WASI error codes to kaede::error.
inline error failure(int code) {
    switch (code) {
    case EACCES: case EPERM: case EROFS: return {errc::permission_denied, code};
    case EINVAL: case ENAMETOOLONG: return {errc::invalid_argument, code};
    case ENOENT: return {errc::not_found, code};
    case EEXIST: return {errc::already_exists, code};
    default: return {errc::io_error, code};
    }
}

// 全量写入并显式检查 fwrite 与 fclose 双方返回值，优先保留先发生的写入错误码。
// Writes buffer completely and checks both fwrite and fclose errors.
inline result<void> write(FILE* file, const void* data, size_t size) {
    if (!file) return failure(errno);
    const bool ok = size == 0 || fwrite(data, 1, size, file) == size;
    const int code = errno;
    if (fclose(file) && ok) return failure(errno);
    if (!ok) return failure(code);
    return {};
}

} // namespace detail

// 持有 kaede_directory 的 C++ 沙盒目录操作类，暴露 available()、allows() 与全部文件/目录方法。
// High-level sandboxed directory wrapper.
class directory {
    kaede_directory dir_;

    // 内部统一校验方法：未挂载返回 unavailable，含 \0 返回 invalid_argument，再调
    // kaede_fs_resolve。
    // Internal helper resolving a relative path against required capability.
    result<std::string> path(const std::string& name, access required) const {
        if (!dir_.level) return errc::unavailable;
        if (name.find('\0') != std::string::npos) return errc::invalid_argument;
        char file[KAEDE_FS_PATH_CAP];
        int rc = kaede_fs_resolve(&dir_, name.c_str(), static_cast<int>(required), file);
        if (rc) return detail::failure(rc);
        return std::string(file);
    }

    // 内部泛型分块读取（4 KiB 缓冲），严格执行 n > limit - data.size() 防溢出检查。
    // Chunked reader enforcing limit without integer overflow.
    template<class T>
    result<T> read(const std::string& name, size_t limit) const {
        if (!dir_.level) return errc::unavailable;
        if (name.find('\0') != std::string::npos) return errc::invalid_argument;
        FILE* f = kaede_fs_file(&dir_, name.c_str(), 0);
        if (!f) return detail::failure(errno);
        std::unique_ptr<FILE, decltype(&fclose)> owner(f, fclose);
        T data;
        std::array<typename T::value_type, 4096> buffer;
        while (size_t n = fread(buffer.data(), 1, buffer.size(), f)) {
            if (n > limit - data.size()) return errc::too_large;
            data.insert(data.end(), buffer.begin(), buffer.begin() + n);
        }
        if (ferror(f)) return detail::failure(errno);
        return data;
    }

public:
    // 从底层 C 句柄构造 directory。
    // Wraps a kaede_directory handle.
    explicit directory(kaede_directory handle) : dir_(handle) {}
    bool available() const noexcept { return kaede_fs_available(&dir_) != 0; }
    bool allows(access requested) const noexcept {
        return dir_.level >= static_cast<int>(requested) && available();
    }
    // 读取文件为 std::string，默认上限 16 MiB。
    // Reads file contents as std::string (16 MiB default cap).
    result<std::string> read_text(const std::string& name, size_t limit = 16u << 20) const {
        return read<std::string>(name, limit);
    }
    // 读取文件为字节向量，默认上限 16 MiB。
    // Reads file contents as raw bytes (16 MiB default cap).
    result<std::vector<unsigned char>> read_bytes(const std::string& name, size_t limit = 16u << 20) const {
        return read<std::vector<unsigned char>>(name, limit);
    }
    // 覆盖写入字节数组（拒绝 size > 0 && !data 与内嵌 \0）。
    // Writes raw bytes with null-pointer and NUL-byte checks.
    result<void> write_bytes(const std::string& name, const void* data, size_t size) const {
        if (!dir_.level) return errc::unavailable;
        if ((size && !data) || name.find('\0') != std::string::npos) return errc::invalid_argument;
        return detail::write(kaede_fs_file(&dir_, name.c_str(), 1), data, size);
    }
    // 转发至 write_bytes 写入文本。
    // Writes a std::string_view.
    result<void> write_text(const std::string& name, std::string_view data) const {
        return write_bytes(name, data.data(), data.size());
    }
    // 需 access::write。Windows 用 _wmkdir，其余 ::mkdir(..., 0755)。
    // Creates a subdirectory requiring access::write.
    result<void> mkdir(const std::string& name) const {
        auto p = path(name, access::write);
        if (!p) return p.error();
#ifdef _WIN32
        wchar_t wide[KAEDE_FS_PATH_CAP];
        if (!kaede_fs_wide(p->c_str(), wide) || _wmkdir(wide)) return detail::failure(errno);
#else
        if (::mkdir(p->c_str(), 0755)) return detail::failure(errno);
#endif
        return {};
    }
    // 返回已排序的直接子项名称列表。WASI 下直接调用 __wasi_fd_readdir 跳过 ./..
    // 并检测游标死循环（invalid_data）。
    // Returns sorted direct child names. On WASI invokes __wasi_fd_readdir directly, skipping ./..
    // and detecting cursor loops (invalid_data).
    result<std::vector<std::string>> list(const std::string& name = {}) const {
        if (!dir_.level) return errc::unavailable;
        auto p = name.empty() ? result<std::string>(std::string(dir_.root)) : path(name, access::read);
        if (!p) return p.error();
        std::vector<std::string> names;
#ifdef __wasi__
        DIR* d = opendir(p->c_str());
        if (!d) return detail::failure(errno);
        std::unique_ptr<DIR, decltype(&closedir)> owner(d, closedir);
        // Only names are needed. libc readdir may try an extra fstatat for
        // zero-inode entries, which can fail on a preopened mount root.
        std::array<uint8_t, 4096> buffer;
        __wasi_dircookie_t cookie = __WASI_DIRCOOKIE_START;
        for (;;) {
            size_t used = 0;
            auto rc = __wasi_fd_readdir(dirfd(d), buffer.data(), buffer.size(), cookie, &used);
            if (rc) return detail::failure(rc);
            size_t pos = 0;
            while (used - pos >= sizeof(__wasi_dirent_t)) {
                __wasi_dirent_t entry;
                memcpy(&entry, buffer.data() + pos, sizeof(entry));
                if (entry.d_namlen > used - pos - sizeof(entry)) break;
                pos += sizeof(entry);
                std::string value(reinterpret_cast<const char*>(buffer.data() + pos), entry.d_namlen);
                if (value != "." && value != "..") names.push_back(std::move(value));
                pos += entry.d_namlen;
                if (entry.d_next == cookie) return errc::invalid_data;
                cookie = entry.d_next;
            }
            if (used < buffer.size()) break;
            if (!pos) return errc::too_large;
        }
#else
        std::error_code ec;
        std::filesystem::directory_iterator it(std::filesystem::u8path(*p), ec), end;
        for (; !ec && it != end; it.increment(ec)) {
            auto value = it->path().filename().u8string();
            names.emplace_back(reinterpret_cast<const char*>(value.data()), value.size());
        }
        if (ec) return {errc::io_error, ec.value()};
#endif
        std::sort(names.begin(), names.end());
        return names;
    }

    // 在目标目录内独占创建临时文件。完整写入后替换目标，需要 manage 权限。
    // Creates a temporary file exclusively in the target directory. Replacing the destination after
    // the write requires manage access.
    result<void> atomic_write(const std::string& name, std::string_view data) const {
        auto dest = path(name, access::manage);
        if (!dest) return dest.error();
        for (unsigned i = 0; i < 64; ++i) {
            auto temp = path(name + ".kaede-tmp-" + std::to_string(i), access::manage);
            if (!temp) return temp.error();
#ifdef _WIN32
            wchar_t src[KAEDE_FS_PATH_CAP], dst[KAEDE_FS_PATH_CAP];
            if (!kaede_fs_wide(temp->c_str(), src) || !kaede_fs_wide(dest->c_str(), dst))
                return errc::invalid_argument;
            FILE* f = _wfopen(src, L"wbx");
#else
            FILE* f = fopen(temp->c_str(), "wbx");
#endif
            if (!f && errno == EEXIST) continue;
            if (!f) return detail::failure(errno);
            auto status = detail::write(f, data.data(), data.size());
#ifdef _WIN32
            if (status && MoveFileExW(src, dst, MOVEFILE_REPLACE_EXISTING)) return {};
            if (status) status = {errc::io_error, static_cast<int>(GetLastError())};
            _wremove(src);
#else
            if (status && !rename(temp->c_str(), dest->c_str())) return {};
            if (status) status = detail::failure(errno);
            remove(temp->c_str());
#endif
            return status;
        }
        return errc::already_exists;
    }
};

// 工厂函数，拒绝 slot/native_root 中的内嵌 \0。
// Factory function rejecting embedded \0 in slot/native_root.
inline directory dir(const std::string& slot, const std::string& native_root = {},
                     access native_level = access::read) {
    if (slot.find('\0') != std::string::npos || native_root.find('\0') != std::string::npos)
        return directory({});
    return directory(kaede_fs_dir(slot.c_str(), native_root.c_str(), static_cast<int>(native_level)));
}

} // namespace kaede::fs
