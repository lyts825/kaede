int channel_limit(int channel) {
    const int limits[4] = {10, 25, 50, 100};
    if (channel < 0 || channel >= 4) {
        return -1;
    }
    return limits[channel];
}
