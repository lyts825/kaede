// process.hpp 查找宿主可执行文件、管理临时目录，并直接启动子进程和捕获输出。
// process.hpp finds host executables, manages temporary directories, and captures output from
// directly launched child processes.

#pragma once

#if defined(__wasi__)
#error "kaede/project requires a native host"
#endif

#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <string>
#include <vector>
#ifdef _WIN32
#ifndef NOMINMAX
#define NOMINMAX
#endif
#include <windows.h>
#include <random>
#else
#include <cerrno>
#include <fcntl.h>
#include <sys/wait.h>
#include <unistd.h>
#endif

namespace kaede::project::detail {
namespace files = std::filesystem;

// 将 std::filesystem::path 转换为普通 std::string UTF-8 字节串（兼容 C++20 u8string() 的 char8_t
// 返回类型）。
// Converts filesystem::path to UTF-8 std::string.
inline std::string utf8(const files::path& path) {
    auto s = path.u8string();
    return {reinterpret_cast<const char*>(s.data()), s.size()};
}

// 不可拷贝的 RAII 临时目录对象（Windows 随机后缀 CreateDirectoryW 最多 32 次，POSIX mkdtemp）。
// Non-copyable RAII temporary directory.
class temporary {
    files::path path_;
public:
    // 在系统临时目录下独占创建唯一子目录。失败则 path_ 为空。
    // Creates a unique temp subdirectory.
    temporary() {
        std::error_code ec;
        auto root = files::temp_directory_path(ec);
        if (ec) return;
#ifdef _WIN32
        std::random_device random;
        for (int attempt = 0; attempt < 32; ++attempt) {
            auto candidate = root / ("kaede-" + std::to_string(random()) + "-" + std::to_string(random()));
            if (CreateDirectoryW(candidate.c_str(), nullptr)) {
                path_ = std::move(candidate);
                break;
            }
            if (GetLastError() != ERROR_ALREADY_EXISTS) break;
        }
#else
        auto name = (root / "kaede-XXXXXX").string();
        if (mkdtemp(name.data())) path_ = name;
#endif
    }
    temporary(const temporary&) = delete;
    temporary& operator=(const temporary&) = delete;
    // 若 path_ 非空，递归删除临时目录。
    // Recursively removes the temp directory on destruction.
    ~temporary() {
        std::error_code ec;
        if (!path_.empty()) files::remove_all(path_, ec);
    }
    // 返回临时目录路径（创建失败时为空）。
    // Returns temp directory path.
    const files::path& path() const { return path_; }
};

// 按优先级解析 kaede 可执行文件：显式参数 → 环境变量 KAEDE_EXECUTABLE → PATH 搜索（Windows 找
// kaede.exe，POSIX 找具备 X_OK 的 kaede）。
// Locates the kaede executable via explicit path, KAEDE_EXECUTABLE, or PATH.
inline files::path executable(const std::string& explicit_path) {
    std::error_code ec;
    if (explicit_path.find('\0') != explicit_path.npos) return {};
    if (!explicit_path.empty()) return files::absolute(files::u8path(explicit_path), ec);
#ifdef _WIN32
    if (auto p = _wgetenv(L"KAEDE_EXECUTABLE"); p && *p) return files::absolute(p, ec);
    const wchar_t* path = _wgetenv(L"PATH");
    wchar_t found[32768];
    if (!path || !*path) return {};
    auto n = SearchPathW(path, L"kaede.exe", nullptr, 32768, found, nullptr);
    if (n && n < 32768) return found;
#else
    if (auto p = std::getenv("KAEDE_EXECUTABLE"); p && *p) return files::absolute(p, ec);
    if (auto path = std::getenv("PATH")) {
        std::string dirs(path);
        for (size_t i = 0; i < dirs.size();) {
            auto end = dirs.find(':', i);
            if (i != end) {
                auto p = files::path(dirs.substr(i, end - i)) / "kaede";
                if (access(p.c_str(), X_OK) == 0) return files::absolute(p, ec);
            }
            if (end == dirs.npos) break;
            i = end + 1;
        }
    }
#endif
    return {};
}

#ifdef _WIN32
// 按 CommandLineToArgvW 规则精确转义双引号与连续反斜杠（不经 cmd.exe）。
// Quotes one wide argv element safely for Win32 command lines.
//
// Quote one argv element for the Windows command line. No command interpreter
// participates, including when a value contains quotes or shell metacharacters.
inline std::wstring quoted_argument(const std::wstring& arg) {
    std::wstring result(1, L'"');
    size_t slashes = 0;
    for (auto c : arg) {
        if (c == L'\\') { ++slashes; continue; }
        result.append(c == L'"' ? 2 * slashes + 1 : slashes, L'\\');
        result += c;
        slashes = 0;
    }
    result.append(2 * slashes, L'\\');
    return result + L'"';
}

// Windows 使用 PROC_THREAD_ATTRIBUTE_HANDLE_LIST 仅继承指定 3 个 stdio 句柄并设 CREATE_NO_WINDOW。
// POSIX fork/dup2/chdir/execv 后 waitpid。
// On Windows, inherits only the 3 stdio handles via PROC_THREAD_ATTRIBUTE_HANDLE_LIST with
// CREATE_NO_WINDOW. On POSIX, fork/dup2/chdir/execv followed by waitpid.
inline int spawn(const files::path& program, const std::vector<std::string>& args,
                 const files::path& cwd, const files::path& streams) {
    std::wstring line = quoted_argument(program.wstring());
    for (auto& arg : args) {
        int width = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, arg.c_str(), -1, nullptr, 0);
        if (width <= 0) return -1;
        std::wstring verb(width, L'\0');
        MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, arg.c_str(), -1, verb.data(), width);
        verb.pop_back();
        line += L" " + quoted_argument(verb);
    }
    SECURITY_ATTRIBUTES security{sizeof(SECURITY_ATTRIBUTES), nullptr, TRUE};
    // 持有 stdin/stdout/stderr 三个句柄并在作用域退出时统一关闭。
    // Local RAII holder for redirected stdio handles.
    struct handles {
        HANDLE h[3]{};
        // 逐一关闭非空且非 INVALID_HANDLE_VALUE 的句柄。
        // Closes valid Windows handles.
        ~handles() { for (auto f : h) if (f && f != INVALID_HANDLE_VALUE) CloseHandle(f); }
    } io;
    int i = 0;
    for (auto name : {"stdin", "stdout", "stderr"}) {
        auto f = CreateFileW((streams / name).c_str(), i ? GENERIC_WRITE : GENERIC_READ,
                             FILE_SHARE_READ, &security, i ? CREATE_NEW : OPEN_EXISTING, 0, nullptr);
        if (f == INVALID_HANDLE_VALUE) return -1;
        io.h[i++] = f;
    }
    SIZE_T size = 0;
    InitializeProcThreadAttributeList(nullptr, 1, 0, &size);
    std::vector<unsigned char> storage(size);
    STARTUPINFOEXW start{};
    start.StartupInfo.cb = sizeof(start);
    start.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
    start.StartupInfo.hStdInput = io.h[0];
    start.StartupInfo.hStdOutput = io.h[1];
    start.StartupInfo.hStdError = io.h[2];
    start.lpAttributeList = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(storage.data());
    if (!InitializeProcThreadAttributeList(start.lpAttributeList, 1, 0, &size)) return -1;
    PROCESS_INFORMATION proc{};
    bool ok = UpdateProcThreadAttribute(start.lpAttributeList, 0, PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
                                        io.h, sizeof(io.h), nullptr, nullptr) &&
              CreateProcessW(program.c_str(), line.data(), nullptr, nullptr, TRUE,
                             EXTENDED_STARTUPINFO_PRESENT | CREATE_NO_WINDOW, nullptr,
                             cwd.empty() ? nullptr : cwd.c_str(), &start.StartupInfo, &proc);
    DeleteProcThreadAttributeList(start.lpAttributeList);
    if (!ok) return -1;
    CloseHandle(proc.hThread);
    DWORD status = 0;
    ok = WaitForSingleObject(proc.hProcess, INFINITE) == WAIT_OBJECT_0 && GetExitCodeProcess(proc.hProcess, &status);
    CloseHandle(proc.hProcess);
    return ok ? static_cast<int>(status) : -1;
}
#else
// Windows 使用 PROC_THREAD_ATTRIBUTE_HANDLE_LIST 仅继承指定 3 个 stdio 句柄并设 CREATE_NO_WINDOW。
// POSIX fork/dup2/chdir/execv 后 waitpid。
// On Windows, inherits only the 3 stdio handles via PROC_THREAD_ATTRIBUTE_HANDLE_LIST with
// CREATE_NO_WINDOW. On POSIX, fork/dup2/chdir/execv followed by waitpid.
inline int spawn(const files::path& program, const std::vector<std::string>& args,
                 const files::path& cwd, const files::path& streams) {
    std::vector<char*> argv{const_cast<char*>(program.c_str())};
    for (auto& s : args) argv.push_back(const_cast<char*>(s.c_str()));
    argv.push_back(nullptr);
    const files::path names[] = {streams / "stdin", streams / "stdout", streams / "stderr"};
    auto pid = fork();
    if (pid == -1) return -1;
    if (pid == 0) {
        for (int i = 0; i < 3; ++i) {
            int fd = open(names[i].c_str(), i ? O_WRONLY | O_CREAT | O_EXCL : O_RDONLY, 0600);
            if (fd < 0 || dup2(fd, i) == -1) _exit(126);
            if (fd != i) close(fd);
        }
        if (!cwd.empty() && chdir(cwd.c_str()) != 0) _exit(126);
        execv(program.c_str(), argv.data());
        _exit(127);
    }
    int status;
    while (waitpid(pid, &status, 0) < 0) if (errno != EINTR) return -1;
    return WIFEXITED(status) ? WEXITSTATUS(status) : -1;
}
#endif

