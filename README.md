# KCC 源码检查器

KCC 在编译前检查 C 和 C++ 源码中的初始化、借用、释放和数组边界。联合传入多个文件时，它会检查跨文件调用。本分支提供 KCC `1.1.0`，源码来自 Kaede 最终开发快照 `3.0.0-dev.50`。运行 `kcc` 只分析源码，无需 C/C++ 工具链。

## 从源码构建

安装 Go 1.25 或更新版本。在仓库根目录构建。所需 Go 包均来自标准库。

Linux x86-64

```sh
go build -o kcc ./cmd/kcc
./kcc --version
./kcc examples/kcc/output.cpp --json
```

Windows x64（PowerShell）

```powershell
go build -o kcc.exe ./cmd/kcc
.\kcc.exe --version
.\kcc.exe examples/kcc/output.cpp --json
```

## 检查跨文件调用

将分配数组的 C 函数和调用它的 C++ 文件一起传给检查器。C 函数填充数组，C++ 调用方遍历数组后释放内存。

```sh
./kcc examples/kcc/memory/src/sequence.c examples/kcc/memory/src/main.cpp
```

Windows PowerShell 使用 `.\kcc.exe`。换成自己的文件时，跨文件调用需要提供被调用函数的定义。单个文件最多 1 MiB，一次最多 1,024 个文件，合计最多 16 MiB。

默认使用本机目标。用 `--target` 指定其他目标，例如 `--target wasm32-wasip1`。

| 目标 | `--target` 的值 |
| --- | --- |
| Windows GNU | `x86_64-w64-windows-gnu` |
| Windows MSVC | `x86_64-pc-windows-msvc` |
| Linux GNU | `x86_64-unknown-linux-gnu` |
| WASI | `wasm32-wasip1` |

## 读取结果

退出码 `0` 表示通过，`1` 表示检查或读文件失败，`2` 表示命令参数有误。`--quiet` 只显示错误。`--json` 输出结构化结果，这两个选项各自使用。

| JSON 错误码 | 含义 |
| --- | --- |
| `KCC_MEMORY_SAFETY` | 发现越界、未初始化读取或违反借用、释放等约束 |
| `KCC_UNSUPPORTED` | 源码超出支持范围，或检查器缺少证明所需的信息 |
| `INPUT_ERROR` | 文件无法读取或不符合输入要求 |

KCC 适用于受支持的整数类型、一维缓冲区和可见调用路径。检查通过后，仍需用 C/C++ 编译器验证语言规则和生成程序。

源码使用 [MIT 许可证](LICENSE)。
