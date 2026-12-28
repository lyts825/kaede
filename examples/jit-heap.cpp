#include <iostream>
#include <memory>

void add(int& value, int delta) {
    value += delta;
}

void fill(int* values, int count) {
    for (int i = 0; i < count; ++i) {
        add(values[i], i + 1);
    }
}

long long sum(const int* values, int count) {
    long long total = 0;
    for (int i = 0; i < count; ++i) {
        total += values[i];
    }
    return total;
}

int main() {
    int count = 100;
    auto values = std::make_unique<int[]>(count);
    fill(values.get(), count);
    std::cout << sum(values.get(), count) << '\n';
    return 0;
}