// 二进制读取子进程输出流文件，限制最大 32 MiB。
// Reads a captured stream file up to 32 MiB.
inline bool read_file(const files::path& path, std::string& out) {
    std::ifstream f(path, std::ios::binary | std::ios::ate);
    auto n = f.tellg();
    if (n < 0 || n > (32 << 20)) return false;
    out.resize(static_cast<size_t>(n));
    f.seekg(0);
    return out.empty() || bool(f.read(out.data(), n));
}

// 编排临时目录、写入 stdin、调用 spawn 并回读 stdout/stderr。
// Orchestrates temp dir creation, stdin write, spawn, and stdout/stderr capture.
inline int invoke(const files::path& program, const std::vector<std::string>& args,
                  const files::path& cwd, const std::string& input, std::string& out, std::string& err) {
    if (program.empty()) { err = "kaede executable was not found"; return -1; }
    for (auto& s : args) {
        if (s.find('\0') != s.npos) { err = "invalid kaede argument"; return -1; }
    }
    temporary streams;
    auto& dir = streams.path();
    if (dir.empty()) { err = "cannot create temporary directory"; return -1; }
    std::ofstream f(dir / "stdin", std::ios::binary);
    f.write(input.data(), input.size());
    f.close();
    if (!f) { err = "cannot prepare standard input"; return -1; }
    int status = spawn(program, args, cwd, dir);
    if (status < 0 || !read_file(dir / "stdout", out) || !read_file(dir / "stderr", err)) {
        err = "cannot run kaede or capture its output (32 MiB per stream)";
        return -1;
    }
    return status;
}

} // namespace kaede::project::detail
