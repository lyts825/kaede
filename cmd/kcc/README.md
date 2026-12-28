# KCC 独立内存检查器 1.1.0

`kcc` 用于检查 C 和 C++ 源码。它和 `kaede compile --check-only` 使用同一个检查器，默认启用严格检查。单独复制 `kcc` 就能使用，无需安装编译器或运行时。检查过程不生成目标文件，也不执行输入程序。

## 从源码构建并检查示例

安装 Go 1.25 或更新版本，在仓库根目录运行对应平台的命令。第一个示例需要一起检查两个文件。C 函数分配并填充数组，C++ 入口用两个视图求和，最后释放数组。

**Windows x64**（PowerShell）

```powershell
go build -o dist/kcc.exe ./cmd/kcc
.\dist\kcc.exe --version
.\dist\kcc.exe examples/kcc/memory/src/sequence.c examples/kcc/memory/src/main.cpp
.\dist\kcc.exe examples/kcc/output.cpp --json
```

**Linux x86-64**

```sh
go build -o dist/kcc ./cmd/kcc
./dist/kcc --version
./dist/kcc examples/kcc/memory/src/sequence.c examples/kcc/memory/src/main.cpp
./dist/kcc examples/kcc/output.cpp --json
```

最后一条命令检查 `output.cpp`。函数 `double_samples` 从 `std::array` 读取 4 个值，把每个值的两倍写入新数组。函数通过 `release()` 把所有权交给调用方。调用方用范围 `for` 遍历 `std::span`，再调用 `delete[]`。通过时，JSON 中的 `memory_checked` 为 `true`。

## 检查自己的代码

把示例路径换成自己的文件。扩展名 `.c` 表示 C，`.C`、`.cc`、`.cpp`、`.cxx` 和 `.c++` 表示 C++。跨文件调用需要提供声明和对应的函数定义。单个文件最多 1 MiB，一次最多检查 1024 个文件，总计不超过 16 MiB。文件名以连字符开头时，可放在 `--` 后面。

默认按本机目标检查。交叉编译时，用 `--target` 指定目标，KCC 据此判断整数宽度和分配大小。

| 目标 | `--target` 的值 |
| --- | --- |
| Windows GNU | `x86_64-w64-windows-gnu` |
| Windows MSVC | `x86_64-pc-windows-msvc` |
| Linux GNU | `x86_64-unknown-linux-gnu` |
| WASI | `wasm32-wasip1` |

## 读取结果

退出码 `0` 表示通过，`1` 表示检查或读取失败，`2` 表示命令参数有误。`--quiet` 只在出错时显示诊断。`--json` 输出检查结果和错误代码。两个选项不能同时使用。

从 `3.0.0-dev.50` 起，帮助、状态和诊断使用英文。读取 JSON 的脚本可以用 `code` 字段判断错误类型。

- `KCC_MEMORY_SAFETY` 表示发现内存安全问题或违反借用、初始化等约束。先检查报错位置，再沿调用位置回溯实参。
- `KCC_UNSUPPORTED` 表示代码超出检查范围，或现有条件不足以证明安全。可补充长度判断、提供函数定义或拆分复杂表达式。
- `INPUT_ERROR` 表示输入文件不可读或不符合要求。

检查范围限于支持的整数类型、一维缓冲区和可见调用路径。检查器不展开自定义宏，不分析任意外部库或并发访问。检查通过后，仍需要用编译器验证语言规则。
