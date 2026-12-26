# Kaede 内置编译器 KCC

KCC 把 C 和 C++ 中的整数函数直接编译成 x86-64 或单线程 WebAssembly（Wasm）目标文件。一个源文件连同它包含的头文件称为一个翻译单元。Kaede 逐个选择编译器，最后用同一套工具链链接整个程序。

KCC 位于 Go 的 `internal/kcc` 包中。它只随 Kaede 提供，不安装全局驱动，不改系统 `PATH`，也不接管 `CC` 或 `CXX`。

## 运行混合工程

从仓库根目录运行[平方和示例](../../examples/kcc/kaede.toml)。命令中的 `kaede` 指本地开发包里的主程序。

```sh
kaede run --project examples/kcc --release --kcc --frozen -v
```

在诊断输出里找到 `KCC` 和 `native` 两行。[squares.c](../../examples/kcc/src/squares.c) 只用整数和循环，KCC 可以直接编译。[main.cpp](../../examples/kcc/src/main.cpp) 使用标准库，由原生工具链编译。程序输出如下。

```text
1 -> 1
10 -> 385
100 -> 338350
```

`build`、`run` 和 `test` 都接受 `--kcc`。去掉它即可恢复原来的构建方式。默认的 `debug` 配置需要完整调试信息，会继续使用原生编译器。使用普通 Go 开发构建时，可加 `--compiler auto` 选择可信的本机工具链。

```sh
kaede build --project examples/kcc --release --kcc --compiler auto -v
kaede run --project examples/kcc --release --kcc --compiler gcc
kaede run --project examples/kcc --release --kcc --compiler msvc
```

最后两条分别适用于装有 GCC 的 Linux 和装有 MSVC 的 Windows。工程的 `--compiler` 选择负责其余源码、归档和链接的工具链。原有绑定、工具链版本约束和锁文件规则继续生效。IDE 编译数据库仍描述原生驱动的参数，实际选择看 `-v`。

## 用混合引擎运行 Wasm

KCC 可为单线程 `wasm32-wasip1` 工程生成可重定位的 `.o` 文件。工程使用与宿主系统匹配的 WASI SDK 35 编译其余源码并链接程序。首次离线构建前，把 `KAEDE_WASI_SDK` 设为该 SDK 的归档文件路径。示例锁文件已覆盖 Windows 和 Linux 两种宿主。

```sh
kaede run --project examples/kcc --release --kcc --frozen --target wasm32-wasip1 --engine hybrid -v
kaede-vm --engine hybrid --jit-stats examples/kcc/.kaede/dist/wasm32-wasip1/release/kcc-example/kcc-example.wasm
```

第一条命令编译、链接并运行程序。用 `-v` 查看每份源码由哪个编译器处理。第二条命令直接运行同一个 Wasm 模块，用 `--jit-stats` 检查运行时是否把热点编译成机器码。两个阶段分别作出选择。

在本版的平方和示例中，两个平台都记录了 `compiled=1`、`calls=1`、`fallbacks=0`。短循环可能在达到热点阈值之前结束。把 `--engine hybrid` 改为 `--engine interpreter` 即可对照解释执行结果。

## 单独生成目标文件

`kaede compile` 一次处理一个源文件，生成对象后停止。它不运行生成的代码。下面三条命令可在同一台机器上执行，分别生成 Linux、Windows 和 Wasm 对象，无需安装对应的汇编器或交叉编译器。

```sh
kaede compile -c examples/kcc/src/squares.c -o .kaede/squares.o --target x86_64-unknown-linux-gnu --backend builtin
kaede compile /c examples/kcc/src/squares.c /Fo.kaede/squares.obj --target x86_64-pc-windows-msvc --backend builtin
kaede compile -c examples/kcc/src/squares.c -o .kaede/squares-wasi.o --target wasm32-wasip1 --backend builtin
```

在 Linux 上可以直接用 G++ 编译示例入口并链接第一条命令的产物。

```sh
g++ -std=c++20 examples/kcc/src/main.cpp .kaede/squares.o -o .kaede/squares
./.kaede/squares
```

