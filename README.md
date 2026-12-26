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

## 用 KCC 和原生工具链混合编译

从仓库根目录运行[示例工程](examples/kcc/kaede.toml)。KCC 将 C 函数直接编译成 x86-64 目标文件。原生工具链编译使用标准库的 C++ 入口，再链接两个文件。输出的最后一行应为 `100 -> 338350`。

```sh
kaede run --project examples/kcc --release --kcc --frozen -v
```

在 `build`、`run` 和 `test` 中，`--kcc` 按源文件启用内置编译器。省略该选项时，工程沿用原来的构建方式。要单独生成目标文件，请用 `kaede compile`。可用参数、回退条件和链接要求见 [KCC 设计与使用说明](internal/kcc/README.md)。

配置好 WASI SDK 35 后，同一工程也可以交给混合引擎运行。KCC 直接生成 Wasm 目标文件。SDK 负责编译标准库入口和链接。`kaede-vm` 可单独报告热点循环的编译次数和回退次数。

```sh
kaede run --project examples/kcc --release --kcc --frozen --target wasm32-wasip1 --engine hybrid -v
kaede-vm --engine hybrid --jit-stats examples/kcc/.kaede/dist/wasm32-wasip1/release/kcc-example/kcc-example.wasm
```

## 内置 C++ 即时编译

在 Windows x64 或 Linux x86-64 上，`--jit=builtin` 可直接运行数值型 C++ 脚本。Kaede 解析源码并生成中间指令，再把指令编译成 x86-64 机器码，在当前进程中执行。内置后端不查找 Clang，也不创建依赖锁或磁盘代码缓存。请只运行可信代码。

内置 JIT 会尽量把简单 `for` 和 `while` 循环的计数器、累加值保留在寄存器里。正整数常量作除数时，部分除法和取余可改用乘法、移位和加减法。负数的商仍向零截断。比较结果只用于紧随其后的分支时，生成器可以直接根据比较结果跳转。

含输出或复杂控制流的循环沿用通用路径。两条路径都检查有符号整数溢出和除零。初始条件为假时，循环体不会执行。

JIT 只在入口条件足以排除溢出时，才省去计数器单步更新的检查。例如，`i < n` 成立时，同位宽的有符号整数 `i` 可以安全加一。对于 `i <= n`，还要确认 `n` 是小于该类型最大值的常量。累加值仍需单独检查。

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

内置后端能合并简单的条件更新，只有选中的分支才执行算术和溢出检查。对于步长为 1 或 −1、边界已知且至少执行 32 次的整数循环，后端可以直接计算部分累加结果，例如 `s += i`、`s += i * i`、`s += i / 31` 和 `s += i % 7`。计数器跨过零时，后端分段检查中途溢出。初值与预期不符或无法证明计算安全时，仍逐轮执行并报告原来的出错位置。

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

## 用内置 JIT 加速 Wasm 热点循环

在 Windows x64 或 Linux x86-64 上，单线程 Wasm 应用可用 `--engine hybrid` 加速反复执行的数值计算。虚拟机先解释执行。同一实例内，符合条件的循环累计回跳 32 次后，内置 JIT 可以从下一轮接管。函数返回后保留计数，实例退出后释放机器码。

```sh
kaede run ./guide.wasm --engine hybrid
kaede test --env-name portable --frozen --engine hybrid
kaede-vm --engine hybrid --jit-stats guide.wasm
```

短函数即使每次只循环一轮，也可能从调用它的外层循环获益。外层循环实际回跳 32 次后，虚拟机可以把后续调用合并为一批。纯数值计算在同一段机器码中执行。涉及数组时，虚拟机仍逐次检查访问范围。

独立运行器用 `--jit-stats` 向标准错误写入一行 JSON，应用的标准输出保持不变。`candidates` 和 `compiled` 分别统计候选数值循环和已编译的热点。`calls` 按逻辑调用计数，一批中的多次调用会分别计入。`fallbacks` 记录 JIT 回退次数。小型辅助函数也可由寄存器解释器执行，这部分不计入 JIT 调用。下例找到 11 个候选循环，其中 1 个热点编译并执行了 1 次。

