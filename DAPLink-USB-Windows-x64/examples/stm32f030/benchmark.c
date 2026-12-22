#include <stddef.h>
#include <stdint.h>

#define FLASH_BASE 0x08000000u
#define MAILBOX_BASE 0x20000000u
#define MAILBOX_MAGIC 0x44415042u

extern uint32_t _stack_top;
void Reset_Handler(void);

static void Default_Handler(void)
{
    for (;;) {
    }
}

__attribute__((section(".vectors"), used))
const uintptr_t vectors[48] = {
    [0] = (uintptr_t)&_stack_top,
    [1] = (uintptr_t)Reset_Handler,
    [2 ... 47] = (uintptr_t)Default_Handler,
};

struct mailbox {
    uint32_t magic;
    uint32_t crc32;
    uint32_t heartbeat;
};

static uint32_t crc32_flash(void)
{
    const volatile uint8_t *image = (const volatile uint8_t *)FLASH_BASE;
    uint32_t crc = UINT32_MAX;

    for (size_t offset = 0; offset < BENCH_IMAGE_SIZE; ++offset) {
        crc ^= image[offset];
        for (unsigned bit = 0; bit < 8; ++bit) {
            uint32_t mask = 0u - (crc & 1u);
            crc = (crc >> 1) ^ (0xedb88320u & mask);
        }
    }
    return ~crc;
}

void Reset_Handler(void)
{
    volatile struct mailbox *const result = (volatile struct mailbox *)MAILBOX_BASE;
    __asm__ volatile ("cpsid i" ::: "memory");

    result->magic = 0;
    result->heartbeat = 0;
    result->crc32 = crc32_flash();
    result->magic = MAILBOX_MAGIC;
    for (;;) {
        ++result->heartbeat;
    }
}
