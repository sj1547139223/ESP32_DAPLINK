#include "target_debug.h"

#include <algorithm>
#include <cstring>

#include "esp_rom_sys.h"
#include "esp_task_wdt.h"
#include "esp_timer.h"
#include "swd.h"

namespace {

constexpr uint32_t kDhcsr = 0xE000EDF0;
constexpr uint32_t kDcrsr = 0xE000EDF4;
constexpr uint32_t kDcrdr = 0xE000EDF8;
constexpr uint32_t kAircr = 0xE000ED0C;
constexpr uint32_t kDemcr = 0xE000EDFC;
constexpr uint32_t kFpCtrl = 0xE0002000;
constexpr uint32_t kFpComp0 = 0xE0002008;

constexpr uint32_t kDhcsrKey = 0xA05F0000;
constexpr uint32_t kDebugEnable = 1u << 0;
constexpr uint32_t kHalt = 1u << 1;
constexpr uint32_t kStep = 1u << 2;
constexpr uint32_t kMaskInterrupts = 1u << 3;
constexpr uint32_t kRegReady = 1u << 16;
constexpr uint32_t kIsHalted = 1u << 17;
constexpr uint32_t kAircrKey = 0x05FA0000;
constexpr uint32_t kSysResetReq = 1u << 2;
constexpr uint32_t kVectorCatchCoreReset = 1u << 0;

class SwdGuard {
public:
    SwdGuard() { swd::lock(); }
    ~SwdGuard() { swd::unlock(); }
};

esp_err_t prepare_mem_ap()
{
    auto r = swd::write_dp(0x08, 0);
    if (r.error != ESP_OK) return r.error;
    // CSW: debug master, privileged, word access, no address increment.
    r = swd::write_ap(0x00, 0x23000002);
    return r.error;
}

esp_err_t read32_unlocked(uint32_t address, uint32_t &value)
{
    auto r = swd::write_ap(0x04, address);
    if (r.error != ESP_OK) return r.error;
    r = swd::read_ap(0x0C);
    if (r.error == ESP_OK) value = r.value;
    return r.error;
}

esp_err_t write32_unlocked(uint32_t address, uint32_t value)
{
    auto r = swd::write_ap(0x04, address);
    if (r.error != ESP_OK) return r.error;
    r = swd::write_ap(0x0C, value);
    return r.error;
}

esp_err_t read_aligned_block_unlocked(uint32_t address, uint8_t *data,
                                      size_t length)
{
    if ((address & 3u) || (length & 3u)) return ESP_ERR_INVALID_ARG;
    // MEM-AP CSW AddrInc=Single. TAR auto-increment wraps at a 1 KiB
    // boundary, so restart the posted-read pipeline at each boundary.
    auto transfer = swd::write_dp(0x08, 0);
    if (transfer.error != ESP_OK) return transfer.error;
    transfer = swd::write_ap(0x00, 0x23000012);
    if (transfer.error != ESP_OK) return transfer.error;

    size_t done = 0;
    while (done < length) {
        const uint32_t current = address + static_cast<uint32_t>(done);
        const size_t boundary = 1024u - (current & 1023u);
        const size_t chunk = std::min(length - done, boundary);
        const size_t words = chunk / 4;
        transfer = swd::write_ap(0x04, current);
        if (transfer.error != ESP_OK) return transfer.error;

        // First AP read starts the posted transaction. Each following AP read
        // returns the preceding word; DP RDBUFF returns the final word.
        transfer = swd::raw_transfer(true, true, 0x0C, 0);
        if (transfer.error != ESP_OK) return transfer.error;
        for (size_t word = 0; word + 1 < words; ++word) {
            transfer = swd::raw_transfer(true, true, 0x0C, 0);
            if (transfer.error != ESP_OK) return transfer.error;
            const uint32_t value = transfer.value;
            std::memcpy(data + done + word * 4, &value, sizeof(value));
        }
        transfer = swd::read_dp(0x0C);
        if (transfer.error != ESP_OK) return transfer.error;
        std::memcpy(data + done + (words - 1) * 4,
                    &transfer.value, sizeof(transfer.value));
        done += chunk;
    }
    return ESP_OK;
}

esp_err_t wait_bits_unlocked(uint32_t address, uint32_t mask, uint32_t expected,
                             uint32_t timeout_ms, uint32_t interval_us,
                             uint32_t &last)
{
    const int64_t deadline_us = esp_timer_get_time() + static_cast<int64_t>(timeout_ms) * 1000;
    do {
        esp_err_t err = read32_unlocked(address, last);
        if (err != ESP_OK) return err;
        if ((last & mask) == expected) return ESP_OK;
        if (interval_us) esp_rom_delay_us(interval_us);
        esp_task_wdt_reset();
    } while (esp_timer_get_time() <= deadline_us);
    return ESP_ERR_TIMEOUT;
}

esp_err_t read_reg_unlocked(uint8_t reg, uint32_t &value)
{
    esp_err_t err = write32_unlocked(kDcrsr, reg & 0x7F);
    if (err != ESP_OK) return err;
    uint32_t state = 0;
    err = wait_bits_unlocked(kDhcsr, kRegReady, kRegReady, 100, 10, state);
    return err == ESP_OK ? read32_unlocked(kDcrdr, value) : err;
}

esp_err_t write_reg_unlocked(uint8_t reg, uint32_t value)
{
    esp_err_t err = write32_unlocked(kDcrdr, value);
    if (err != ESP_OK) return err;
    err = write32_unlocked(kDcrsr, (1u << 16) | (reg & 0x7F));
    if (err != ESP_OK) return err;
    uint32_t state = 0;
    return wait_bits_unlocked(kDhcsr, kRegReady, kRegReady, 100, 10, state);
}

} // namespace