```json
{"candidates":11,"compiled":1,"calls":1,"fallbacks":0}
```

内置 JIT 支持部分 `i32`、`i64` 和 `f64` 算术、比较与类型转换，也支持整数移位、位运算、整数 `select` 和部分常量除法。符合条件的整数求和、点积、条件筛选和数组变换可同时处理多个元素。支持 AVX2 的主机可一次处理 32 字节，其他主机按可用指令选择 16 字节向量或标量代码。浮点累加沿用原顺序。

连续数组循环最多可读两个输入区、写一个输出区。各区的地址须按相同的固定步长前进。支持逐项变换、原地累加和双数组合并。虚拟机先核对轮数和各区地址，再让机器码处理总计不超过 4 KiB 的私有副本。每块执行成功后，虚拟机才把结果写回原数组。

逐块执行时，如果输入与输出存在无法安全处理的重叠，或有一段越界，解释器从首个未完成的块继续。合并多个写入循环时，虚拟机在第一笔写入前检查整个函数的访问范围。若检查失败，就用原参数执行当前调用。已经完成的调用不会重跑。模块校验、权限检查、超时和输出限制照常生效。

短任务可能因扫描和校验多花时间。建议先比较同一输入下的总耗时。`auto` 仍在解释器和整模块编译器之间选择。`hybrid` 不能与 `--wasm-cache` 同用，多线程应用仍需编译器。

### 从 C++ 工程观察热点编译

将对应主机的 WASI SDK 35 归档路径写入环境变量 `KAEDE_WASI_SDK` 后，运行 `kaede init jithot --portable`，进入 `jithot` 目录。把 `src/main.cpp` 换成下面的代码。循环次数由命令行指定。

```cpp
#include <cstdint>
#include <cstdio>
#include <cstdlib>

int main(int argc, char** argv) {
    auto n = argc > 1 ? std::strtoul(argv[1], nullptr, 10) : 3000000UL;
    std::uint32_t x = 0x9e3779b9u;
    for (unsigned long i = 0; i < n; ++i) {
        x ^= x << 13;
        x ^= x >> 17;
        x ^= x << 5;
    }
    std::printf("%u\n", x);
}
```

```sh
kaede lock --offline
kaede fetch --all-targets --offline
kaede run --env-name portable --frozen --engine hybrid -- 3000000
kaede build --env-name portable --frozen --bundle
kaede-vm --engine hybrid --jit-stats .kaede/dist/wasm32-wasip1/release/jithot/jithot.wasm 3000000
```

两个运行命令都输出 `4077156488`。将最后的参数改为 `3`，结果为 `2075758394`。观察两次统计中的 `compiled` 和 `calls`。编译器可能展开循环，因此源码中的迭代次数与 Wasm 中的回跳次数不一定相同。

## 复用 Wasm 机器码

`--wasm-cache` 只用于 Wasm。首次编译会写入本机缓存，后续运行可复用机器码。省略这个选项或指定 `--engine interpreter` 时，运行器不读写机器码缓存。显式选择 `compiler` 时只复用机器码，`auto` 还会参考同一模块以相同参数成功运行的耗时。

```sh
kaede run ./guide.wasm --wasm-cache
kaede test --env-name portable --frozen --wasm-cache
kaede-vm --wasm-cache guide.wasm
```

每次运行仍会检查模块、导入和权限。引擎选择只在启动前发生，每次调用只执行一次应用。多线程模块始终使用编译器。

缓存位于 Windows 的 `%LOCALAPPDATA%\kaede-wasm-v1` 或 Linux 的 `$XDG_CACHE_HOME/kaede-wasm-v1`。Linux 未设置 `XDG_CACHE_HOME` 时使用 `~/.cache/kaede-wasm-v1`。这个目录与工程的 `--cache-dir` 分开。**请保持缓存私有，禁止向应用挂载缓存目录、其父目录或子目录。** 清理前先退出使用缓存的进程，移除 `kaede-wasm-v1` 后可重新生成缓存。

