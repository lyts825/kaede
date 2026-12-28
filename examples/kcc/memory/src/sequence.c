#include <stdlib.h>

static void fill_sequence(int *values, int count) {
    int i = count;
    while (i > 0) {
        --i;
        values[i] = i + 1;
    }
}

int *make_sequence(int count) {
    if (count <= 0 || count > 1024) {
        return NULL;
    }
    int *values = malloc(count * sizeof *values);
    if (!values) {
        return NULL;
    }
    fill_sequence(values, count);
    return values;
}
