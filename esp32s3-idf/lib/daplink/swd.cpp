#include "swd.h"

#include <cstring>

#include "board_config.h"
#include "driver/gpio.h"
#include "hal/gpio_ll.h"
#include "soc/gpio_reg.h"
#include "soc/gpio_struct.h"
#include "soc/soc.h"
#include "esp_log.h"
#include "esp_rom_sys.h"
#include "esp_cpu.h"
#include "freertos/FreeRTOS.h"
#include "freertos/semphr.h"
#include "freertos/task.h"

#include "esp_attr.h"

namespace {

const char *kTag = "swd";
constexpr uint8_t kAckOk = 0x1;
constexpr uint8_t kAckWait = 0x2;
constexpr uint8_t kAckFault = 0x4;
constexpr uint32_t kDefaultClockHz = 1000000;

// Precomputed bitmasks for direct register access (all pins < 32)
static_assert(static_cast<int>(board_config::kSwclkPin) < 32, "SWCLK pin must be < 32");
static_assert(static_cast<int>(board_config::kSwdOutputPin) < 32, "SWD OUT pin must be < 32");
static_assert(static_cast<int>(board_config::kSwdInputPin) < 32, "SWD IN pin must be < 32");
static_assert(static_cast<int>(board_config::kSwdDirPin) < 32, "SWD DIR pin must be < 32");

constexpr uint32_t kSwclkMask = (1UL << static_cast<uint32_t>(board_config::kSwclkPin));
constexpr uint32_t kSwdOutMask = (1UL << static_cast<uint32_t>(board_config::kSwdOutputPin));
constexpr uint32_t kSwdDirMask = (1UL << static_cast<uint32_t>(board_config::kSwdDirPin));
constexpr uint32_t kSwdInShift = static_cast<uint32_t>(board_config::kSwdInputPin);

uint32_t g_clock_hz = kDefaultClockHz;
uint32_t g_half_period_us = 0;
uint32_t g_delay_cycles = 0;  // Sub-microsecond delay in CPU cycles
bool g_connected = false;
uint32_t turnaround = 1;  // SWD turnaround period in clock cycles
bool g_data_phase = false; // Generate data phase on FAULT/WAIT
uint32_t g_idle_cycles = 8; // Idle cycles after each transfer
uint16_t g_wait_retry = 100; // WAIT retry count
SemaphoreHandle_t g_swd_mutex = nullptr;
const std::atomic<uint32_t> *g_abort_generation = nullptr;
uint32_t g_initial_generation = 0;

IRAM_ATTR static inline void delay_half_period()
{
    if (g_half_period_us > 0) {
        esp_rom_delay_us(g_half_period_us);
    } else if (g_delay_cycles > 0) {
        // Sub-microsecond delay using CPU cycle counter
        uint32_t start = esp_cpu_get_cycle_count();
        while ((esp_cpu_get_cycle_count() - start) < g_delay_cycles) {}
    }
}

// Direct register GPIO access — bypasses gpio_set_level() overhead
inline void set_swclk(int level)
{
    if (level) {
        GPIO.out_w1ts = kSwclkMask;
    } else {
        GPIO.out_w1tc = kSwclkMask;
    }
}

inline void set_swd_out(int level)
{
    if (level) {
        GPIO.out_w1ts = kSwdOutMask;
    } else {
        GPIO.out_w1tc = kSwdOutMask;
    }
}

// GPIO writes are posted over the peripheral bus. While Wi-Fi/DMA traffic holds that bus,
// queued writes can drain back to back and squeeze SWCLK pulses. Reading a GPIO register
// waits for the write to land, so the following delay really is the pulse width.
IRAM_ATTR static inline void gpio_sync()
{
    (void)REG_READ(GPIO_OUT_REG);
}

// Fast tristate + SN74LVC1T45 (U5) direction control for SWDIO.
// Host->Target (A->B): switch U5 DIR HIGH first (wait ~25ns across R19=1k RC so U5 Port A
// releases), then enable ESP32 GPIO6 output driver.
IRAM_ATTR inline void swd_out_enable()
{
    GPIO.out_w1ts = kSwdDirMask;
    gpio_sync();
    asm volatile("nop; nop; nop; nop;");
    GPIO.enable_w1ts = kSwdOutMask;
}

// Target->Host (B->A): tristate ESP32 GPIO6 output driver first, then switch U5 DIR LOW
// so U5 Port A drives GPIO5 (SWD_IN) without contention.
IRAM_ATTR inline void swd_out_disable()
{
    GPIO.enable_w1tc = kSwdOutMask;
    GPIO.out_w1tc = kSwdDirMask;
}

inline int get_swd_in()
{
    return (GPIO.in >> kSwdInShift) & 0x1U;
}

// Majority of three samples rides through short glitches coupled in while Wi-Fi transmits.
IRAM_ATTR static inline uint32_t sample_swdio()
{
    const uint32_t a = REG_READ(GPIO_IN_REG);
    const uint32_t b = REG_READ(GPIO_IN_REG);
    const uint32_t c = REG_READ(GPIO_IN_REG);
    return (((a & b) | (a & c) | (b & c)) >> kSwdInShift) & 1U;
}

IRAM_ATTR void clock_cycle()
{
    GPIO.out_w1tc = kSwclkMask;
    gpio_sync();
    delay_half_period();
    GPIO.out_w1ts = kSwclkMask;
    gpio_sync();
    delay_half_period();
}

IRAM_ATTR void write_bits(uint64_t value, size_t bit_count)
{
    for (size_t bit = 0; bit < bit_count; ++bit) {
        // Set data while clock is still high (setup time)
        if ((value >> bit) & 0x1U) {
            GPIO.out_w1ts = kSwdOutMask;
        } else {
            GPIO.out_w1tc = kSwdOutMask;
        }
        GPIO.out_w1tc = kSwclkMask;  // CLK LOW
        gpio_sync();
        delay_half_period();
        GPIO.out_w1ts = kSwclkMask;  // CLK HIGH — target samples here
        gpio_sync();
        delay_half_period();
    }
}

IRAM_ATTR uint32_t read_bits(size_t bit_count)
{
    uint32_t value = 0;
    for (size_t bit = 0; bit < bit_count; ++bit) {
        GPIO.out_w1tc = kSwclkMask;  // CLK LOW — target drives data
        gpio_sync();
        delay_half_period();
        value |= (sample_swdio() << bit);
        GPIO.out_w1ts = kSwclkMask;  // CLK HIGH
        gpio_sync();
        delay_half_period();
    }
    return value;
}

IRAM_ATTR uint8_t parity32(uint32_t value)
{
    value ^= value >> 16;
    value ^= value >> 8;
    value ^= value >> 4;
    value ^= value >> 2;
    value ^= value >> 1;
    return value & 0x1U;
}

uint8_t make_request(bool ap, bool read, uint8_t addr)
{
    const uint8_t a2 = (addr >> 2) & 0x1U;
    const uint8_t a3 = (addr >> 3) & 0x1U;
    const uint8_t parity = (ap ^ read ^ a2 ^ a3) & 0x1U;
    return static_cast<uint8_t>(
        (1U << 0) |
        ((ap ? 1U : 0U) << 1) |
        ((read ? 1U : 0U) << 2) |
        (a2 << 3) |
        (a3 << 4) |
        (parity << 5) |
        (0U << 6) |
        (1U << 7));
}

uint32_t g_select = 0;
bool g_select_valid = false;
// The last acknowledged transfer was an AP write; if the link breaks now, that write
// may have been received shifted (the target can sample one extra edge).
bool g_last_was_ap_write = false;
// The last write the target acknowledged was that AP write.
bool g_ap_write_latest = false;
// An AP read result is still in the DP and has not reached the host.
bool g_posted = false;
uint32_t g_csw = 0;
uint32_t g_tar = 0;
bool g_csw_valid = false;
bool g_tar_valid = false;
constexpr uint32_t kDhcsr = 0xE000EDF0U;
constexpr uint32_t kDcrdr = 0xE000EDF8U;  // core register value

// The last AP access, kept so it can be redone if the link breaks right after it.
struct ApAccess {
    uint8_t reg;      // APBANKSEL | A[3:2]
    bool repeatable;  // redoing it has no further effect
    bool tar_valid;
    uint32_t tar;     // TAR before the access
    uint32_t value;   // data written
} g_last_ap{};

constexpr uint32_t kStickyErrors = (1UL << 1) | (1UL << 4) | (1UL << 5);  // ORUN, CMP, ERR
constexpr uint32_t kWdataErr = 1UL << 7;
constexpr uint32_t kWderrClr = 1UL << 3;

IRAM_ATTR void idle_clocks(uint32_t count)
{
    set_swd_out(0);
    for (uint32_t i = 0; i < count; ++i) clock_cycle();
    set_swd_out(1);
}

// One SWD packet. The data phase only runs after an OK ACK; value is sent or received.
IRAM_ATTR uint8_t packet(bool ap, bool read, uint8_t addr, uint32_t &value, bool &parity_ok)
{
    swd_out_enable();
    write_bits(make_request(ap, read, addr), 8);
    swd_out_disable();
    clock_cycle();  // Turnaround: target takes over
    const uint8_t ack = static_cast<uint8_t>(read_bits(3));
    if (ack != kAckOk) return ack;
    if (read) {
        value = read_bits(32);
        parity_ok = read_bits(1) == parity32(value);
        clock_cycle();
        swd_out_enable();
    } else {
        // Keep output disabled during turnaround to avoid bus contention
        clock_cycle();
        swd_out_enable();
        write_bits(value, 32);
        write_bits(parity32(value), 1);
    }
    if (g_idle_cycles > 0) idle_clocks(g_idle_cycles);
    set_swd_out(1);
    return ack;
}

IRAM_ATTR void finish_wait_or_fault()
{
    if (g_data_phase) {
        for (uint32_t n = 0; n < 33; n++) clock_cycle();
    }
    for (uint32_t n = 0; n < turnaround; n++) clock_cycle();
    swd_out_enable();
    idle_clocks(8);
}

// After an invalid ACK the target usually ignores everything until a line reset. Never
// send real data first: for a write, hold SWDIO high so a target in its data phase sees
// bad parity and drops it; for a read, stay off the line while the target may drive.
// Returns false if the target did not come back or reports a real error. If dropped is still
// unknown (-1), it records whether the target threw away the latest AP write (WDATAERR).
IRAM_ATTR bool resync(bool was_read, int *dropped = nullptr)
{
    if (was_read) {
        for (int i = 0; i < 34; ++i) clock_cycle();
    }
    swd_out_enable();
    set_swd_out(1);
    for (int i = 0; i < 100; ++i) clock_cycle();
    idle_clocks(8);

    uint32_t value = 0;
    uint32_t stat = 0;
    bool parity_ok = false;
    if (packet(false, true, 0x00, value, parity_ok) != kAckOk || !parity_ok ||
        packet(false, true, 0x04, stat, parity_ok) != kAckOk || !parity_ok) {
        finish_wait_or_fault();
        return false;
    }
    if (dropped && *dropped < 0) *dropped = (stat & kWdataErr) && g_ap_write_latest;
    if (stat & kStickyErrors) return false;
    value = kWderrClr;
    if ((stat & kWdataErr) && packet(false, false, 0x00, value, parity_ok) != kAckOk) {
        finish_wait_or_fault();
        return false;
    }
    // Line reset clears DPBANKSEL on SW-DPv2.
    value = g_select;
    if (g_select_valid && packet(false, false, 0x08, value, parity_ok) != kAckOk) {
        finish_wait_or_fault();
        return false;
    }
    return true;
}

inline bool is_memory_reg(uint8_t reg) { return reg == 0x0C || (reg & 0xF0) == 0x10; }

// Peripheral and system writes can trigger actions such as reset or single-step.
bool memory_repeatable(uint32_t addr, bool write)
{
    if (addr >= 0x20000000U && addr < 0x40000000U) return true;
    if (addr < 0x20000000U) return !write;
    return addr == kDcrdr || addr == 0xE000EDF4U || (addr == kDhcsr && !write);
}

// Whether an access to AP register `reg` can safely be redone with the current CSW and TAR.
bool ap_repeatable(uint8_t reg, bool write)
{
    if (!g_select_valid || (g_select >> 24) != 0) return false;
    if (reg == 0x00 || reg == 0x04) return true;  // CSW, TAR
    if (!is_memory_reg(reg)) return !write;
    const uint32_t addr = reg == 0x0C ? g_tar : (g_tar & ~0xFU) | (reg & 0x0CU);
    return g_csw_valid && g_tar_valid && memory_repeatable(addr, write);
}

bool hits_dhcsr(uint8_t reg, uint32_t tar)
{
    return g_select_valid && !(g_select >> 24) &&
           ((reg == 0x10 && (tar & ~0xFU) == kDhcsr) || (reg == 0x0C && tar == kDhcsr));
}

// A DHCSR write that only (re)halts the core may be sent any number of times.
bool is_halt_write(uint8_t reg, uint32_t value, uint32_t tar)
{
    return (value >> 16) == 0xA05FU && (value & 0x6U) == 0x2U && hits_dhcsr(reg, tar);
}

// Follows CSW and TAR, including DRW auto-increment. Past a 1 KiB boundary the increment
// is implementation defined, so TAR counts as unknown until the host writes it again.
IRAM_ATTR void track_ap(uint8_t addr, bool read, uint32_t value)
{
    const uint8_t reg = static_cast<uint8_t>((g_select & 0xF0U) | addr);
    const bool halt = !read && g_tar_valid && is_halt_write(reg, value, g_tar);
    g_last_ap = {reg, halt || ap_repeatable(reg, !read), g_tar_valid, g_tar, value};
    if (!read && reg == 0x00) {
        g_csw = value;
        g_csw_valid = true;
    } else if (!read && reg == 0x04) {
        g_tar = value;
        g_tar_valid = true;
    } else if (reg == 0x0C) {
        const uint32_t size = g_csw & 7U;
        const uint32_t increment = (g_csw >> 4) & 3U;
        if (!g_csw_valid || size > 2 || increment > 1) g_tar_valid = false;
        else if (increment == 1) {
            const uint32_t next = g_tar + (1U << size);
            if ((next ^ g_tar) & ~0x3FFU) g_tar_valid = false;
            g_tar = next;
        }
    }
}

// One packet sent while repairing the link; read data is kept only if out is set.
IRAM_ATTR bool redo(bool ap, bool read, uint8_t addr, uint32_t value, uint32_t *out = nullptr)
{
    for (int i = 0; i < 64; ++i) {
        uint32_t data = value;
        bool parity_ok = false;
        const uint8_t ack = packet(ap, read, addr, data, parity_ok);
        if (ack == kAckOk) {
            if (out) *out = data;
            return !out || parity_ok;
        }
        finish_wait_or_fault();
        if (ack != kAckWait) return false;
    }
    return false;
}

// The burst that broke the link may still be going, and a shifted TAR would send later
// writes to a random address, so CSW and TAR are read back.
IRAM_ATTR bool redo_register(uint8_t addr, uint32_t value, uint32_t mask)
{
    uint32_t data = 0;
    if (!redo(true, false, addr, value) || !redo(true, true, addr, 0) ||
        !redo(false, true, 0x0C, 0, &data)) {
        return false;
    }
    return !((data ^ value) & mask);
}

// Brings the link back and redoes the access still in flight, so the failed transfer can
// be sent again. CSW and TAR are rewritten as well: a garbled write may have changed them.
// A write that cannot be repeated (core run or step) is only redone if the target dropped it;
// otherwise it was accepted and must not run twice.
IRAM_ATTR bool recover(bool was_read, bool memory_now, int &dropped)
{
    if (!resync(was_read, &dropped)) return false;
    const bool replay = g_last_was_ap_write && (g_last_ap.repeatable || dropped == 1);
    const bool in_flight = replay || g_posted;
    if (!in_flight && !memory_now) return true;
    if (!g_select_valid) return true;
    if (g_select >> 24) return !in_flight;  // Only AP 0 has cached MEM-AP state.
    const uint32_t tar = in_flight ? g_last_ap.tar : g_tar;
    const bool tar_valid = in_flight ? g_last_ap.tar_valid : g_tar_valid;
    if (!redo(false, false, 0x08, g_select & 0x0FU)) return false;  // AP 0, bank 0
    if (g_csw_valid && !redo_register(0x00, g_csw, 0x37U)) return false;
    if (tar_valid && !redo_register(0x04, tar, 0xFFFFFFFFU)) return false;
    const uint32_t select = in_flight ? (g_select & ~0xF0U) | (g_last_ap.reg & 0xF0U) : g_select;
    // Writing SELECT after redoing a read could lose its data, so it must already be right.
    if (g_posted && select != g_select) return false;
    if (!redo(false, false, 0x08, select)) return false;
    if (g_posted) return redo(true, true, g_last_ap.reg & 0x0C, 0);
    if (replay) {
        if (!redo(true, false, g_last_ap.reg & 0x0C, g_last_ap.value)) return false;
        if (!g_last_ap.repeatable) dropped = 0;
    }
    return select == g_select || redo(false, false, 0x08, g_select);
}

IRAM_ATTR swd::TransferResult transfer(bool ap, bool read, uint8_t addr, uint32_t write_value)
{
    // DPIDR is polled even with no target. Long recovery here can outlive the
    // debugger's bulk IN request and leave its reply queued for the next command.
    const bool identifying = !ap && read && addr == 0x00;
    const int max_recoveries = identifying ? 3 : 9;
    const TickType_t started = identifying ? xTaskGetTickCount() : 0;
    swd::TransferResult result{};
    uint16_t retries_left = g_wait_retry;
    int recoveries = 0;
    int dropped = -1;  // whether the latest AP write was thrown away; -1 while unknown

    do {
        if (swd::transfer_aborted()) {
            result.ack = kAckWait;
            result.error = ESP_ERR_TIMEOUT;
            return result;
        }
        uint32_t value = write_value;
        bool parity_ok = true;
        bool rejected = false;  // the target did not run this access
        result.ack = packet(ap, read, addr, value, parity_ok);

        if (result.ack == kAckOk) {
            // AP and RDBUFF reads hand back the previous AP read; with none pending the
            // data is junk and its parity does not matter. A bad read is recovered by
            // redoing the previous one (RESEND is not dependable on every target).
            const bool data_ok = !read || parity_ok || ((ap || addr == 0x0C) && !g_posted);
            if (data_ok) {
                if (ap) track_ap(addr, read, write_value);
                if (ap && read) g_posted = true;
                else if (ap || (read && addr == 0x0C)) g_posted = false;
                // Only an AP access or an OK RDBUFF read shows the last AP write was taken.
                if (!read) g_ap_write_latest = ap;
                if (ap) g_last_was_ap_write = !read;
                else if (read && addr == 0x0C) g_last_was_ap_write = false;
                if (!ap && !read && addr == 0x08) {
                    if ((g_select ^ write_value) >> 24) {
                        g_tar_valid = false;
                        g_csw_valid = false;
                        g_last_was_ap_write = false;
                    }
                    g_select = write_value;
                    g_select_valid = true;
                }
                result.value = value;
                result.error = ESP_OK;
                return result;
            }
        }

        if (result.ack == kAckWait) {
            finish_wait_or_fault();
            if (retries_left == 0 ||
                (identifying && xTaskGetTickCount() - started >= pdMS_TO_TICKS(50))) break;
            --retries_left;
            if ((g_wait_retry - retries_left) % 256 == 0) vTaskDelay(1);
            continue;
        }

        if (result.ack == kAckFault) {
            // A real FAULT sets a sticky error and goes back to the host; clear it so later
            // accesses do not fault too. WDATAERR alone means the target dropped a garbled
            // write, and no flag at all means the ACK was misread: both can be repaired.
            finish_wait_or_fault();
            uint32_t stat = 0;
            bool stat_parity = false;
            // Read twice: a shifted read must not turn into a reported fault.
            const bool stat_ok = packet(false, true, 0x04, stat, stat_parity) == kAckOk && stat_parity;
            if (stat_ok && (stat & kStickyErrors) && packet(false, true, 0x04, stat, stat_parity) == kAckOk &&
                stat_parity && (stat & kStickyErrors)) {
                uint32_t clear = 0x1E;
                packet(false, false, 0x00, clear, stat_parity);
                break;
            }
            // WDATAERR: the target threw away a write and rejected this access.
            rejected = stat_ok && (stat & kWdataErr);
            if (stat_ok && dropped < 0) dropped = rejected && g_ap_write_latest;
        }

        // Retry only when nothing can be lost or duplicated.
        const uint8_t reg = static_cast<uint8_t>((g_select & 0xF0U) | addr);
        const bool ignored = result.ack == 0x07;  // nothing on the wire: not executed
        const bool safe = (!g_posted || g_last_ap.repeatable) &&
                          (!ap || ignored || rejected || ap_repeatable(reg, !read));
        if (!safe) {
            resync(read);
            break;
        }
        // Interference comes in bursts, so later attempts wait for one to pass.
        bool recovered = false;
        while (!recovered && recoveries < max_recoveries && !swd::transfer_aborted()) {
            if (recoveries > 0) vTaskDelay(pdMS_TO_TICKS(1U << recoveries));
            ++recoveries;
            recovered = recover(read, ap && is_memory_reg(reg), dropped);
        }
        if (!recovered) break;
    } while (true);

    g_posted = false;  // The host restarts the access after an error.
    g_last_was_ap_write = false;
    g_ap_write_latest = false;
    ESP_LOGW(kTag, "SWD ERR: ack=0x%02x %s %s addr=0x%02x val=0x%08lx",
             result.ack, ap ? "AP" : "DP", read ? "R" : "W", addr, (unsigned long)write_value);
    if (result.ack == kAckOk) result.ack = 0x07;  // unrecoverable read parity error
    result.error = (result.ack == kAckWait) ? ESP_ERR_TIMEOUT : ESP_FAIL;
    return result;
}

// AP read followed by RDBUFF, so the value is this read's own.
swd::TransferResult read_now(uint8_t addr)
{
    swd::TransferResult result = transfer(true, true, addr, 0);
    return result.error == ESP_OK ? transfer(false, true, 0x0C, 0) : result;
}

bool is_dcrdr_bank(uint8_t addr)
{
    return g_select_valid && (g_select & 0xFF0000F0U) == 0x10U && addr == 0x08 && g_tar_valid &&
           (g_tar & ~0xFU) == (kDcrdr & ~0xFU);
}

// CSW, TAR, CFG, BASE and IDR have no read side effects.
bool is_static_ap_reg(uint8_t addr)
{
    const uint8_t reg = static_cast<uint8_t>((g_select & 0xF0U) | addr);
    return g_select_valid && (reg == 0xFC || (!(g_select >> 24) &&
           (reg == 0x00 || reg == 0x04 || reg == 0xF4 || reg == 0xF8)));
}

// For DPIDR and CTRL/STAT, which have no read side effects: reads until two reads agree.
swd::TransferResult read_dp_stable(uint8_t addr)
{
    swd::TransferResult result = transfer(false, true, addr, 0);
    for (int i = 0; i < 3 && result.error == ESP_OK; ++i) {
        const uint32_t previous = result.value;
        result = transfer(false, true, addr, 0);
        if (result.value == previous) return result;
    }
    if (result.error == ESP_OK) return {ESP_FAIL, kAckFault, result.value};
    return result;
}

// A shifted CTRL/STAT write would leave the power-up requests or ORUNDETECT wrong.
swd::TransferResult check_ctrl_stat_write(uint32_t value)
{
    swd::TransferResult result = read_dp_stable(0x04);
    for (int i = 0; result.error == ESP_OK && ((result.value ^ value) & 0x54000001U); ++i) {
        if (i == 3) return {ESP_FAIL, kAckFault, result.value};
        result = transfer(false, false, 0x04, value);
        if (result.error == ESP_OK) result = read_dp_stable(0x04);
    }
    return result;
}

// Reads back registers whose corruption would redirect or alter later accesses.
swd::TransferResult check_register_write(uint8_t addr, uint32_t value)
{
    swd::TransferResult result{ESP_OK, kAckOk, value};
    if (!g_select_valid || (g_select & 0xFF000000U)) return result;
    const bool bank0 = (g_select & 0xF0U) == 0;
    uint32_t mask = 0xFFFFFFFFU;
    if (bank0 && addr == 0x00) {
        // Hosts probe optional transfer sizes and packed increments by writing and reading CSW.
        if ((value & 7U) > 2 || (value & 0x30U) > 0x10U) {
            g_csw_valid = false;
            return result;
        }
        mask = 0x37U;
    } else if (g_last_ap.tar_valid && is_halt_write((g_select & 0xF0U) | addr, value, g_last_ap.tar)) {
        // A shifted DHCSR write fails its key and is ignored, so halt requests go twice.
        if (addr == 0x0C) result = swd::raw_transfer(true, false, 0x04, kDhcsr);
        return result.error == ESP_OK ? transfer(true, false, addr, value) : result;
    } else if (!(bank0 && addr == 0x04) && !is_dcrdr_bank(addr)) return result;
    for (int i = 0; ; ++i) {
        result = read_now(addr);
        if (result.error != ESP_OK || !((result.value ^ value) & mask)) return result;
        if (i == 3) {
            if (bank0 && addr == 0x00) g_csw_valid = false;
            if (bank0 && addr == 0x04) g_tar_valid = false;
            return {ESP_FAIL, kAckFault, result.value};
        }
        result = transfer(true, false, addr, value);
        if (result.error != ESP_OK) return result;
    }
}
} // namespace