namespace target_debug {

esp_err_t connect(ConnectInfo &info)
{
    SwdGuard guard;
    swd::jtag_to_swd();
    esp_err_t err = swd::connect();
    if (err != ESP_OK) return err;
    auto id = swd::read_dp(0x00);
    if (id.error != ESP_OK) return id.error;
    info.dpidr = id.value;
    swd::write_abort(0x1E);
    auto power = swd::write_dp(0x04, 0x50000000);
    if (power.error != ESP_OK) return power.error;
    for (unsigned i = 0; i < 100; ++i) {
        auto stat = swd::read_dp(0x04);
        if (stat.error == ESP_OK && (stat.value & 0xA0000000) == 0xA0000000) {
            return prepare_mem_ap();
        }
        esp_rom_delay_us(1000);
    }
    return ESP_ERR_TIMEOUT;
}

esp_err_t disconnect()
{
    SwdGuard guard;
    return swd::disconnect();
}

esp_err_t halt(uint32_t timeout_ms)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    err = write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable | kHalt);
    if (err != ESP_OK) return err;
    uint32_t state = 0;
    return wait_bits_unlocked(kDhcsr, kIsHalted, kIsHalted, timeout_ms, 100, state);
}

esp_err_t run()
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    // C_MASKINTS may only change while C_HALT stays set, so drop it in a
    // separate write before releasing the core.
    err = write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable | kHalt);
    if (err != ESP_OK) return err;
    return write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable);
}

esp_err_t step(uint32_t timeout_ms)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    // Mask interrupts during the instruction so stepping remains
    // deterministic. C_MASKINTS must be set while C_HALT is still asserted;
    // changing both in one write is architecturally unpredictable.
    err = write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable | kHalt | kMaskInterrupts);
    if (err != ESP_OK) return err;
    err = write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable | kMaskInterrupts | kStep);
    if (err != ESP_OK) return err;
    uint32_t state = 0;
    err = wait_bits_unlocked(kDhcsr, kIsHalted, kIsHalted, timeout_ms, 50, state);
    // Re-halted: clear C_MASKINTS again so a later resume runs with
    // interrupts enabled.
    write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable | kHalt);
    return err;
}

esp_err_t reset(bool halt_after_reset)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;

    uint32_t saved_demcr = 0;
    if (halt_after_reset) {
        // C_HALT is not retained reliably across SYSRESETREQ. Use Cortex-M
        // reset vector catch so the core halts before user reset code can
        // start watchdogs or reconfigure flash/clocks.
        err = read32_unlocked(kDemcr, saved_demcr);
        if (err != ESP_OK) return err;
        err = write32_unlocked(kDemcr, saved_demcr | kVectorCatchCoreReset);
        if (err != ESP_OK) return err;
        err = write32_unlocked(kDhcsr, kDhcsrKey | kDebugEnable);
        if (err != ESP_OK) {
            write32_unlocked(kDemcr, saved_demcr);
            return err;
        }
    }

    err = write32_unlocked(kAircr, kAircrKey | kSysResetReq);
    if (err != ESP_OK) {
        if (halt_after_reset) write32_unlocked(kDemcr, saved_demcr);
        return err;
    }
    esp_rom_delay_us(10000);
    if (!halt_after_reset) return ESP_OK;

    uint32_t state = 0;
    err = wait_bits_unlocked(kDhcsr, kIsHalted, kIsHalted, 500, 100, state);
    const esp_err_t clear_result = write32_unlocked(kDemcr, saved_demcr);
    return err != ESP_OK ? err : clear_result;
}

