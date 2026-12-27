# C++ 脚本的 KCC JIT

在 Windows x64 或 Linux x86-64 上，从仓库根目录运行以下命令。前两条都输出 `338350`，最后一条输出 `19.5`。

```sh
kaede run examples/jit-sum.cpp --jit=auto --jit-stats
kaede run examples/jit-kcc.cpp --jit=kcc --memory-safe
kaede run examples/jit-hybrid.cpp --jit=hybrid --jit-stats
```

[平方和示例](../../examples/jit-kcc.cpp)通过可写引用累加整数。[折扣示例](../../examples/jit-hybrid.cpp)先在 KCC 函数中按美分扣减金额，再把整数结果交给原内置引擎编译的浮点函数换算成美元。

## 选择模式

| 用途 | 参数 | 编译方式 |
| --- | --- | --- |
| 自动 | `--jit=auto` | 先尝试用 KCC 编译整个输入。遇到不支持的语法时，再试原内置引擎。如果两者都无法单独编译整个输入，就按函数混合 |
| 指定 | `--jit=kcc` | 只使用 KCC，要求每个函数都在检查范围内 |
| 指定 | `--jit=builtin` | 只使用原内置数值引擎，保留 `double`、`bool`、`auto` 和 `std::sqrt` 等语法 |
| 指定 | `--jit=clang` 或 `--jit` | 使用原有的 `clang-repl`，可加载纯头文件依赖 |
| 混合 | `--jit=hybrid` | 每个函数先试 KCC，只有不支持的定义才交给原内置引擎。两种前端的结果编译成同一段机器码 |

`run` 不加 `--jit` 时仍按原生方式构建。直接运行 `kaede repl` 仍使用 Clang。自动和混合模式只在进程内选择，不会启动 Clang、加载第三方库或写入磁盘代码缓存。工程编译使用 `--kcc`，Wasm 运行时使用 `--engine`，这两项与脚本的 `--jit` 分开设置。

**要求所有函数都通过检查时，使用 `--jit=kcc`，或给 `--jit=auto`、`--jit=hybrid` 加上 `--memory-safe`。** 严格模式不会使用原内置引擎。若在折扣示例上启用严格模式，命令会在 `double dollars(int cents)` 处停止，标准输出为空。

## 查看选用的引擎

`--jit-stats` 在标准错误中写出一行 JSON。它只适用于进程内的 JIT。折扣示例的统计如下。

```json
{"mode":"hybrid","engine":"hybrid","kcc":1,"builtin":2,"fallbacks":2}
```

`mode` 是请求的模式，`engine` 是实际使用的引擎。`kcc` 和 `builtin` 按最终编译的定义计数，包括 `main`。交互会话还把连续的顶层语句算作一组。重复调用同一个函数不会增加计数。

`fallbacks` 记录最终选择中从 KCC 转给原内置引擎的次数。自动模式整份转交算一次，按函数混合时逐个计数。探测失败的候选方案不计入。编译失败时只报告错误。执行开始后，除零、溢出、超时或非零退出码都不会触发换引擎重跑。

如果脚本执行 `return 37;`，`kaede run` 按运行失败返回 `5`。加上 `--diagnostic-format=json` 后，可从诊断的 `child_exit` 字段读出脚本原来的返回值 `37`。

## 检查范围

KCC 复用[编译期借用检查](../kcc/README.md#memory-safe)。下例在修改 `amount` 时仍保留了后面要读的只读引用。KCC 会报告 `KCC_MEMORY_SAFETY`，即使脚本开头写了输出语句，也不会执行。

```cpp
int main() {
    int amount = 80;
    const int &view = amount;
    amount -= 5;
    std::cout << view;
}
```

若要打印原金额，在修改前把 `view` 的值复制到一个整数里。若要打印新金额，把创建引用的语句移到修改之后。可写借用独占所指的整数，最后一次使用后可以直接读写原变量。循环回跳、`break` 和 `continue` 都参与判断。

| 项目 | KCC 脚本的限制 |
| --- | --- |
| 入口 | 单个 C++ 源文件，以无参数的 `int main()` 结尾。只识别 `<iostream>` 和 `<cmath>`，不展开宏 |
| 类型 | `int` 和 `unsigned int` 为 32 位，`long long` 和 `unsigned long long` 为 64 位。支持 `const`、整数转换、比较、短路求值、移位和有符号整数的 `std::abs` |
| 局部变量 | 允许延迟初始化。所有可达的读取和借用都必须已有初值。局部指针和引用只能绑定到受检查的同类型整数，不能把地址作为参数或返回值传出 |
| 数组 | 固定长度为 1 至 4,096 个元素。分别检查元素的初始化、借用和边界 |
| 调用 | 先定义后调用，KCC 函数至多接收 4 个按值整数参数，不支持递归。跨前端调用宜用 `int` 或 `long long` 作为公共接口。旧引擎不能直接消费无符号返回值 |
| 运行 | 支持 `if`、`for`、`while`、`break`、`continue`、`return` 和 `std::cout`。保留有符号加减乘溢出、整数除零、除法溢出和移位量越界检查。无符号运算按位宽回绕 |
| 资源 | 单份源码或单次输入最多 1 MiB。展开后的程序最多 32,768 条指令、32,768 个值槽。可加 `--timeout 2s` 限制执行时间 |

混合模式以完整函数为边界。若同一个函数既要使用局部借用又要执行浮点运算，请把整数部分提取为独立函数。脚本 JIT 不支持堆分配、指针运算、任意宿主函数或跨函数传递借用。程序在本进程内执行，请只运行可信代码。

## 交互会话

```sh
kaede repl --jit=hybrid --jit-stats --timeout 2s
```

逐行输入以下内容。第一次查看 `n` 时得到 `42`，最后一个表达式得到 `21.5`。

```cpp
int n = 40;
{ int &r = n; r += 2; }
n
double half(double v) { return v / 2; }
half(n + 1)
```

顶层只保留已初始化的标量和函数。请把借用和数组放进函数或花括号块中。表达式末尾加分号会省略结果。`%reset` 清空会话，`%quit` 退出。每次输入单独选引擎、计时和提交状态。编译或执行失败时，上一轮的值保持不变，已经写出的内容无法撤回。

## 从检查到执行

[选择逻辑](engine.go)让两个前端读取同一份词法单元。所有函数都编译成功后才会执行。[KCC 前端](../kcc/jit.go)在控制流图中记录读写和借用，检查通过后删除标记。[指令转换](kcc.go)把别名映射到所有者的值槽，按值展开调用并重定位跳转。

两种前端共用 [x86-64 生成器](x86.go)、[寄存器循环](loop_script.go)、常量除法优化、执行时限和输出机制。借用本身不会生成宿主指针或运行时借用计数。只有满足原优化条件的循环才能使用对应的快速路径。
