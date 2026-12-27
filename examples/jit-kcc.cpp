// kaede run examples/jit-kcc.cpp --jit=kcc --memory-safe
#include <iostream>

long long sum_squares(int limit) {
    long long total = 0;
    long long &sum = total;
    for (int i = 1; i <= limit; ++i) {
        sum += i * 1LL * i;
    }
    // The writable borrow ends at its last use in the loop.
    return total;
}

int main() {
    std::cout << sum_squares(100) << '\n';
    return 0;
}
