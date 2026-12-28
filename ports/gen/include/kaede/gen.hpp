// gen.hpp 以 C++ 对象读取生成器输入并管理输出文件。
// gen.hpp reads generator inputs and manages output files with C++ objects.

#pragma once

#include <kaede/gen.h>
#include <kaede/result.hpp>
#include <string>
#include <string_view>

namespace kaede::gen {

namespace detail {
// 映射 EINVAL/ENOENT/EACCES/EPERM/EROFS 至对应 kaede::errc，其余归 io_error。
// Maps errno codes to kaede::error.
inline error failure(int code) {
    if (code == EINVAL) return {errc::invalid_argument, code};
    if (code == ENOENT) return {errc::not_found, code};
    if (code == EACCES || code == EPERM || code == EROFS) return {errc::permission_denied, code};
    return {errc::io_error, code};
}
} // namespace detail

// 延迟打开式输出目标句柄，每次 write 通过 kaede_gen_output 校验声明并全量写入。
// Deferred output handle bound to one declared output name.
class output_file {
    kaede_gen_context ctx_;
    std::string name_;
public:
    // 构造输出句柄。
    // Constructs from context and logical name.
    output_file(kaede_gen_context ctx, std::string_view name) : ctx_(ctx), name_(name) {}
    // 校验非空缓冲与无内嵌 \0，写入并检查 fwrite/fclose 双方状态。
    // Writes raw bytes to declared output with full error checking.
    result<void> write(const void* data, size_t size) const {
        if ((!data && size) || name_.find('\0') != std::string::npos) return errc::invalid_argument;
        FILE* f = kaede_gen_output(ctx_, name_.c_str());
        if (!f) return detail::failure(errno);
        const bool ok = !size || fwrite(data, 1, size, f) == size;
        const int code = errno;
        if (fclose(f) && ok) return detail::failure(errno);
        if (!ok) return detail::failure(code);
        return {};
    }
    // 写入 std::string_view 的便捷重载。
    // String-view overload delegating to raw-byte write.
    result<void> write(std::string_view data) const { return write(data.data(), data.size()); }
};

// 生成器上下文封装，由 (argc, argv) 构造并提供 input / output。
// C++ generator context wrapping argc/argv.
class context {
    kaede_gen_context ctx_;
public:
    context(int argc, char** argv) : ctx_{argc, argv} {}
    // 以 4 KiB 块读取声明输入文件（默认上限 16 MiB），超限提前关闭并返回 too_large。
    // Reads a declared input up to limit bytes.
    result<std::string> input(const std::string& name, size_t limit = 16u << 20) const {
        if (name.find('\0') != std::string::npos) return errc::invalid_argument;
        FILE* f = kaede_gen_input(ctx_, name.c_str());
        if (!f) return detail::failure(errno);
        std::string data;
        char block[4096];
        while (size_t n = fread(block, 1, sizeof block, f)) {
            if (n > limit - data.size()) {
                fclose(f);
                return errc::too_large;
            }
            data.append(block, n);
        }
        const bool ok = !ferror(f);
        const int code = errno;
        if (fclose(f)) return detail::failure(errno);
        if (!ok) return detail::failure(code);
        return data;
    }
    // 返回绑定到 name 的 output_file 对象。
    // Creates an output_file handle for name.
    output_file output(std::string_view name) const { return {ctx_, name}; }
};

} // namespace kaede::gen
