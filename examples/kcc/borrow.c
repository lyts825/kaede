int apply_discount(int price, int discount) {
    const int *current = &price;
    if (discount < 0 || discount > *current) {
        return -1;
    }

    int *remaining = &price;
    *remaining -= discount;
    return price;
}
