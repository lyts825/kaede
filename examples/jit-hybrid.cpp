// kaede run examples/jit-hybrid.cpp --jit=hybrid --jit-stats
#include <iostream>

// KCC checks both array accesses and the writable reference.
int net_cents(int price, int discount) {
    int amounts[2] = {price, discount};
    int &net = amounts[0];
    if (net >= amounts[1]) {
        net -= amounts[1];
    } else {
        net = 0;
    }
    return net;
}

// The original built-in JIT handles floating-point arithmetic and main.
double dollars(int cents) {
    return cents / 100.0;
}

int main() {
    std::cout << dollars(net_cents(2500, 550)) << '\n';
    return 0;
}