| 单文件选项 | 行为 |
| --- | --- |
| `--backend auto` 或省略 | 先尝试 KCC。如果源码或选项超出支持范围，原生驱动从头编译同一文件 |
| `--backend builtin` | 只用 KCC。超出范围时报告 `KCC_UNSUPPORTED`，语法诊断带行号和列号 |
| `--backend native` | 直接用原生工具链，便于和 KCC 对照 |
| `--compiler gcc` 等 | 单文件模式下直接指定原生工具链，不能与 `--backend builtin` 同用 |
| `--json` | 输出源文件、实际目标、后端、编译器和目标文件路径。发生回退时另有 `fallback_reason` |

单文件模式只编译显式提供的源文件和参数。它不解析依赖图，不自动给文件附加工程头文件和宏。要重放工程配置，请使用 `build`。原生编译优先用指定工具链或工程绑定。缺少这两项时使用随包工具链。没有内置工具链的开发构建会自检本机候选。

在 Windows 上，单文件原生编译会暂存源码目录和显式包含目录。默认跳过源码旁的 `.qa`、`.bootstrap` 和 `dist`。若头文件位于其他目录，请用 `-I` 指定。

未指定 `--target` 时，KCC 以宿主原生目标为准。Windows 默认使用 GNU 目标，本机原生驱动也可能选到 MSVC。需要固定应用二进制接口（ABI）时，请给全部输入指定相同目标。省略 `-o` 时在当前目录使用源文件主名，Linux 和 Wasm 目标加 `.o`，Windows 目标加 `.obj`。已有文件只允许替换普通的 `.o` 或 `.obj` 文件。

### 常用参数

| 用途 | GCC 和 Clang 写法 | MSVC 写法 |
| --- | --- | --- |
| 只编译、指定对象路径 | `-c -o unit.o` | `/c /Founit.obj` |
| 指定语言 | `-x c`、`-x c++` | `/TC`、`/TP` |
| 选择语言标准 | `-std=c17`、`-std=c++20` | `/std:c17`、`/std:c++20` |
| 搜索头文件、定义宏 | `-Iinclude -DNAME=1` | `/Iinclude /DNAME=1` |
| 优化级别 | `-O0`、`-O1`、`-O2`、`-O3`、`-Os`、`-Og`、`-Oz` | `/Od`、`/O1`、`/O2` |
| 调试信息、警告和警告升级 | `-g`、`-Wall`、`-Wextra`、`-Werror` | `/Z7`、`/W3`、`/W4`、`/WX` |

默认语言标准是 C17 或 C++20。`.c` 表示 C，`.C`、`.cc`、`.cpp`、`.cxx` 和 `.c++` 表示 C++。参数写法不决定目标系统。Kaede 把两套参数转成工程已有的编译设置，不同驱动对优化、诊断和最新语言标准的解释可能不同。未映射的开关会报错。

单文件模式下，预处理选项、调试信息、显式警告策略和非零优化级别都需要原生驱动。工程模式下，`--release --kcc` 启用 KCC 的寄存器分配和循环优化，不能据此推断它执行了 GCC 的 `-O2` 优化。

## 编译过程

1. [词法分析](lex.go) 识别标识符、整数、注释和运算符。遇到预处理指令、反斜杠续行或单独的回车符时，交给原生驱动处理。
2. [语句解析](parse.go) 和[表达式解析](expression.go) 检查作用域、初始化和整数转换，生成[带类型的中间指令](ir.go)。条件运算和短路逻辑用跳转实现，未选中的分支不会求值。
3. x86-64 后端在同一基本块内[复用临时栈槽](slots.go)，[分配寄存器](x86_plan.go)时优先保留频繁读取、跨分支使用的整数值。比较结果若只用于下一条跳转指令，就直接根据标志位跳转。简单计数循环只在入口检查一次是否需要执行，随后在循环末尾判断是否继续。
4. [原生机器码生成器](x86.go) 按目标选择传参寄存器，回填跳转位移。[对象写入器](object.go) 按源码顺序写入函数和符号表。Windows 对象还包含栈展开记录和重定位。
5. [Wasm 后端](wasm.go) 把连续的单次使用表达式放到操作数栈上。[控制流转换](wasm_control.go) 用块和循环表示跳转。对可识别的计数循环，先判断是否进入，再在末尾执行条件回跳，便于混合引擎识别。无法安全转换的文件交给 WASI SDK。
6. [工程构建器](../build/kcc.go) 复用已有调度器、缓存和链接器。KCC 的缓存键含独立版本标识。缓存层会核对源文件摘要，确保写入的对象对应编译时读取的字节。