namespace swd {

void set_abort_source(const std::atomic<uint32_t> *generation, uint32_t initial)
{
    g_abort_generation = generation;
    g_initial_generation = initial;
}

IRAM_ATTR bool transfer_aborted()
{
    return g_abort_generation &&
           g_abort_generation->load(std::memory_order_relaxed) != g_initial_generation;
}

esp_err_t init()
{
    if (!g_swd_mutex) {
        g_swd_mutex = xSemaphoreCreateMutex();
        if (!g_swd_mutex) return ESP_ERR_NO_MEM;
    }
    return set_clock_hz(kDefaultClockHz);
}

esp_err_t set_clock_hz(uint32_t hz)
{
    if (hz == 0) {
        return ESP_ERR_INVALID_ARG;
    }

    g_clock_hz = hz;
    // Always use cycle-accurate delay for all frequencies.
    // esp_rom_delay_us() has unpredictable jitter that causes SWD FAULT at ≤500KHz.
    g_half_period_us = 0;
    const uint32_t cpu_mhz = CONFIG_ESP_DEFAULT_CPU_FREQ_MHZ;
    g_delay_cycles = (uint32_t)((uint64_t)cpu_mhz * 500000ULL / hz);
    // Minimum ~30 cycles (~125ns at 240MHz) to ensure SWD setup/hold times
    if (g_delay_cycles < 30) g_delay_cycles = 30;

    ESP_LOGI(kTag, "SWD clock set to %lu Hz (cycles=%lu)",
             static_cast<unsigned long>(g_clock_hz),
             static_cast<unsigned long>(g_delay_cycles));
    return ESP_OK;
}

uint32_t clock_hz()
{
    return g_clock_hz;
}

void reset_recovery_state()
{
    g_select_valid = false;
    g_posted = false;
    g_last_was_ap_write = false;
    g_ap_write_latest = false;
    g_csw_valid = false;
    g_tar_valid = false;
    g_last_ap = {};
}

void line_reset()
{
    reset_recovery_state();
    swd_out_enable();
    set_swd_out(1);
    for (int i = 0; i < 60; ++i) {
        clock_cycle();
    }
}

void jtag_to_swd()
{
    line_reset();
    write_bits(0xE79E, 16);
    line_reset();
    write_bits(0, 8);
}

esp_err_t connect()
{
    // Don't do jtag_to_swd() here; Keil sends SWJ_Sequence commands to handle it.
    // Just mark as connected.
    g_connected = true;
    return ESP_OK;
}

esp_err_t disconnect()
{
    g_connected = false;
    line_reset();
    return ESP_OK;
}

TransferResult read_dp(uint8_t addr)
{
    if (!g_connected) {
        connect();
    }
    return transfer(false, true, addr, 0);
}

TransferResult write_dp(uint8_t addr, uint32_t value)
{
    if (!g_connected) {
        connect();
    }
    return transfer(false, false, addr, value);
}

TransferResult read_ap(uint8_t addr)
{
    if (!g_connected) {
        connect();
    }
    TransferResult select = write_dp(0x08, addr & 0xF0);
    if (select.error != ESP_OK) {
        return select;
    }
    TransferResult ap_read = transfer(true, true, addr, 0);
    if (ap_read.error != ESP_OK) {
        return ap_read;
    }
    return read_dp(0x0C);
}

TransferResult write_ap(uint8_t addr, uint32_t value)
{
    if (!g_connected) {
        connect();
    }
    TransferResult select = write_dp(0x08, addr & 0xF0);
    if (select.error != ESP_OK) {
        return select;
    }
    return transfer(true, false, addr, value);
}

TransferResult raw_transfer(bool ap, bool read, uint8_t addr, uint32_t write_value)
{
    if (!g_connected) {
        connect();
    }
    const bool ctrl_stat = !ap && addr == 0x04 && !(g_select_valid && (g_select & 0x0FU));
    if (!ap && read && (addr == 0x00 || ctrl_stat)) return read_dp_stable(addr);
    TransferResult result = transfer(ap, read, addr, write_value);
    if (read || result.error != ESP_OK) return result;
    if (ap) return check_register_write(addr, write_value);
    return ctrl_stat ? check_ctrl_stat_write(write_value) : result;
}

bool checkable_memory(bool write, size_t count, uint32_t &address)
{
    if (count == 0 || count > kMaxCheckWords) return false;
    if (!g_select_valid || (g_select & 0xFF0000F0U) || !g_csw_valid || !g_tar_valid) return false;
    // Flash algorithms also transfer DCRDR through a single DRW with AddrInc off.
    // For multiple words the verification loop requires contiguous addresses.
    const uint32_t mode = g_csw & 0x37U;
    if (mode != 0x12U && !(mode == 0x02U && count == 1)) return false;
    address = g_tar;
    const uint64_t end = static_cast<uint64_t>(address) + 4 * count;
    if ((address & 3U) || ((address ^ static_cast<uint32_t>(end - 1)) & ~0x3FFU)) return false;
    if (address == kDcrdr && count == 1) return true;
    // Single-word RAM writes may be flags the target consumes, so only bulk writes are checked.
    if (write) return count >= 4 && address >= 0x20000000U && end <= 0x40000000U;
    return end <= 0x40000000U;
}

TransferResult retry_memory(bool write, uint32_t address, uint32_t *words, size_t count)
{
    write_abort(0x1E);
    TransferResult result = raw_transfer(false, false, 0x08, g_select);
    if (result.error == ESP_OK) result = raw_transfer(true, false, 0x00, g_csw);
    return result.error == ESP_OK ? verify_memory(write, address, words, count) : result;
}

TransferResult verify_memory(bool write, uint32_t address, uint32_t *words, size_t count)
{
    static bool done[kMaxCheckWords];  // only used while holding the SWD lock
    std::memset(done, 0, count * sizeof(done[0]));
    TransferResult result{ESP_OK, kAckOk, 0};
    for (int pass = 0; pass < 4; ++pass) {
        result = raw_transfer(true, false, 0x04, address);
        if (result.error != ESP_OK) return result;
        result = transfer(true, true, 0x0C, 0);
        if (result.error != ESP_OK) return result;
        size_t differing = 0;
        for (size_t i = 0; i < count; ++i) {
            result = i + 1 < count ? transfer(true, true, 0x0C, 0) : transfer(false, true, 0x0C, 0);
            if (result.error != ESP_OK) return result;
            if (done[i]) continue;
            if (result.value == words[i]) {
                done[i] = true;
            } else {
                ++differing;
                if (!write) words[i] = result.value;
            }
        }
        if (differing == 0) return result;
        for (size_t i = 0; write && pass < 3 && i < count; ++i) {
            if (done[i]) continue;
            result = raw_transfer(true, false, 0x04, address + 4 * i);
            if (result.error == ESP_OK) result = transfer(true, false, 0x0C, words[i]);
            if (result.error != ESP_OK) return result;
        }
    }
    // Live RAM may change between reads. A write must match the requested data.
    if (write || address < 0x20000000U) return {ESP_FAIL, kAckFault, result.value};
    return result;
}

bool checkable_read(uint8_t addr, uint32_t &address)
{
    if (is_dcrdr_bank(addr)) {
        address = kDcrdr;
        return true;
    }
    if (hits_dhcsr(static_cast<uint8_t>((g_select & 0xF0U) | addr), g_tar) && g_tar_valid) {
        address = kDhcsr;
        return true;
    }
    if (is_static_ap_reg(addr)) {
        address = 0;
        return true;
    }
    return addr == 0x0C && checkable_memory(false, 1, address);
}

TransferResult read_checked(uint8_t addr, uint32_t address)
{
    // Reading DHCSR clears S_RETIRE_ST and S_RESET_ST, so they are merged rather than compared.
    const uint32_t sticky = address == kDhcsr ? 0x03000000U : 0;
    const bool drw = addr == 0x0C && !(g_select & 0xF0U);
    TransferResult result = read_now(addr);
    uint32_t observed = result.value & sticky;
    for (int i = 0; i < 3 && result.error == ESP_OK; ++i) {
        const uint32_t previous = result.value;
        if (drw) {
            result = raw_transfer(true, false, 0x04, address);
            if (result.error != ESP_OK) break;
        }
        result = read_now(addr);
        observed |= result.value & sticky;
        if (result.error == ESP_OK && !((result.value ^ previous) & ~sticky)) {
            result.value |= observed;
            return result;
        }
    }
    if (result.error == ESP_OK && (address < 0x20000000U || address == kDcrdr)) {
        return {ESP_FAIL, kAckFault, result.value};
    }
    result.value |= observed;
    return result;
}

static TransferResult write_abort_with_retries(uint32_t value, uint16_t retries)
{
    TransferResult result{};
    const uint8_t request = make_request(false, false, 0x00);  // DP write addr=0 (ABORT)
    g_ap_write_latest = false;
    uint16_t retries_left = retries;

    do {
        if (transfer_aborted()) {
            result.ack = kAckWait;
            result.error = ESP_ERR_TIMEOUT;
            return result;
        }
        swd_out_enable();
        write_bits(request, 8);

        // Turnaround: host releases, target drives ACK
        swd_out_disable();
        clock_cycle();
        result.ack = static_cast<uint8_t>(read_bits(3));

        if (result.ack == kAckOk || result.ack == kAckFault) {
            break;  // Proceed to data phase (always complete for ABORT)
        }

        // WAIT or other: turnaround with output disabled, then retry
        for (uint32_t n = 0; n < turnaround; n++) {
            clock_cycle();
        }
        swd_out_enable();
        set_swd_out(1);

        if (result.ack != kAckWait || retries_left == 0) {
            break;  // Can't retry, force data phase anyway
        }
        --retries_left;
        if ((retries - retries_left) % 256 == 0) {
            vTaskDelay(1);
        }
    } while (true);

    // ALWAYS complete data phase for ABORT register.
    // Per ARM ADI spec, ABORT writes are accepted regardless of STICKYERR.
    // Turnaround with output disabled to avoid bus contention
    clock_cycle();
    swd_out_enable();
    write_bits(value, 32);
    write_bits(parity32(value), 1);
    // Idle cycles
    if (g_idle_cycles > 0) {
        set_swd_out(0);
        for (uint32_t i = 0; i < g_idle_cycles; i++) {
            clock_cycle();
        }
    }
    set_swd_out(1);

    result.value = value;
    result.error = (result.ack == kAckOk) ? ESP_OK : ESP_FAIL;
    ESP_LOGD(kTag, "write_abort(0x%08lx) ack=%d retries_used=%d",
             (unsigned long)value, result.ack, (int)(retries - retries_left));
    return result;
}

TransferResult write_abort(uint32_t value)
{
    return write_abort_with_retries(value, g_wait_retry);
}

void clear_sticky_errors()
{
    // Cleanup must not start a second WAIT or CTRL/STAT recovery cycle.
    write_abort_with_retries(0x1E, 0);
}

void set_transfer_config(uint8_t idle_cycles, uint16_t wait_retry)
{
    g_idle_cycles = idle_cycles;
    g_wait_retry = wait_retry;
    ESP_LOGD(kTag, "transfer config: idle=%u wait_retry=%u", idle_cycles, wait_retry);
}

void set_swd_config(uint8_t turnaround_cycles, bool data_phase)
{
    turnaround = turnaround_cycles;
    g_data_phase = data_phase;
    ESP_LOGI(kTag, "SWD config: turnaround=%u data_phase=%d", turnaround_cycles, data_phase);
}

void lock()
{
    if (g_swd_mutex) {
        xSemaphoreTake(g_swd_mutex, portMAX_DELAY);
    }
}

void unlock()
{
    if (g_swd_mutex) {
        xSemaphoreGive(g_swd_mutex);
    }
}

} // namespace swd
