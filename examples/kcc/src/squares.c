unsigned long long sum_of_squares(unsigned int n) {
    unsigned long long total = 0;
    for (unsigned long long i = 1; i <= n; ++i) {
        total += i * i;
    }
    return total;
}
