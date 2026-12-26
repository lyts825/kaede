# Kaede

Kaede 用于构建、测试、运行和分发 C/C++ 工程。它用 kaede.toml 声明工程，用 kaede.lock 固定依赖。Windows 和 Linux 完整版自带原生工具链，支持按锁文件离线构建。

## 安装与使用

从 [GitHub Releases](https://github.com/lyts825/kaede/releases) 下载已发布版本。使用同版 SHA256SUMS 校验下载文件，完整解压，再把目录加入 PATH。

```sh
kaede version
kaede init hello
cd hello
kae run --offline
kaede test --frozen
```

**kae** 与 **kaede** 使用相同参数和退出码。Windows 包提供 **kae.cmd**，Unix 便携包提供指向主程序的软链接。

```sh
kaede build --help
kaede tree fmt
kaede lock --check --offline
kaede sync --ide-only
kaede export --help
```

已有工程迁移时，先备份原清单、锁文件和本地配置，再使用 **kaede.toml** 与 **kaede.lock**。环境变量使用 **KAEDE_*** 前缀，构建状态保存在 **.kaede/**。C++ 包标识与头文件仍可使用 **cpx/**。

## 内置 C++ 即时编译

在 Windows x64 或 Linux x86-64 上，`--jit=builtin` 可直接运行数值型 C++ 脚本。Kaede 解析源码并生成中间指令，再把指令编译成 x86-64 机器码，在当前进程中执行。内置后端不查找 Clang，也不创建依赖锁或磁盘代码缓存。请只运行可信代码。

从仓库根目录运行[平方和示例](examples/jit-sum.cpp)。程序计算前 100 个正整数的平方和，输出 `338350`。

```sh
kaede run examples/jit-sum.cpp --jit=builtin --timeout 2s
kaede repl --jit=builtin
```

在交互会话中逐行输入以下内容。两次调用分别输出 `42` 和 `44`。表达式末尾加分号会省略结果。

```cpp
int twice(int x) { return x * 2; }
int n = 21;
twice(n)
++n;
twice(n)
```

用 `%reset` 清空变量和函数，用 `%quit` 退出。圆括号或花括号未闭合时可以换行。交互终端遇到错误会保留上一轮的变量值，已写出的内容无法撤回。管道输入遇错即停止。`--timeout` 在会话中按每次输入单独计时。

### 支持范围

| 项目 | 内置后端的规则 |
| --- | --- |
| 入口和函数 | 脚本以无参数的 `int main()` 结尾。辅助函数先定义后调用，按值传参，调用时展开。不支持递归 |
| 变量 | 声明时初始化。支持 `int`（32 位）、`long long`（64 位）、`double`、`bool`、`const` 和 `auto`。整数有符号，不支持浮点转整数 |
| 表达式 | 算术、比较、短路求值、位运算（与、或、异或和取反）、条件运算符、`std::abs` 和 `std::sqrt`。赋值、自增和自减可用于独立语句或 `for` 子句 |
| 控制流 | `if`、`else`、`while`、`for`、`break`、`continue` 和 `return` |
| 输入和输出 | 识别 `<iostream>` 和 `<cmath>`。可用 `std::cout` 输出数值、字符串或字符字面量，用 `std::endl` 换行并刷新。脚本不接受命令行参数或标准输入 |

脚本默认按 C++20 处理。`--edition` 可指定 C++11 或更高标准，支持的语法范围相同。每次最多输入 1 MiB 源码。函数展开后最多容纳 32,768 条中间指令。整数除零或有符号算术溢出会终止本次执行。

需要模板、容器、宏或纯头文件库时，可选择下文的 Clang 后端。需要链接库时，直接用 `kaede run 文件.cpp` 原生编译。选定后端后，Kaede 遇错即报告，不会换后端重跑脚本。

## 使用 Clang 即时编译

`kaede run hello.cpp --jit` 和 `kaede repl` 默认使用外部 `clang-repl`。也可以用 `--jit=clang` 显式指定。只运行你信任的文件和依赖。

```sh
kaede run hello.cpp --jit -- first second
kaede repl --with cpx/optimize --with cpx/autodiff --offline
```

在同一个会话中逐行输入以下内容。最后一行输出 `size=3`。

```cpp
#include <cpx/optimize.hpp>
#include <cpx/autodiff.hpp>
#include <cstdio>
cpx::autodiff::point a{1.0, 2.0};
a.push_back(4.0);
printf("size=%zu\n", a.size());
```

输入 `%quit` 退出。使用裸表达式时，结果的显示方式取决于 Clang 版本。需要固定输出时请调用 `printf` 或 `std::cout`。

### 配置后端

原生编译不依赖 [Clang REPL](https://clang.llvm.org/docs/ClangRepl.html)。只有 Clang 后端会查找 `clang-repl`。可以把完整的可选组件放在主程序旁的 `jit/` 目录中，也可以使用本机安装的后端。请保留匹配的动态库和标准库头文件。

1. 如果设置了 `KAEDE_CLANG_REPL`，Kaede 只使用这个绝对路径。配置无效时直接报错。
2. 否则，Kaede 先检查主程序旁的 `jit/bin/clang-repl`。Windows 使用 `clang-repl.exe`。
3. 如果旁边没有后端，Kaede 在 `PATH` 中查找 `clang-repl`，然后依次尝试带版本号的 `clang-repl-23` 至 `clang-repl-20`。

### 选择脚本和依赖

单文件脚本需要 `int main()` 或 `int main(int, char**)`。程序从调用目录运行，可以读取标准输入。`--` 后的参数传给 `main`。脚本和会话默认采用 C++20，可用 `--edition c++17` 改写。脚本还支持内联的 `edition`、`defines` 和依赖声明。

`--with` 可以重复使用。Clang 后端只支持无需生成代码或链接的纯头文件依赖。包含系统库、自定义构建配置或二进制依赖的脚本请使用原生编译。工程目标、C 文件和 `kaede build` 也沿用原生构建。显式选择 JIT 后，运行失败不会改用另一个后端重试。

Clang JIT 脚本和原生脚本分别保存依赖锁。会话再按工作目录、语言标准和临时依赖区分。首次运行可加 `--offline`，随后可用相同的参数和 `--frozen` 重放依赖。会话内的变量和定义只在当前进程有效。

## 复用 Wasm 机器码

`--wasm-cache` 只用于 Wasm。首次编译会写入本机缓存，后续运行可复用机器码。省略这个选项或指定 `--engine interpreter` 时，运行器不读写机器码缓存。显式选择 `compiler` 时只复用机器码，`auto` 还会参考同一模块以相同参数成功运行的耗时。

```sh
kaede run ./guide.wasm --wasm-cache
kaede test --env-name portable --frozen --wasm-cache
kaede-vm --wasm-cache guide.wasm
```

每次运行仍会检查模块、导入和权限。引擎选择只在启动前发生，每次调用只执行一次应用。多线程模块始终使用编译器。

缓存位于 Windows 的 `%LOCALAPPDATA%\kaede-wasm-v1` 或 Linux 的 `$XDG_CACHE_HOME/kaede-wasm-v1`。Linux 未设置 `XDG_CACHE_HOME` 时使用 `~/.cache/kaede-wasm-v1`。这个目录与工程的 `--cache-dir` 分开。**请保持缓存私有，禁止向应用挂载缓存目录、其父目录或子目录。** 清理前先退出使用缓存的进程，移除 `kaede-wasm-v1` 后可重新生成缓存。

## 3.0.0-dev.22 变更记录

2026-12-26，提交 `de3fc14` 增加可选的内置即时编译（JIT）后端。原生构建、Clang 后端和 Wasm 参数保持兼容。Windows x64 和 WSL Ubuntu x86-64 各通过 44 项命令行检查。两端的 1,025 行计算输出与原生 `g++` 逐字节一致。内置后端仅支持上表中的数值子集。

## 3.0.0-dev.21 变更记录

2026-12-26，提交 `79593c8` 增加可选的单文件 C++ JIT、交互会话和 Wasm 机器码缓存。原生编译仍是默认方式，清单和锁文件格式不变。Windows x64 和 WSL Ubuntu x86-64 已验证原生运行、JIT、会话状态和 Wasm 缓存。JIT 暂不支持需要链接的依赖。

## 从源码构建

准备 Go 1.27.4，再运行以下命令。Windows 上将输出文件名设为 **kaede.exe**。

```sh
go build -o kaede ./cmd/kaede
```

发行构建使用 Python 3.11 或更新版本。**python scripts/fetch_release_runtime.py** 从 **linux-runtime-v1** Release 获取并校验 Linux 运行时。**python scripts/package.py --help** 列出工具链准备和便携包选项。
