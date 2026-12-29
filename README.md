# ![Kaede](.github/kaede.svg)

<p align="center">
  <strong>C/C++ 包管理与构建工具</strong><br>
  完整版自带编译器和常用库，支持离线构建。
</p>

<p align="center">
  下载 &nbsp;
  <a href="https://github.com/lyts825/kaede/releases/latest/download/kaede-windows-amd64.exe"><strong>Windows x64</strong></a>
  ·
  <a href="https://github.com/lyts825/kaede/releases/latest/download/kaede-linux-amd64"><strong>Linux x86-64</strong></a>
  ·
  <a href="https://github.com/lyts825/kaede/releases">所有版本</a>
</p>

## 运行第一个项目

用 [SHA256SUMS](https://github.com/lyts825/kaede/releases/latest/download/SHA256SUMS) 校验文件后，按系统改名。

- Windows 版改为 `kaede.exe`。
- Linux 版改为 `kaede`，执行 `chmod +x kaede`。

把程序放到 `PATH` 中的目录。打开终端，创建并运行一个 C++20 项目。

```sh
kaede init hello
cd hello
kaede run --offline
kaede test --frozen
```

程序输出 `Hello from hello!`，测试通过时显示 `PASS  hello-test`。创建 C 项目时，给 `init` 加上 `--c`。

## 常用命令

`kaede.toml` 声明项目依赖，`kaede.lock` 锁定版本。建议把两个文件一起提交到 Git。

| 操作 | 在 `hello` 目录中执行 |
| --- | --- |
| 添加 fmt | `kaede add fmt --offline` |
| 追溯依赖 | `kaede tree fmt --frozen` |
| 离线构建 | `kaede build --frozen` |
| 同步 IDE | `kaede sync --ide-only` |
| 打包程序 | `kaede build --release --bundle` |

`--offline` 和 `--frozen` 都禁止联网。前者可以更新锁文件，后者只读取已有的锁文件。

## 示例与文档

单个 C++ 文件可以直接运行。在仓库根目录试试[平方和示例](examples/jit-sum.cpp)，结果是 `338350`。

```sh
kaede run examples/jit-sum.cpp --jit=auto
```

[示例](examples/) · [即时编译](internal/builtinjit/README.md) · [内存检查](cmd/kcc/README.md) · [KCC 编译器](internal/kcc/README.md) · [Wasm](internal/kcc/README.md#用混合引擎运行-wasm)

<details>
<summary>从源码构建</summary>

安装 Go 1.27.4，在仓库根目录运行以下命令。Windows 下将输出文件名改为 `kaede.exe` 和 `kcc.exe`。

```sh
go build -o kaede ./cmd/kaede
go build -o kcc ./cmd/kcc
```

直接用 `go build` 构建的 Kaede 不含原生工具链。打包完整版需要 Python 3.11 或更高版本。用 `python scripts/package.py --help` 查看打包选项。

</details>

---

[MIT 许可证](LICENSE) · [1.1.0 详解与性能数据](https://github.com/lyts825/kaede/blob/146baa4a373bf1be8ed34685375985bc5731a844/README.md) · [旧版 Team](https://github.com/lyts825/kaede/tree/b4c579304d6d850a1e6b2da6ed01dea9c6498492)