### 共享整数优化

KCC 原生后端、`--jit=builtin` 的 C++ 脚本和 Wasm 混合引擎复用[常量除法生成器](../x86div/division.go)。对 32 位和 64 位整数，生成器按除数选用移位、掩码或乘法取高位。有符号商向零截断。除数为零或者有符号除数为 `-1` 时保留原执行路径。KCC 和脚本还可识别由整数字面量初始化的局部 `const` 除数。运行时才确定的值不能当成常量。

Wasm 混合引擎还能处理前导零计数、尾随零计数、置位计数和短整数符号扩展。缺少 BMI1 时，尾随零计数使用位扫描指令。缺少 POPCNT 时，含置位计数的循环交回解释器。在关闭 SSE4.1 的测试中，混合引擎仍能运行示例，整模块 `compiler` 引擎报告 `TARGET_UNSUPPORTED`。

`--jit=builtin` 用于直接执行 C++ 脚本。工程使用 `--kcc` 生成对象，运行 Wasm 时可另加 `--engine hybrid`。脚本的溢出检查、Wasm 的整数回绕规则和原生 C/C++ 的语言规则分别保留。

### 目标和链接边界

| 目标 | 格式与整数参数 | 已验证的组合 |
| --- | --- | --- |
| `x86_64-unknown-linux-gnu` | [ELF](elf.go)，依次用 RDI、RSI、RDX 和 RCX | GCC/G++、Zig 的 Clang 驱动 |
| `x86_64-w64-windows-gnu` | [COFF](coff.go)，依次用 RCX、RDX、R8 和 R9 | LLVM-MinGW |
| `x86_64-pc-windows-msvc` | COFF，使用相同的 Windows x64 传参规则 | MSVC 和使用 MSVC ABI 的 Clang |
| `wasm32-wasip1` | Wasm 可重定位对象，参数和返回值使用 `i32` 或 `i64` | WASI SDK 35，Kaede VM 的三种执行引擎 |

跨编译器调用通过 C 链接的整数函数完成。调用方须使用相同的声明。C++ 入口用 `extern "C"` 声明这些函数。模板实例、异常、标准库对象和 C++ 修饰名由同一套原生工具链处理。

Windows 工程的 `main` 由原生工具链编译，以便初始化运行库。单独生成含 `main` 的 COFF 文件时，KCC 不指定默认运行库。直接交给 MSVC 链接器可能缺少启动符号。构建可执行程序时，建议用工程模式。

### 自研核心支持范围

- 函数可以有 0 至 4 个具名整数参数。支持 C 的外部函数、C++ 的 `extern "C"` 函数和无参数的 `int main()`。每个源文件可定义多个函数。
- 整数类型包括 32 位的 `int`、`unsigned int` 和 64 位的 `long long`、`unsigned long long`。局部变量声明时必须初始化，支持 `const`。
- 支持算术、比较、移位、位运算、短路逻辑和条件表达式。控制流包括 `if`、`else`、`for`、`while`、`break`、`continue` 和 `return`。赋值和自增减只用于独立语句或 `for` 子句。
- 每个源文件最多 1 MiB、131,072 个词法单元、256 个函数和 32,768 条中间指令。解析嵌套最多 128 层，x86-64 函数复用后最多 480 个栈槽。Wasm 函数的参数与局部变量合计最多 4,096 个，控制块最多嵌套 512 层。Wasm 的 `main` 交给 WASI SDK 处理。