esp_err_t read_state(uint32_t &dhcsr)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    return err == ESP_OK ? read32_unlocked(kDhcsr, dhcsr) : err;
}

esp_err_t read_memory(uint32_t address, uint8_t *data, size_t length)
{
    if ((!data && length) || length > 4096) return ESP_ERR_INVALID_ARG;
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    if (((address | static_cast<uint32_t>(length)) & 3u) == 0)
        return read_aligned_block_unlocked(address, data, length);
    size_t done = 0;
    while (done < length) {
        const uint32_t word_addr = (address + done) & ~3u;
        uint32_t word = 0;
        err = read32_unlocked(word_addr, word);
        if (err != ESP_OK) return err;
        const size_t offset = (address + done) & 3u;
        const size_t take = std::min<size_t>(4 - offset, length - done);
        for (size_t i = 0; i < take; ++i) data[done + i] = static_cast<uint8_t>(word >> ((offset + i) * 8));
        done += take;
    }
    return ESP_OK;
}

esp_err_t write_memory(uint32_t address, const uint8_t *data, size_t length)
{
    if ((!data && length) || length > 4096) return ESP_ERR_INVALID_ARG;
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    size_t done = 0;
    while (done < length) {
        const uint32_t word_addr = (address + done) & ~3u;
        const size_t offset = (address + done) & 3u;
        const size_t take = std::min<size_t>(4 - offset, length - done);
        uint32_t word = 0;
        if (offset != 0 || take != 4) {
            err = read32_unlocked(word_addr, word);
            if (err != ESP_OK) return err;
        }
        for (size_t i = 0; i < take; ++i) {
            const unsigned shift = static_cast<unsigned>((offset + i) * 8);
            word = (word & ~(0xFFu << shift)) | (static_cast<uint32_t>(data[done + i]) << shift);
        }
        err = write32_unlocked(word_addr, word);
        if (err != ESP_OK) return err;
        done += take;
    }
    return ESP_OK;
}

esp_err_t read_core_register(uint8_t reg, uint32_t &value)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    return err == ESP_OK ? read_reg_unlocked(reg, value) : err;
}

esp_err_t write_core_register(uint8_t reg, uint32_t value)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    return err == ESP_OK ? write_reg_unlocked(reg, value) : err;
}

esp_err_t breakpoint_count(uint8_t &count)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    uint32_t ctrl = 0;
    if (err == ESP_OK) err = read32_unlocked(kFpCtrl, ctrl);
    if (err == ESP_OK) count = static_cast<uint8_t>(((ctrl >> 4) & 0x0F) | ((ctrl >> 8) & 0x70));
    return err;
}

esp_err_t set_breakpoint(uint8_t slot, uint32_t address)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    uint32_t ctrl = 0;
    err = read32_unlocked(kFpCtrl, ctrl);
    if (err != ESP_OK) return err;
    const uint8_t count = static_cast<uint8_t>(((ctrl >> 4) & 0x0F) | ((ctrl >> 8) & 0x70));
    if (slot >= count) return ESP_ERR_INVALID_ARG;
    const uint32_t replace = (address & 2u) ? (2u << 30) : (1u << 30);
    err = write32_unlocked(kFpComp0 + static_cast<uint32_t>(slot) * 4,
                           (address & 0x1FFFFFFCu) | replace | 1u);
    if (err != ESP_OK) return err;
    return write32_unlocked(kFpCtrl, 3u);
}

esp_err_t clear_breakpoint(uint8_t slot)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    if (err != ESP_OK) return err;
    uint32_t ctrl = 0;
    err = read32_unlocked(kFpCtrl, ctrl);
    if (err != ESP_OK) return err;
    const uint8_t count = static_cast<uint8_t>(((ctrl >> 4) & 0x0F) | ((ctrl >> 8) & 0x70));
    if (slot >= count) return ESP_ERR_INVALID_ARG;
    return write32_unlocked(kFpComp0 + static_cast<uint32_t>(slot) * 4, 0);
}

esp_err_t wait32(uint32_t address, uint32_t mask, uint32_t expected,
                 uint32_t timeout_ms, uint32_t poll_interval_us,
                 uint32_t &last_value)
{
    SwdGuard guard;
    esp_err_t err = prepare_mem_ap();
    return err == ESP_OK
        ? wait_bits_unlocked(address, mask, expected, timeout_ms, poll_interval_us, last_value)
        : err;
}

} // namespace target_debug
