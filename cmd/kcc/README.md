# KCC 编译期内存检查器 3.0.0-dev.43

KCC 联合检查给定的 C 和 C++ 源文件，检查堆对象的所有权、数组边界、初始化状态和跨函数借用。独立包只做静态分析，不执行程序，不生成目标文件。使用时无需安装编译器或 JIT。

## 试用

在交付目录中选择与本机相符的命令。混合示例由 C 函数分配并倒序填满数组，C++ 入口用两个定长视图求和，最后释放内存。两个文件需要一起检查。

Windows x64，使用 PowerShell

```powershell
.\windows-amd64\kcc.exe --version
.\windows-amd64\kcc.exe examples/kcc/memory/src/sequence.c examples/kcc/memory/src/main.cpp
.\windows-amd64\kcc.exe examples/kcc/output.cpp --json
```

Linux x86-64

```sh
./linux-amd64/kcc --version
./linux-amd64/kcc examples/kcc/memory/src/sequence.c examples/kcc/memory/src/main.cpp
./linux-amd64/kcc examples/kcc/output.cpp --json
```

第三条命令检查 C++ 输出参数示例。`double_samples` 通过 `int*&` 把堆数组交给调用方。调用方通过 `std::span` 遍历四个元素，再用 `delete[]` 释放数组。通过时，JSON 中的 `memory_checked` 为 `true`。

## 检查自己的代码

把示例路径换成自己的文件。`.c` 使用 C，`.C`、`.cc`、`.cpp`、`.cxx` 和 `.c++` 使用 C++。跨文件调用需要同时提供声明和可见的函数定义。每个文件最多 1 MiB，合计最多 1,024 个文件、16 MiB。

默认按本机目标检查。交叉编译时用 `--target` 指定目标，KCC 据此判断整数宽度和分配大小。

| 目标 | `--target` 的值 |
| --- | --- |
| Windows GNU | `x86_64-w64-windows-gnu` |
| Windows MSVC | `x86_64-pc-windows-msvc` |
| Linux GNU | `x86_64-unknown-linux-gnu` |
| WASI | `wasm32-wasip1` |

退出码 `0` 表示检查通过，`1` 表示检查或读取失败，`2` 表示命令参数错误。`--quiet` 只在出错时输出诊断。`--json` 输出检查结果和错误代码。这两个选项不能同时使用。

- `KCC_MEMORY_SAFETY` 表示发现内存安全问题或违反了借用、初始化等约束。先检查报错位置，再按调用位置回溯实参。
- `KCC_UNSUPPORTED` 表示当前写法超出分析范围，或现有条件不足以证明安全。可补充长度检查、提供被调函数定义或拆分复杂表达式。
- `INPUT_ERROR` 表示输入文件不可读或不符合输入要求。

检查范围限于受支持的整数、一维缓冲区和可见调用路径。检查器不展开自定义宏，不分析任意外部库、并发访问或完整的 C/C++ 语义。通过检查仍需编译器验证语言规则，也无法获得 Rust 安全代码的全部保证。
