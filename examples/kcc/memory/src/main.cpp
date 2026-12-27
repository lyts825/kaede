#include <cstddef>
#include <cstdlib>
#include <span>

extern "C" int *make_sequence(int count);

static int sum_half(std::span<const int, 16> values) {
    int total = 0;
    for (std::size_t i = 0; i < values.size(); ++i) {
        total += values[i];
    }
    return total;
}

int main() {
    const int count = 32;
    int *data = make_sequence(count);
    if (!data) {
        return 1;
    }

    std::span<const int> values(data, count);
    int left = sum_half(values.first<16>());
    int right = sum_half(values.last<16>());
    std::free(data);
    return left + right == count * (count + 1) / 2 ? 0 : 2;
}