## 3.0.0-dev.26.kcc.2 内置编译器、JIT 和 VM 联合优化

2026-12-27，提交 `6170016` 增加共享的常量除法生成器和 Wasm 位运算支持。`9312143` 合入 `dev.26`。`d6e513d` 优化 KCC 的寄存器分配与循环布局，增加单线程 Wasm 目标文件生成。工程继续按需使用 `--kcc`，默认引擎和锁文件格式保持不变。

Windows x64 和 WSL Ubuntu x86-64 共完成 4,341,760 次原生整数结果对照，Wasm 与 Clang 完成 46,080 次对照，结果均一致。三种 VM 引擎运行示例的输出相同。详见 [KCC 的测量条件与结果](internal/kcc/README.md#性能和验证范围)。

本地开发包内置两端各自的原生工具链和 86 个当前库配方。WASI SDK 需单独提供。多线程 WASI 工程继续使用 SDK。历史配方未随包分发。

## 3.0.0-dev.26 热函数、批量调用与数组向量化

2026-12-27，提交 `0610120` 让单线程 Wasm 的混合引擎合并热点函数和外层循环，减少解释器与机器码之间的反复切换。数组变换、筛选求和和部分整数递推可使用向量指令。内置 C++ 后端新增带溢出检查的整数求和优化。默认引擎、权限、清单和锁文件格式保持不变。

Windows x64 和 WSL Ubuntu x86-64 各通过 824 项命令行检查、4 万组随机数值循环对照和 6,000 组 C++ 循环对照。两端各有 4,096 组脚本输出与 `g++` 一致。禁用 AVX2 以及同时禁用 AVX2 和 SSE4.1 后，数组与回退测试均通过。

在同一台 Intel Core i9-14900HX 上，用 `kaede-vm --engine hybrid --jit-stats` 和 `kaede run 文件.cpp --jit=builtin` 对照两个开发包。每版预热一次，再交错启动新进程各 11 轮。账本和移位异或另测 21 轮，表中采用复测结果。耗时为从进程启动到退出的中位数，单位为 ms，箭头从 `dev.25` 指向 `dev.26`。

| 任务 | Windows x64 | 加速比 | WSL Ubuntu x86-64 | 加速比 |
| --- | ---: | ---: | ---: | ---: |
| 标量循环，每次 17 轮，调用 15 万次 | 77.17 → 16.09 | 4.80× | 67.38 → 9.34 | 7.21× |
| 64 位点积，37 对元素，调用 5 万次 | 42.10 → 19.58 | 2.15× | 33.27 → 13.13 | 2.53× |
| 双数组合并，133 个元素，调用 5 万次 | 39.56 → 20.48 | 1.93× | 31.19 → 13.92 | 2.24× |
| 双数组合并，65,536 个元素，执行 650 次 | 50.41 → 33.33 | 1.51× | 42.85 → 26.59 | 1.61× |
| 词频统计，576,000 字节文本 | 550.05 → 464.59 | 1.18× | 549.20 → 471.15 | 1.17× |
| 工时汇总，15,000 行 CSV | 610.88 → 545.52 | 1.12× | 611.28 → 558.48 | 1.09× |
| C++ 累加 `i % 7`，2,000 万次 | 26.35 → 10.88 | 2.42× | 20.03 → 3.55 | 5.64× |
| 账本示例，默认输入 | 88.87 → 90.05 | 0.99× | 84.54 → 84.50 | 1.00× |
| 移位异或，3 次 | 12.53 → 13.09 | 0.96× | 6.43 → 6.54 | 0.98× |

标量循环每轮把 32 位无符号数乘以 97，加 13，再与自身右移 13 位的值做异或。工时汇总没有触发数值 JIT。账本和极短任务没有稳定提速。开发包使用主工作区的工具链配置，内置 86 个当前配方。完整发行前仍需核对 8 个历史配方的摘要。该标签只包含本轮 JIT 与虚拟机相关改动，未合入其他分支的编译器改动。

## 3.0.0-dev.25.kcc.1 项目内置编译器

2026-12-27，提交 `59b9dbc` 在 `dev.25` 的基础上增加 KCC。它支持一部分 C 和 C++ 整数函数，能写出 ELF 和 COFF 目标文件。含头文件、模板、指针或函数调用的源码仍由原生工具链处理。现有工程的默认编译器、清单和锁文件格式保持不变。

混合示例通过了 LLVM-MinGW、MSVC、Clang（MSVC ABI）、GCC/G++ 和 Zig 的 Clang 驱动验证。Windows x64 和 WSL Ubuntu x86-64 各完成 2,170,880 次结果对照，均与对应平台的原生编译结果一致。本地开发包包含原生工具链，不含离线库注册表。

## 3.0.0-dev.25 JIT 与虚拟机联合优化

2026-12-27，提交 `b16eb8d` 将热点计数保留到实例退出。单线程 Wasm 的 `hybrid` 引擎新增连续数组写回、整数向量求和和点积。内置 C++ 后端优化了常量除法、取余和计数器更新。命令行、默认引擎、权限、清单和锁文件格式不变。

Windows x64 和 WSL Ubuntu x86-64 各通过 824 项命令行检查和 4 万组随机循环对照。两端各有 4,096 组 C++ 结果与 `g++` 一致。下表在同一台 Intel Core i9-14900HX 上对照 `dev.24` 和 `dev.25`。每版预热一次，再随机交错启动新进程。表中是进程耗时中位数，单位为 ms。

| 任务 | Windows x64 | 加速比 | WSL Ubuntu x86-64 | 加速比 |
| --- | ---: | ---: | ---: | ---: |
| 双数组合并，32,752 个元素，执行 100 次 | 453.21 → 46.80 | 9.68× | 348.42 → 23.84 | 14.61× |
| 短循环，17 次迭代，调用 15 万次 | 217.85 → 110.95 | 1.96× | 231.14 → 119.60 | 1.93× |
| C++ 整数除以 31，2,000 万次 | 84.27 → 40.22 | 2.10× | 60.31 → 22.30 | 2.70× |
| 移位异或，300 万次 | 34.92 → 35.17 | 0.99× | 16.74 → 15.89 | 1.05× |

双数组合并与移位异或各测 21 轮，其余任务各测 9 轮。Wasm 使用 `--engine hybrid --jit-stats`，C++ 使用 `--jit=builtin`。移位异或没有稳定提速。未触发 JIT 的任务仍有扫描和校验开销。开发包只包含 86 个当前配方，完整发布前仍需核对 8 个历史配方的摘要。

## 3.0.0-dev.24 JIT 循环与数组读取优化

2026-12-26，提交 `3803a44` 让内置 C++ JIT 与 Wasm 混合引擎共用循环寄存器分配器。单线程 Wasm 新增连续数组求和及点积加速。默认引擎、命令行和清单格式保持兼容，短任务仍需考虑模块校验开销。

Windows x64 和 WSL Ubuntu x86-64 各通过 489 项命令行检查和 4 万组随机循环对照。两个平台的 2,048 组 C++ 计算结果均与 `g++` 逐字节一致。在同一台搭载 Intel Core i9-14900HX 的电脑上，两版各预热一次，再交错启动新进程各 9 轮，均未启用 Wasm 机器码缓存。双精度点积每个进程执行 100 次，每次处理 32,752 对元素。与 `dev.23` 相比，混合引擎在 Windows 和 WSL Ubuntu 上的进程耗时中位数分别从 173.25 ms 降到 22.33 ms、从 168.43 ms 降到 15.68 ms。

## 3.0.0-dev.23 变更记录

2026-12-26，提交 `db69179` 增加 Wasm 混合执行引擎和 `kaede-vm --jit-stats`。原有引擎、清单、锁文件和 C++ JIT 用法保持兼容。Windows x64 和 WSL Ubuntu x86-64 各通过 79 次命令行检查。对同一个执行 300 万次移位和异或的模块，混合引擎的进程耗时中位数分别为 21.78 ms 和 15.59 ms，解释器分别为 197.66 ms 和 185.69 ms。仅执行 3 次时，两端均以解释器最快。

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
