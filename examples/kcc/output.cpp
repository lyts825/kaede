#include <array>
#include <cstddef>
#include <memory>
#include <span>

static void double_samples(const std::array<int, 4>& samples, int*& output) {
    auto buffer = std::make_unique_for_overwrite<int[]>(samples.size());
    for (std::size_t i = 0; i < samples.size(); ++i) {
        buffer[i] = samples[i] * 2;
    }
    output = buffer.release();
}

int main() {
    std::array<int, 4> samples{2, 3, 5, 7};
    int* data = nullptr;
    double_samples(samples, data);

    std::span<const int, 4> values(data, samples.size());
    int total = 0;
    for (int value : values) {
        total += value;
    }
    delete[] data;
    return total == 34 ? 0 : 1;
}
