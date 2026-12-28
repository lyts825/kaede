#include <array>
#include <iostream>

extern "C" unsigned long long sum_of_squares(unsigned int n);

int main() {
    for (auto n : std::array{1u, 10u, 100u}) {
        std::cout << n << " -> " << sum_of_squares(n) << '\n';
    }
}
