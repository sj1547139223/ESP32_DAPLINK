#pragma once

#include <atomic>
#include <cstddef>
#include <cstdint>

#include "esp_err.h"

namespace swd {

struct TransferResult {
    esp_err_t error = ESP_OK;
    uint8_t ack = 0;
    uint32_t value = 0;
};

esp_err_t init();
esp_err_t set_clock_hz(uint32_t hz);
uint32_t clock_hz();
void line_reset();
// Forget the last-write/SELECT record used to repair link errors. Call when the host drives
// the pins directly, so a stale write is never replayed.
void reset_recovery_state();
void jtag_to_swd();
esp_err_t connect();
esp_err_t disconnect();
TransferResult read_dp(uint8_t addr);
TransferResult write_dp(uint8_t addr, uint32_t value);
TransferResult read_ap(uint8_t addr);
TransferResult write_ap(uint8_t addr, uint32_t value);

// Raw single SWD transfer (no SELECT management, no RDBUFF pipeline handling).
// Used by CMSIS-DAP Transfer command which manages pipelining at protocol level.
TransferResult raw_transfer(bool ap, bool read, uint8_t addr, uint32_t write_value);

// Shifted data with valid parity was observed on both transports during Wi-Fi traffic.
// Call these verification helpers with no posted AP read pending.
constexpr size_t kMaxCheckWords = 256;
// Whether the next `count` DRW accesses are word accesses that can be re-read; sets address.
bool checkable_memory(bool write, size_t count, uint32_t &address);
// Compare against the original data, retrying mismatches. Reads of changing RAM
// return the latest sample if the retry limit is reached.
TransferResult verify_memory(bool write, uint32_t address, uint32_t *words, size_t count);
// After a fault inside a checkable block, which may come from a garbled packet: clears it,
// restores SELECT and CSW, and redoes the block through verify_memory().
TransferResult retry_memory(bool write, uint32_t address, uint32_t *words, size_t count);
// AP registers and memory that can be sampled again, including DHCSR's read-clear flags.
bool checkable_read(uint8_t addr, uint32_t &address);
TransferResult read_checked(uint8_t addr, uint32_t address);

// Write ABORT register. Always completes data phase regardless of ACK,
// because ABORT writes are accepted even when STICKYERR is set.
TransferResult write_abort(uint32_t value);
void clear_sticky_errors();

// Set transfer configuration (idle cycles, wait retry count)
void set_transfer_config(uint8_t idle_cycles, uint16_t wait_retry);

// Set SWD configuration (turnaround period, data phase)
void set_swd_config(uint8_t turnaround_cycles, bool data_phase);

// Mutex for exclusive SWD bus access (needed for RTT concurrent polling)
void lock();
void unlock();

// Bind only while holding the SWD lock. Pass nullptr before releasing it.
void set_abort_source(const std::atomic<uint32_t> *generation, uint32_t initial);
bool transfer_aborted();

} // namespace swd
