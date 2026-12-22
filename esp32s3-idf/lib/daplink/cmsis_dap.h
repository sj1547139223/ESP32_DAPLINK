#pragma once

#include <cstddef>
#include <cstdint>

#include "board_config.h"
#include "esp_err.h"

namespace cmsis_dap {

esp_err_t init();
void poll();
void on_vendor_data(const uint8_t *buffer, size_t length);
// Out-of-band, no response. Safe while the DAP worker holds the SWD lock.
void request_transfer_abort(bool network);
// Called by the network DAP worker between sessions.
void network_disconnected();
bool is_connected();
bool is_dap_busy();  // True during active DAP session (programming, etc.)
bool is_dap_active_recent(uint32_t window_ms = 180);

// Transport-independent command processing (for WiFi/LAN/Tailcat path)
// Returns response length. Thread-safe: acquires SWD lock internally.
size_t process_command(const uint8_t *input, size_t input_len,
                       uint8_t *output, size_t output_max);

// Same as process_command(), but overrides DAP_Info(0xFE PacketCount) and
// DAP_Info(0xFF PacketSize) for high-throughput wireless transports (e.g.
// virtual CMSIS-DAP v2 WinUSB Bulk with 512B packets & pipelining).
size_t process_command_ex(const uint8_t *input, size_t input_len,
                          uint8_t *output, size_t output_max,
                          uint16_t packet_size, uint8_t packet_count);

// Computes the encoded request length of one CMSIS-DAP command (for 0x7F batch).
size_t request_command_size(const uint8_t *cmd, size_t max_len);

constexpr size_t kMaxResponseSize = 1500;

} // namespace cmsis_dap
