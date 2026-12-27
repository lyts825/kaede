#include <stdlib.h>

int *make_sequence(int count) {
    if (count <= 0 || count > 1024) {
        return NULL;
    }
    int *data = malloc(count * sizeof *data);
    if (!data) {
        return NULL;
    }
    for (int i = 0; i < count; ++i) {
        data[i] = i + 1;
    }
    return data;
}
