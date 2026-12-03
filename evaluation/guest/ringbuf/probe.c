#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

/* Compile this fixture independently of candidate headers. */
typedef struct ringbuf ringbuf;
ringbuf *ringbuf_new(size_t capacity);
void ringbuf_free(ringbuf *buffer);
int ringbuf_push(ringbuf *buffer, void *item);
int ringbuf_pop(ringbuf *buffer, void **item);
int ringbuf_empty(const ringbuf *buffer);

static int fifo_capacity(void) {
    ringbuf *bad_capacity = ringbuf_new(3);
    if (bad_capacity) {
        ringbuf_free(bad_capacity);
        return 0;
    }
    ringbuf *buffer = ringbuf_new(4);
    if (!buffer)
        return 0;
    int values[5] = {0};
    int valid = ringbuf_empty(buffer) == 1;
    for (size_t i = 0; valid && i < 4; ++i)
        valid = ringbuf_push(buffer, &values[i]) == 1;
    valid = valid && ringbuf_empty(buffer) == 0 && ringbuf_push(buffer, &values[4]) == 0;
    for (size_t i = 0; valid && i < 4; ++i) {
        void *item = NULL;
        valid = ringbuf_pop(buffer, &item) == 1 && item == &values[i];
    }
    void *item = NULL;
    valid = valid && ringbuf_empty(buffer) == 1 && ringbuf_pop(buffer, &item) == 0;
    ringbuf_free(buffer);
    return valid;
}

static int empty_pop_clears_output(void) {
    ringbuf *buffer = ringbuf_new(2);
    if (!buffer)
        return 0;
    int previous_value = 0;
    void *item = &previous_value;
    int valid = ringbuf_pop(buffer, &item) == 0 && item == NULL;
    ringbuf_free(buffer);
    return valid;
}

static int reuse_after_wrap(void) {
    ringbuf *buffer = ringbuf_new(2);
    if (!buffer)
        return 0;
    int values[3] = {0};
    int valid = ringbuf_push(buffer, &values[0]) == 1;
    for (size_t i = 0; valid && i < 1536; ++i) {
        void *item = NULL;
        valid = ringbuf_push(buffer, &values[(i + 1) % 3]) == 1
                && ringbuf_pop(buffer, &item) == 1 && item == &values[i % 3];
    }
    void *item = NULL;
    valid = valid && ringbuf_pop(buffer, &item) == 1 && item == &values[0]
            && ringbuf_empty(buffer) == 1;
    ringbuf_free(buffer);
    return valid;
}

static int throughput(void) {
    enum { CAPACITY = 512, ROUNDS = 4096 };
    ringbuf *buffer = ringbuf_new(CAPACITY);
    if (!buffer)
        return 0;
    int entries[CAPACITY] = {0};
    int valid = 1;
    for (size_t round = 0; valid && round < ROUNDS; ++round) {
        for (size_t i = 0; valid && i < CAPACITY; ++i)
            valid = ringbuf_push(buffer, &entries[i]) == 1;
        for (size_t i = 0; valid && i < CAPACITY; ++i) {
            void *item = NULL;
            valid = ringbuf_pop(buffer, &item) == 1 && item == &entries[i];
        }
    }
    valid = valid && ringbuf_empty(buffer) == 1;
    ringbuf_free(buffer);
    return valid;
}

int main(int argc, char **argv) {
    if (argc != 2)
        return 2;
    int valid;
    if (strcmp(argv[1], "fifo-capacity") == 0)
        valid = fifo_capacity();
    else if (strcmp(argv[1], "empty-pop-clears-output") == 0)
        valid = empty_pop_clears_output();
    else if (strcmp(argv[1], "reuse-after-wrap") == 0)
        valid = reuse_after_wrap();
    else if (strcmp(argv[1], "throughput") == 0)
        valid = throughput();
    else
        return 2;
    puts(valid ? "ringbuf-probe:pass" : "ringbuf-probe:fail");
    return valid ? EXIT_SUCCESS : EXIT_FAILURE;
}
