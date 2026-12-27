#include <cstddef>
#include <cstdlib>
#include <span>

extern "C" int *make_sequence(int count);

static int sum(std::span<const int> values) {
    int total = 0;
    for (std::size_t i = 0; i < values.size(); ++i) {
        total += values[i];
    }
    return total;
}

int main() {
    const int count = 6;
    int *data = make_sequence(count);
    if (!data) {
        return 1;
    }

    std::span<const int> values(data, count);
    int left = sum(values.first(3));
    int right = sum(values.subspan(3));
    std::free(data);
    return left + right == 21 ? 0 : 2;
}