指针、数组、函数调用、模板、浮点数和头文件由原生工具链处理。单个翻译单元只要有一处超出范围，Kaede 就会把整个文件交给原生编译器。工程里的第三方依赖、生成源码、模块、预编译头、动态库、多线程 WASI 和需要运行时检测或链接时优化的目标沿用原构建路径。

**只对语言规则有定义的输入比较结果。** KCC 的原生对象没有脚本 JIT 的溢出检查或执行时限。应避免除零、有符号溢出和非法移位。MSVC 目标的 C 源码中，介于 2,147,483,648 和 4,294,967,295 之间的无后缀十进制整数可能有不同的类型。可用 `LL` 或 `U` 后缀明确类型，或交给原生编译器。

文件读取、代码生成、缓存校验和输出写入出错时，Kaede 会停止构建。单文件模式只在编译成功后发布目标文件。

## 性能和验证范围

本轮在同一台机器上对照新旧本地开发包。下表为中位耗时，单位为 ms。原生用例的基线是 `3.0.0-dev.25.kcc.1`，脚本和虚拟机的基线是 `3.0.0-dev.26`。每格依次列出旧版和 `3.0.0-dev.26.kcc.2` 的结果。

| 用例 | Windows x64 | WSL Ubuntu x86-64 |
| --- | ---: | ---: |
| KCC 平方和，1,000 万次 | 11.419 → 2.124 | 12.368 → 2.010 |
| KCC 乘加与异或递推，1,000 万次 | 17.166 → 9.966 | 17.985 → 10.052 |
| KCC 含条件分支的循环，1,000 万次 | 16.418 → 14.561 | 17.180 → 16.457 |
| KCC 有符号 64 位除法和取余，1,000 万次 | 43.195 → 13.016 | 41.794 → 12.568 |
| C++ 脚本除以 `7LL`，12,000,001 次 | 48.806 → 33.134 | 44.052 → 27.526 |
| C++ 脚本对 `97LL` 取余，12,000,001 次 | 59.829 → 41.483 | 53.242 → 35.031 |
| C++ 脚本乘加对照，12,000,001 次 | 24.918 → 24.830 | 19.585 → 19.631 |
| Wasm 混合引擎，无符号 32 位除以 7 并取余，500,003 次 | 38.160 → 9.758 | 36.425 → 2.873 |
| Wasm 混合引擎，`i64.popcnt`，500,003 次 | 38.501 → 9.229 | 30.592 → 2.268 |
| Wasm 混合引擎，无符号 64 位除以 16 并取余，500,003 次 | 9.664 → 9.007 | 2.730 → 2.659 |

原生基准在同一进程内交错运行 12 轮，核对每轮结果，计时不含编译、链接和进程启动。七个函数的机器码合计从 2,025 字节降至 937 字节。脚本与 VM 基准包含进程启动和运行时编译，Windows 交错运行 9 轮，WSL 在 Linux 本地文件系统交错运行 11 轮。不同平台的启动成本不同，宜在同一列内比较。

原生条件分支在 Linux 上的差异约为 4%，脚本乘加基本持平。Wasm 提升主要来自旧版需要解释执行、新版能编译的循环。原先已能编译的 2 的幂除法变化较小。这些测量仅代表表中的输入和执行条件。

## 接口参考

参数对照可查 [GCC 编译阶段选项](https://gcc.gnu.org/onlinedocs/gcc/Overall-Options.html)、[Clang 驱动说明](https://clang.llvm.org/docs/CommandGuide/clang.html) 和 [MSVC 对象输出选项](https://learn.microsoft.com/en-us/cpp/build/reference/fo-object-file-name?view=msvc-170)。

调用约定与对象布局参考 [x86-64 System V ABI](https://gitlab.com/x86-psABIs/x86-64-ABI)、[Windows x64 调用约定](https://learn.microsoft.com/en-us/cpp/build/x64-calling-convention?view=msvc-170) 和 [PE/COFF 规范](https://learn.microsoft.com/en-us/windows/win32/debug/pe-format)。
