// 对前 100 个正整数的平方求和。可用原生编译、Clang JIT 或 --jit=builtin 运行。
// Sum the first 100 squares using native compilation, Clang JIT or --jit=builtin.
#include <iostream>

long long square(long long x) {
    return x * x;
}

int main() {
    long long sum = 0;
    for (int i = 1; i <= 100; ++i) {
        sum += square(i);
    }
    std::cout << sum << '\n';
    return 0;
}
