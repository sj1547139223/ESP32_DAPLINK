#include "cmsis_dap.h"

#include <array>
#include <atomic>
#include <cstdio>
#include <cstring>

#include "board_config.h"
#include "driver/gpio.h"
#include "esp_check.h"
#include "esp_log.h"
#include "esp_rom_sys.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/task.h"
#include "swd.h"
#include "tusb.h"

namespace {
const char *kTag = "cmsis_dap";
using cmsis_dap::kMaxResponseSize;
std::array<uint8_t, kMaxResponseSize> g_response{};

struct Transport {
    // Snapshot before queueing or locking so an abort cannot be lost at dispatch.
    std::atomic<uint32_t> abort_generation{0};
    std::atomic<bool> connected{false};
    std::atomic<uint32_t> activity_tick{0};
};
Transport g_usb;
Transport g_network;
Transport *g_active = nullptr;  // Protected by the SWD lock.

struct UsbCommand {
    std::array<uint8_t, board_config::kCmsisDapReportSize> data;
    size_t length;
    uint32_t abort_generation;
    uint32_t session;
};
std::atomic<uint32_t> g_usb_session{0};
std::atomic<bool> g_usb_present{false};
std::atomic<QueueHandle_t> g_usb_queue{nullptr};

// Transfer configuration (from DAP_TransferConfigure)
uint8_t g_idle_cycles = 0;
uint16_t g_wait_retry = 100;   // default reasonable retry count
uint16_t g_match_retry = 0;
uint32_t g_match_mask = 0xFFFFFFFF;  // Persistent across Transfer commands (per CMSIS-DAP spec)

// Session statistics
uint32_t g_stat_xfer = 0;
uint32_t g_stat_block = 0;
uint32_t g_stat_fault = 0;
uint32_t g_stat_mismatch = 0;
uint32_t g_stat_ap_read = 0;
uint32_t g_stat_ap_write = 0;
uint32_t g_last_select = 0xFFFFFFFF;  // Track last SELECT write

constexpr uint8_t kCmdInfo = 0x00;
constexpr uint8_t kCmdHostStatus = 0x01;
constexpr uint8_t kCmdConnect = 0x02;
constexpr uint8_t kCmdDisconnect = 0x03;
constexpr uint8_t kCmdTransferConfigure = 0x04;
constexpr uint8_t kCmdTransfer = 0x05;
constexpr uint8_t kCmdTransferBlock = 0x06;
constexpr uint8_t kCmdTransferAbort = 0x07;
constexpr uint8_t kCmdWriteAbort = 0x08;
constexpr uint8_t kCmdDelay = 0x09;
constexpr uint8_t kCmdResetTarget = 0x0A;
constexpr uint8_t kCmdSwjPins = 0x10;
constexpr uint8_t kCmdSwjClock = 0x11;
constexpr uint8_t kCmdSwjSequence = 0x12;
constexpr uint8_t kCmdSwdConfigure = 0x13;

constexpr uint8_t kDapPortDisabled = 0x00;
constexpr uint8_t kDapPortSwd = 0x01;
constexpr uint8_t kTransferApnDp = 1U << 0;
constexpr uint8_t kTransferRnW = 1U << 1;
constexpr uint8_t kTransferA2 = 1U << 2;
constexpr uint8_t kTransferA3 = 1U << 3;
constexpr uint8_t kTransferMatchValue = 1U << 4;
constexpr uint8_t kTransferMatchMask = 1U << 5;
constexpr uint8_t kTransferTimestamp = 1U << 7;

uint16_t g_active_packet_size = board_config::kCmsisDapReportSize;
uint8_t g_active_packet_count = 1;

void clear_response(uint8_t command)
{
    std::memset(g_response.data(), 0, g_response.size());
    g_response[0] = command;
}

void put_u32_le(size_t offset, uint32_t value)
{
    if (offset + 4 > g_response.size()) {
        return;
    }
    g_response[offset + 0] = static_cast<uint8_t>(value & 0xFFU);
    g_response[offset + 1] = static_cast<uint8_t>((value >> 8) & 0xFFU);
    g_response[offset + 2] = static_cast<uint8_t>((value >> 16) & 0xFFU);
    g_response[offset + 3] = static_cast<uint8_t>((value >> 24) & 0xFFU);
}

uint32_t get_u32_le(const uint8_t *buffer, size_t offset, size_t length)
{
    if (buffer == nullptr || offset + 4 > length) {
        return 0;
    }
    return static_cast<uint32_t>(buffer[offset]) |
           (static_cast<uint32_t>(buffer[offset + 1]) << 8) |
           (static_cast<uint32_t>(buffer[offset + 2]) << 16) |
           (static_cast<uint32_t>(buffer[offset + 3]) << 24);
}

size_t handle_dap_info(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdInfo);
    if (length < 2) {
        g_response[1] = 0;
        return 2;
    }

    switch (buffer[1]) {
    case 0x01: {
        static constexpr char kVendor[] = "ESP DAPLink";
        g_response[1] = sizeof(kVendor) - 1;
        std::memcpy(&g_response[2], kVendor, sizeof(kVendor) - 1);
        return 2 + sizeof(kVendor) - 1;
    }
    case 0x02: {
        static constexpr char kProductUsb[] = "ESP32S3 CMSIS-DAP (USB)";
        static constexpr char kProductNet[] = "ESP32S3 CMSIS-DAP (NET)";
        const char *prod = g_active == &g_network ? kProductNet : kProductUsb;
        const size_t plen = g_active == &g_network ? (sizeof(kProductNet) - 1) : (sizeof(kProductUsb) - 1);
        g_response[1] = static_cast<uint8_t>(plen);
        std::memcpy(&g_response[2], prod, plen);
        return 2 + plen;
    }
    case 0x03: {
        static constexpr char kSerialUsb[] = "ESP32S3-0001";
        static constexpr char kSerialNet[] = "ESP32S3-NET-0001";
        const char *ser = g_active == &g_network ? kSerialNet : kSerialUsb;
        const size_t slen = g_active == &g_network ? (sizeof(kSerialNet) - 1) : (sizeof(kSerialUsb) - 1);
        g_response[1] = static_cast<uint8_t>(slen);
        std::memcpy(&g_response[2], ser, slen);
        return 2 + slen;
    }
    case 0x04: {  // CMSIS-DAP Protocol Version
        static constexpr char kFwVersion[] = "2.1.1";
        g_response[1] = sizeof(kFwVersion) - 1;
        std::memcpy(&g_response[2], kFwVersion, sizeof(kFwVersion) - 1);
        return 2 + sizeof(kFwVersion) - 1;
    }
    case 0x05: {
        static constexpr char kTargetVendor[] = "ARM";
        g_response[1] = sizeof(kTargetVendor) - 1;
        std::memcpy(&g_response[2], kTargetVendor, sizeof(kTargetVendor) - 1);
        return 2 + sizeof(kTargetVendor) - 1;
    }
    case 0x06: {
        static constexpr char kTargetName[] = "Cortex-M";
        g_response[1] = sizeof(kTargetName) - 1;
        std::memcpy(&g_response[2], kTargetName, sizeof(kTargetName) - 1);
        return 2 + sizeof(kTargetName) - 1;
    }
    case 0x07:  // Board Vendor (string, optional)
    case 0x08:  // Board Name (string, optional)
    case 0x09:  // Product Firmware Version (string, optional)
        g_response[1] = 0;
        return 2;
    case 0xF0:  // Capabilities
        g_response[1] = 1;
        g_response[2] = 0x01;  // Bit 0: SWD support
        return 3;
    case 0xF1:  // Test Domain Timer
        g_response[1] = 4;
        put_u32_le(2, 1000000);  // 1MHz timer
        return 6;
    case 0xFB:  // UART RX Buffer Size (not supported)
    case 0xFC:  // UART TX Buffer Size (not supported)
        g_response[1] = 0;
        return 2;
    case 0xFD:  // SWO Trace Buffer Size (not supported)
        g_response[1] = 0;
        return 2;
    case 0xFE:  // Packet Count
        g_response[1] = 1;
        g_response[2] = g_active_packet_count;
        return 3;
    case 0xFF:  // Packet Size (uint16_t LE)
        g_response[1] = 2;
        g_response[2] = static_cast<uint8_t>(g_active_packet_size & 0xFF);
        g_response[3] = static_cast<uint8_t>((g_active_packet_size >> 8) & 0xFF);
        return 4;
    default:
        g_response[1] = 0;
        return 2;
    }
}

size_t handle_connect(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdConnect);
    const uint8_t requested_port = (length >= 2) ? buffer[1] : kDapPortSwd;
    if (requested_port != kDapPortSwd && requested_port != 0x00) {
        // Only SWD is supported; JTAG (2) or unknown ports fail
        g_response[1] = kDapPortDisabled;
        return 2;
    }

    if (swd::connect() == ESP_OK) {
        g_active->connected = true;
        g_response[1] = kDapPortSwd;
        ESP_LOGW(kTag, "Connected [FW v13]");
    }
    return 2;
}

void release_session(Transport &transport)
{
    if (!transport.connected.exchange(false)) return;
    if (g_usb.connected || g_network.connected) return;
    swd::disconnect();
    swd::reset_recovery_state();
    ESP_LOGW(kTag, "=== SESSION SUMMARY v2: xfer=%lu block=%lu fault=%lu mismatch=%lu ap_r=%lu ap_w=%lu last_sel=0x%lx ===",
             (unsigned long)g_stat_xfer, (unsigned long)g_stat_block,
             (unsigned long)g_stat_fault, (unsigned long)g_stat_mismatch,
             (unsigned long)g_stat_ap_read, (unsigned long)g_stat_ap_write,
             (unsigned long)g_last_select);
    g_stat_xfer = g_stat_block = g_stat_fault = g_stat_mismatch = 0;
    g_stat_ap_read = g_stat_ap_write = 0;
}

size_t handle_disconnect()
{
    release_session(*g_active);
    clear_response(kCmdDisconnect);
    g_response[1] = 0;
    return 2;
}

size_t handle_delay(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdDelay);
    const uint16_t delay_us = (length >= 3) ? static_cast<uint16_t>(buffer[1] | (buffer[2] << 8)) : 0;
    esp_rom_delay_us(delay_us);
    g_response[1] = 0;
    return 2;
}

size_t handle_swj_clock(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdSwjClock);
    const uint32_t hz = get_u32_le(buffer, 1, length);
    g_response[1] = (swd::set_clock_hz(hz == 0 ? 1000000UL : hz) == ESP_OK) ? 0 : 0xFF;
    return 2;
}

size_t handle_swj_sequence(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdSwjSequence);
    swd::reset_recovery_state();
    if (length >= 2) {
        // Ensure level-shifter A->B direction and GPIO output are enabled for SWJ sequence
        gpio_set_level(board_config::kSwdDirPin, 1);
        gpio_set_direction(board_config::kSwdOutputPin, GPIO_MODE_OUTPUT);
        const size_t count = buffer[1] == 0 ? 256 : buffer[1];
        size_t bit_index = 0;
        for (size_t byte_index = 2; byte_index < length && bit_index < count; ++byte_index) {
            for (int bit = 0; bit < 8 && bit_index < count; ++bit, ++bit_index) {
                gpio_set_level(board_config::kSwdOutputPin, (buffer[byte_index] >> bit) & 0x1U);
                gpio_set_level(board_config::kSwclkPin, 0);
                // Reading GPIO waits for posted writes, so Wi-Fi bus traffic cannot squeeze edges.
                (void)gpio_get_level(board_config::kSwclkPin);
                esp_rom_delay_us(1);
                gpio_set_level(board_config::kSwclkPin, 1);
                (void)gpio_get_level(board_config::kSwclkPin);
                esp_rom_delay_us(1);
            }
        }
    }
    ESP_LOGD(kTag, "SWJ_Seq bits=%d", (length >= 2) ? (buffer[1] == 0 ? 256 : buffer[1]) : 0);
    g_response[1] = 0;
    return 2;
}

size_t handle_host_status(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdHostStatus);
    if (length >= 3) {
        const uint8_t type = buffer[1];    // 0=Connect, 1=Running
        const uint8_t status = buffer[2];  // 0=off, 1=on
        ESP_LOGD(kTag, "Host status: type=%d status=%d", type, status);
    }
    g_response[1] = 0;
    return 2;
}

size_t handle_transfer_configure(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdTransferConfigure);
    if (length >= 6) {
        g_idle_cycles = buffer[1];
        g_wait_retry = buffer[2] | (buffer[3] << 8);
        g_match_retry = buffer[4] | (buffer[5] << 8);
        // Apply to SWD layer
        swd::set_transfer_config(g_idle_cycles, g_wait_retry);
        ESP_LOGD(kTag, "Transfer config: idle=%d wait=%d match=%d", g_idle_cycles, g_wait_retry, g_match_retry);
    }
    g_response[1] = 0;
    return 2;
}

size_t handle_swd_configure(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdSwdConfigure);
    if (length >= 2) {
        const uint8_t config = buffer[1];
        // Bits 1:0 = Turnaround clock period (0=1, 1=2, 2=3, 3=4 cycles)
        const uint8_t trn = (config & 0x03) + 1;
        // Bit 2 = DataPhase (0=no data phase on FAULT/WAIT, 1=always generate)
        const bool data_phase = (config & 0x04) != 0;
        swd::set_swd_config(trn, data_phase);
        ESP_LOGD(kTag, "SWD config: raw=0x%02x turnaround=%d data_phase=%d", config, trn, data_phase);
    }
    g_response[1] = 0;
    return 2;
}

size_t handle_swj_pins(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdSwjPins);
    if (length >= 7) {
        const uint8_t pin_output = buffer[1];
        const uint8_t pin_select = buffer[2];
        const uint32_t wait_us = get_u32_le(buffer, 3, length);

        if (pin_select & 0x03) swd::reset_recovery_state();  // Host clocks the target itself

        // Set selected pin outputs
        if (pin_select & (1 << 0)) {  // SWCLK
            gpio_set_level(board_config::kSwclkPin, (pin_output >> 0) & 1);
        }
        if (pin_select & (1 << 1)) {  // SWDIO
            gpio_set_level(board_config::kSwdDirPin, 1);
            gpio_set_direction(board_config::kSwdOutputPin, GPIO_MODE_OUTPUT);
            gpio_set_level(board_config::kSwdOutputPin, (pin_output >> 1) & 1);
        }
        // nRESET (bit 7): hardware reset via GPIO3 + software reset via AIRCR
        if (pin_select & (1 << 7)) {
            if (!(pin_output & (1 << 7))) {
                // nRESET asserted LOW: drive hardware pin + software SYSRESETREQ
                gpio_set_level(board_config::kNrstPin, 0);
                // Also trigger SYSRESETREQ via AIRCR (for targets without nRST wired)
                // Never send the reset key to a stale TAR if the target stopped answering.
                if (swd::write_dp(0x08, 0).error == ESP_OK &&
                    swd::raw_transfer(true, false, 0x04, 0xE000ED0C).error == ESP_OK) {
                    swd::raw_transfer(true, false, 0x0C, 0x05FA0004);
                }
                ESP_LOGW(kTag, "nRESET assert LOW (GPIO%d)", board_config::kNrstPin);
            } else {
                // nRESET deasserted HIGH
                gpio_set_level(board_config::kNrstPin, 1);
                ESP_LOGW(kTag, "nRESET deassert HIGH (GPIO%d)", board_config::kNrstPin);
            }
        }

        // Wait for pin state or timeout
        if (wait_us > 0) {
            esp_rom_delay_us(wait_us > 3000000 ? 3000000 : wait_us);
        }

        // Read current pin states
        uint8_t pin_input = 0;
        if (gpio_get_level(board_config::kSwclkPin)) {
            pin_input |= (1 << 0);  // SWCLK bit
        }
        if (gpio_get_level(board_config::kSwdInputPin)) {
            pin_input |= (1 << 1);  // SWDIO bit
        }
        if (gpio_get_level(board_config::kNrstPin)) {
            pin_input |= (1 << 7);  // nRESET bit (read actual GPIO)
        }

        g_response[1] = pin_input;
    } else {
        g_response[1] = 0;
    }
    return 2;
}

size_t handle_reset_target(const uint8_t *buffer, size_t length)
{
    clear_response(kCmdResetTarget);
    g_response[1] = 0;  // Execute status (0=OK)
    g_response[2] = 0;  // Response data
    return 3;
}


size_t handle_transfer(const uint8_t *buffer, size_t length)
{
    g_stat_xfer++;
    clear_response(kCmdTransfer);
    if (length < 3) {
        g_response[1] = 0;
        g_response[2] = 0xFF;
        return 3;
    }

    const uint8_t transfer_count = buffer[2];

    // Log Transfer command summary: count + first few request types
    {
        char summary[64] = {};
        size_t pos = 0;
        size_t scan = 3;
        for (uint8_t i = 0; i < transfer_count && scan < length && pos < sizeof(summary) - 8; ++i) {
            uint8_t req = buffer[scan++];
            if (req & kTransferMatchMask) { pos += snprintf(summary + pos, sizeof(summary) - pos, "MM "); scan += 4; continue; }
            const bool is_ap = req & kTransferApnDp;
            const bool is_rd = req & kTransferRnW;
            const uint8_t a = req & (kTransferA2 | kTransferA3);
            if (req & kTransferMatchValue) {
                pos += snprintf(summary + pos, sizeof(summary) - pos, "MV%s%02x ", is_ap?"A":"D", a);
                scan += 4;
            } else if (is_rd) {
                pos += snprintf(summary + pos, sizeof(summary) - pos, "R%s%02x ", is_ap?"A":"D", a);
            } else {
                pos += snprintf(summary + pos, sizeof(summary) - pos, "W%s%02x ", is_ap?"A":"D", a);
                scan += 4;
            }
        }
        ESP_LOGD(kTag, "Xfer[%d] %s", transfer_count, summary);
    }

    size_t request_offset = 3;
    size_t response_offset = 3;
    uint8_t completed = 0;
    uint8_t transfer_status = 1;
    bool post_read = false;
    bool check_write = false;

    for (uint8_t index = 0; index < transfer_count && request_offset < length; ++index) {
        if (swd::transfer_aborted()) {
            transfer_status = 0x02;
            break;
        }
        const uint8_t request = buffer[request_offset++];

        // Handle Match Mask: store mask, no actual transfer (not counted)
        if (request & kTransferMatchMask) {
            if (request_offset + 4 > length) { transfer_status = 0x04; break; }
            g_match_mask = get_u32_le(buffer, request_offset, length);
            request_offset += 4;
            // MatchMask request is considered a completed request in Transfer Count.
            ++completed;
            continue;
        }

        const bool ap = (request & kTransferApnDp) != 0;
        const bool read = (request & kTransferRnW) != 0;
        const uint8_t addr = request & (kTransferA2 | kTransferA3);

        // Handle Match Value: read-and-compare loop
        if (request & kTransferMatchValue) {
            if (request_offset + 4 > length) { transfer_status = 0x04; break; }
            const uint32_t match_value = get_u32_le(buffer, request_offset, length);
            request_offset += 4;

            // Flush pending AP read if needed
            if (post_read) {
                auto rdbuf = swd::read_dp(0x0C);
                if (rdbuf.error != ESP_OK) {
                    post_read = false;
                    transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
                    break;
                }
                put_u32_le(response_offset, rdbuf.value);
                response_offset += 4;
                ++completed;
                post_read = false;
            }

            bool matched = false;
            uint32_t last_read_val = 0;
            for (uint32_t retry = 0; retry <= g_match_retry; ++retry) {
                if (retry != 0 && retry % 256 == 0) vTaskDelay(1);
                if (swd::transfer_aborted()) {
                    transfer_status = 0x02;
                    break;
                }
                uint32_t check_address = 0;
                const bool checked = ap && swd::checkable_read(addr, check_address);
                auto result = checked ? swd::read_checked(addr, check_address)
                                      : swd::raw_transfer(ap, true, addr, 0);
                if (result.error != ESP_OK) {
                    transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                    break;
                }
                // For AP reads, need RDBUFF to get actual value
                uint32_t read_val = result.value;
                if (ap && !checked) {
                    auto rdbuf = swd::read_dp(0x0C);
                    if (rdbuf.error != ESP_OK) {
                        transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
                        break;
                    }
                    read_val = rdbuf.value;
                }
                last_read_val = read_val;
                if ((read_val & g_match_mask) == (match_value & g_match_mask)) {
                    matched = true;
                    break;
                }
            }
            if (transfer_status != 1) { g_stat_fault++; check_write = false; break; }
            // Match always counts as completed (per CMSIS5 reference)
            ++completed;
            if (!matched) {
                g_stat_mismatch++;
                ESP_LOGW(kTag, "MatchValue MISMATCH got=0x%08lx mask=0x%08lx expect=0x%08lx retry=%d",
                         (unsigned long)last_read_val, (unsigned long)g_match_mask,
                         (unsigned long)match_value, (int)g_match_retry);
                transfer_status |= 0x10;  // Add Mismatch flag to response
                // Stop this Transfer on mismatch so host can retry with a new request.
                check_write = false;
                break;
            } else {
                ESP_LOGD(kTag, "MatchValue OK mask=0x%08lx expect=0x%08lx",
                         (unsigned long)g_match_mask, (unsigned long)match_value);
            }
            check_write = false;
            continue;
        }

        swd::TransferResult result{};

        if (read) {
            uint32_t check_address = 0;
            if (ap && swd::checkable_read(addr, check_address)) {
                if (post_read) {
                    auto rdbuf = swd::read_dp(0x0C);
                    if (rdbuf.error != ESP_OK) {
                        post_read = false;
                        transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
                        break;
                    }
                    put_u32_le(response_offset, rdbuf.value);
                    response_offset += 4;
                    ++completed;
                    post_read = false;
                }
                g_stat_ap_read++;
                result = swd::read_checked(addr, check_address);
                if (result.error != ESP_OK) {
                    g_stat_fault++;
                    transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                    break;
                }
                put_u32_le(response_offset, result.value);
                response_offset += 4;
                ++completed;
                check_write = false;
            } else if (ap) {
                // AP Read — SWD pipeline: the SWD response contains data from
                // the PREVIOUS AP read. First AP read returns stale data.
                g_stat_ap_read++;
                result = swd::raw_transfer(true, true, addr, 0);
                ESP_LOGD(kTag, "Xfer[%d] R AP addr=0x%02x ack=%d val=0x%08lx err=%d",
                         index, addr, result.ack, (unsigned long)result.value, result.error);
                if (result.error != ESP_OK) {
                    post_read = false;
                    g_stat_fault++;
                    transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                    break;
                }
                if (post_read) {
                    // result.value is the PREVIOUS AP read's data (SWD pipeline)
                    put_u32_le(response_offset, result.value);
                    response_offset += 4;
                    ++completed;
                }
                post_read = true;
                check_write = false;
            } else {
                // DP Read — flush pending AP read first via RDBUFF
                if (post_read) {
                    auto rdbuf = swd::read_dp(0x0C);
                    if (rdbuf.error != ESP_OK) {
                        post_read = false;
                        transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
                        break;
                    }
                    put_u32_le(response_offset, rdbuf.value);
                    response_offset += 4;
                    ++completed;
                    post_read = false;
                }
                result = swd::raw_transfer(false, true, addr, 0);
                ESP_LOGD(kTag, "Xfer[%d] R DP addr=0x%02x ack=%d val=0x%08lx err=%d",
                         index, addr, result.ack, (unsigned long)result.value, result.error);
                if (result.error != ESP_OK) {
                    g_stat_fault++;
                    transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                    break;
                }
                put_u32_le(response_offset, result.value);
                response_offset += 4;
                ++completed;
                check_write = false;
            }
        } else {
            // Write — flush pending AP read first
            if (request_offset + 4 > length) {
                transfer_status = 0x04;
                break;
            }
            const uint32_t value = get_u32_le(buffer, request_offset, length);
            request_offset += 4;

            if (post_read) {
                auto rdbuf = swd::read_dp(0x0C);
                if (rdbuf.error != ESP_OK) {
                    post_read = false;
                    transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
                    break;
                }
                put_u32_le(response_offset, rdbuf.value);
                response_offset += 4;
                ++completed;
                post_read = false;
            }

            if (ap) g_stat_ap_write++;
            uint32_t check_address = 0;
            const bool check = ap && addr == 0x0C && swd::checkable_memory(true, 1, check_address);
            result = swd::raw_transfer(ap, false, addr, value);
            if (check && result.error == ESP_OK) {
                uint32_t word = value;
                result = swd::verify_memory(true, check_address, &word, 1);
            }
            // Track SELECT writes and log important AP writes
            if (!ap && addr == 0x08) {
                g_last_select = value;
            }
            if (ap) {
                ESP_LOGD(kTag, "W AP[0x%02x]=0x%08lx sel=0x%lx", addr, (unsigned long)value, (unsigned long)g_last_select);
            }
            ESP_LOGD(kTag, "Xfer[%d] W %s addr=0x%02x ack=%d val=0x%08lx err=%d",
                     index, ap ? "AP" : "DP", addr, result.ack, (unsigned long)value, result.error);
            if (result.error != ESP_OK) {
                g_stat_fault++;
                transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                break;
            }
            check_write = ap;  // Track if last was AP write
            ++completed;
        }
    }

    // Flush last pending AP read via RDBUFF
    if (post_read && transfer_status == 1) {
        auto rdbuf = swd::read_dp(0x0C);
        if (rdbuf.error != ESP_OK) {
            ESP_LOGW(kTag, "RDBUFF flush FAIL ack=%d err=%d", rdbuf.ack, rdbuf.error);
            transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
        } else {
            ESP_LOGD(kTag, "RDBUFF=0x%08lx sel=0x%lx", (unsigned long)rdbuf.value, (unsigned long)g_last_select);
            put_u32_le(response_offset, rdbuf.value);
            response_offset += 4;
            ++completed;
        }
    } else if (check_write && transfer_status == 1) {
        // Last transfer was AP write — verify completion via RDBUFF
        auto rdbuf = swd::read_dp(0x0C);
        if (rdbuf.error != ESP_OK) {
            ESP_LOGW(kTag, "Write check FAIL ack=%d err=%d", rdbuf.ack, rdbuf.error);
            transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
        }
    }

    g_response[1] = completed;
    g_response[2] = transfer_status;

    if ((transfer_status == 0x04 || transfer_status == 0x02) && !swd::transfer_aborted()) {
        swd::clear_sticky_errors();
    }

    return response_offset;
}

size_t handle_transfer_block(const uint8_t *buffer, size_t length)
{
    g_stat_block++;
    clear_response(kCmdTransferBlock);
    if (length < 5) {
        g_response[1] = 0;
        g_response[2] = 0;
        g_response[3] = 0xFF;
        return 4;
    }

    const uint16_t transfer_count = static_cast<uint16_t>(buffer[2] | (buffer[3] << 8));
    const uint8_t request = buffer[4];

    if (request & (kTransferMatchValue | kTransferMatchMask | kTransferTimestamp)) {
        g_response[1] = 0;
        g_response[2] = 0;
        g_response[3] = 0x04;
        return 4;
    }

    const bool ap = (request & kTransferApnDp) != 0;
    const bool read = (request & kTransferRnW) != 0;
    const uint8_t addr = request & (kTransferA2 | kTransferA3);

    ESP_LOGD(kTag, "Blk %s %s[0x%02x] cnt=%d sel=0x%lx",
             read ? "R" : "W", ap ? "AP" : "DP", addr,
             transfer_count, (unsigned long)g_last_select);
    // Log first 2 data words for writes
    if (!read && length >= 13) {
        uint32_t w0 = get_u32_le(buffer, 5, length);
        uint32_t w1 = get_u32_le(buffer, 9, length);
        ESP_LOGD(kTag, "  data[0:1]=0x%08lx 0x%08lx", (unsigned long)w0, (unsigned long)w1);
    }

    size_t request_offset = 5;
    size_t response_offset = 4;
    uint16_t completed = 0;
    uint8_t transfer_status = 1;
    uint32_t check_address = 0;
    const bool check = ap && addr == 0x0C &&
                       swd::checkable_memory(!read, transfer_count, check_address);

    for (uint16_t index = 0; index < transfer_count; ++index) {
        if (swd::transfer_aborted()) {
            transfer_status = 0x02;
            break;
        }
        swd::TransferResult result{};
        if (read) {
            if (ap) g_stat_ap_read++;
            result = swd::raw_transfer(ap, true, addr, 0);
            if (result.error != ESP_OK) {
                g_stat_fault++;
                transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                ESP_LOGW(kTag, "Blk FAULT at R[%d/%d] ack=%d blk#%lu",
                         index, transfer_count, result.ack, (unsigned long)g_stat_block);
                break;
            }
            if (ap) {
                // AP Read pipeline: for consecutive AP reads, the first N-1
                // return data from the previous read. We need RDBUFF for the last.
                if (index > 0) {
                    // Store previous pipelined data
                    if (response_offset + 4 > g_response.size()) {
                        transfer_status = 0x04;
                        break;
                    }
                    put_u32_le(response_offset, result.value);
                    response_offset += 4;
                    ++completed;
                }
            } else {
                // DP Read: data is immediately valid
                if (response_offset + 4 > g_response.size()) {
                    transfer_status = 0x04;
                    break;
                }
                put_u32_le(response_offset, result.value);
                response_offset += 4;
                ++completed;
            }
        } else {
            if (request_offset + 4 > length) {
                transfer_status = 0x04;
                break;
            }
            const uint32_t value = get_u32_le(buffer, request_offset, length);
            request_offset += 4;
            if (ap) g_stat_ap_write++;
            result = swd::raw_transfer(ap, false, addr, value);
            if (result.error != ESP_OK) {
                g_stat_fault++;
                transfer_status = (result.ack == 0x2) ? 0x02 : 0x04;
                ESP_LOGW(kTag, "Blk FAULT at W[%d/%d] ack=%d val=0x%08lx blk#%lu",
                         index, transfer_count, result.ack,
                         (unsigned long)value, (unsigned long)g_stat_block);
                break;
            }
            ++completed;
        }
    }

    // Flush last AP read via RDBUFF
    if (read && ap && transfer_count > 0 && transfer_status == 1) {
        auto rdbuf = swd::read_dp(0x0C);
        if (rdbuf.error != ESP_OK) {
            transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
        } else {
            if (response_offset + 4 <= g_response.size()) {
                put_u32_le(response_offset, rdbuf.value);
                response_offset += 4;
                ++completed;
            }
        }
    } else if (!read && ap && completed > 0 && transfer_status == 1) {
        // AP write block — verify completion via RDBUFF
        auto rdbuf = swd::read_dp(0x0C);
        if (rdbuf.error != ESP_OK) {
            transfer_status = (rdbuf.ack == 0x2) ? 0x02 : 0x04;
        }
    }

    const bool faulted = transfer_status == 0x04 && !swd::transfer_aborted();
    const bool fits = 4U + 4U * transfer_count <= g_response.size() &&
                      (read || 5U + 4U * transfer_count <= length);
    if (check && fits && ((transfer_status == 1 && completed == transfer_count) || faulted)) {
        static uint32_t words[swd::kMaxCheckWords];  // only used while holding the SWD lock
        const uint8_t *data = read ? g_response.data() + 4 : buffer + 5;
        std::memcpy(words, data, 4U * transfer_count);
        const auto verified = faulted
            ? swd::retry_memory(!read, check_address, words, transfer_count)
            : swd::verify_memory(!read, check_address, words, transfer_count);
        if (verified.error != ESP_OK) {
            transfer_status = (verified.ack == 0x2) ? 0x02 : 0x04;
        } else {
            transfer_status = 1;
            completed = transfer_count;
            if (read) {
                std::memcpy(g_response.data() + 4, words, 4U * transfer_count);
                response_offset = 4U + 4U * transfer_count;
            }
        }
    }

    g_response[1] = static_cast<uint8_t>(completed & 0xFF);
    g_response[2] = static_cast<uint8_t>((completed >> 8) & 0xFF);
    g_response[3] = transfer_status;
    // Log first 2 read words for verification
    if (read && response_offset >= 12) {
        uint32_t r0 = get_u32_le(g_response.data(), 4, response_offset);
        uint32_t r1 = get_u32_le(g_response.data(), 8, response_offset);
        ESP_LOGD(kTag, "  read[0:1]=0x%08lx 0x%08lx done=%d", (unsigned long)r0, (unsigned long)r1, completed);
    }

    if ((transfer_status == 0x04 || transfer_status == 0x02) && !swd::transfer_aborted()) {
        swd::clear_sticky_errors();
    }

    return response_offset;
}

size_t measure_command(const uint8_t *cmd, size_t max_len, size_t &response_size)
{
    response_size = 2;
    if (cmd == nullptr || max_len < 1) {
        return 0;
    }
    switch (cmd[0]) {
    case kCmdInfo: return 2;
    case kCmdHostStatus: return 3;
    case kCmdConnect: return 2;
    case kCmdDisconnect: return 1;
    case kCmdTransferConfigure: return 6;
    case kCmdTransferAbort: return 1;
    case kCmdWriteAbort: return 6;
    case kCmdDelay: return 3;
    case kCmdResetTarget: response_size = 3; return 1;
    case kCmdSwjPins: return 7;
    case kCmdSwjClock: return 5;
    case kCmdSwdConfigure: return 2;
    case kCmdSwjSequence: {
        if (max_len < 2) return 0;
        const uint8_t bits = cmd[1];
        const size_t byte_count = (bits == 0) ? 32 : ((bits + 7) / 8);
        return 2 + byte_count;
    }
    case kCmdTransfer: {
        if (max_len < 3) return 0;
        response_size = 3;
        size_t pos = 3;
        const uint8_t count = cmd[2];
        for (uint8_t i = 0; i < count; ++i) {
            if (pos >= max_len) return 0;
            const uint8_t req = cmd[pos++];
            const bool is_read = (req & kTransferRnW) != 0;
            const bool has_match = (req & (kTransferMatchValue | kTransferMatchMask)) != 0;
            if (!is_read || has_match) {
                pos += 4;
            } else {
                response_size += 4;
            }
        }
        return pos;
    }
    case kCmdTransferBlock: {
        if (max_len < 5) return 0;
        const uint16_t count = static_cast<uint16_t>(cmd[2] | (cmd[3] << 8));
        const uint8_t req = cmd[4];
        const bool is_read = (req & kTransferRnW) != 0;
        response_size = 4 + (is_read ? static_cast<size_t>(count) * 4 : 0);
        return is_read ? 5 : (5 + static_cast<size_t>(count) * 4);
    }
    default:
        return 0;
    }
}

size_t execute_one(const uint8_t *buffer, size_t length, size_t response_size, size_t capacity)
{
    // Info is read-only. Its encoded strings give the exact length for this transport.
    if (buffer[0] == kCmdInfo) {
        const size_t n = handle_dap_info(buffer, length);
        return n <= capacity ? n : 0;
    }
    if (response_size > capacity) return 0;
    switch (buffer[0]) {
    case kCmdHostStatus: return handle_host_status(buffer, length);
    case kCmdTransferConfigure: return handle_transfer_configure(buffer, length);
    case kCmdSwdConfigure: return handle_swd_configure(buffer, length);
    case kCmdSwjPins: return handle_swj_pins(buffer, length);
    case kCmdResetTarget: return handle_reset_target(buffer, length);
    case kCmdWriteAbort: {
        clear_response(kCmdWriteAbort);
        if (length < 6) {
            g_response[1] = 0xFF;
            return 2;
        }
        const auto result = swd::write_abort(get_u32_le(buffer, 2, length));
        // The DP accepts an ABORT write even with STICKYERR set.
        g_response[1] = (result.ack == 1 || result.ack == 4) ? 0 : 0xFF;
        return 2;
    }
    case kCmdConnect: return handle_connect(buffer, length);
    case kCmdDisconnect: return handle_disconnect();
    case kCmdDelay: return handle_delay(buffer, length);
    case kCmdSwjClock: return handle_swj_clock(buffer, length);
    case kCmdSwjSequence: return handle_swj_sequence(buffer, length);
    case kCmdTransfer: return handle_transfer(buffer, length);
    case kCmdTransferBlock: return handle_transfer_block(buffer, length);
    default: return 0;
    }
}

size_t execute_packet(const uint8_t *input, size_t length, uint8_t *output, size_t capacity)
{
    if (input[0] == 0x7E) {
        output[0] = 0xFF;  // DAP_QueueCommands unsupported, atomic capability is clear.
        return 1;
    }
    if (input[0] == 0x7F) {
        if (length < 2 || capacity < 2) return 0;
        // Shared under the SWD lock so callers may reuse the input buffer for output.
        static std::array<uint8_t, kMaxResponseSize> batch;
        batch[0] = 0x7F;
        batch[1] = 0;
        size_t in = 2;
        size_t out = 2;
        while (in < length && batch[1] < input[1] && !swd::transfer_aborted()) {
            size_t response_size;
            const size_t request_size = measure_command(input + in, length - in, response_size);
            if (!request_size || request_size > length - in || input[in] == kCmdTransferAbort) break;
            const size_t n = execute_one(input + in, request_size, response_size, capacity - out);
            if (!n || n > capacity - out) break;
            std::memcpy(batch.data() + out, g_response.data(), n);
            out += n;
            in += request_size;
            ++batch[1];
        }
        std::memcpy(output, batch.data(), out);
        return out;
    }

    size_t response_size;
    const size_t request_size = measure_command(input, length, response_size);
    if (input[0] == kCmdTransfer || input[0] == kCmdTransferBlock) {
        if (!request_size || request_size > length || response_size > capacity) {
            const size_t header = input[0] == kCmdTransfer ? 3 : 4;
            if (capacity < header) return 0;
            output[0] = input[0];
            std::memset(output + 1, 0, header - 2);
            output[header - 1] = 0x08;  // Protocol error, no transfers performed.
            return header;
        }
    }
    if (!request_size && input[0] != kCmdSwjSequence) {
        output[0] = input[0];
        return 1;
    }
    const size_t n = execute_one(input, length, response_size, capacity);
    if (n > capacity) return 0;
    std::memcpy(output, g_response.data(), n);
    return n;
}

size_t process_locked(Transport &transport, uint32_t generation,
                      const uint8_t *input, size_t length, uint8_t *output, size_t capacity,
                      uint16_t packet_size, uint8_t packet_count)
{
    g_active = &transport;
    transport.activity_tick = xTaskGetTickCount();
    g_active_packet_size = (packet_size >= 64 && packet_size <= kMaxResponseSize)
        ? packet_size : board_config::kCmsisDapReportSize;
    g_active_packet_count = (packet_count >= 1 && packet_count <= 16) ? packet_count : 1;
    if (capacity > g_active_packet_size) capacity = g_active_packet_size;
    swd::set_abort_source(&transport.abort_generation, generation);
    const size_t n = execute_packet(input, length, output, capacity);
    swd::set_abort_source(nullptr, 0);
    g_active = nullptr;
    return n;
}

void send_usb_response(const uint8_t *data, size_t length, uint32_t session)
{
    while (length && session == g_usb_session && tud_vendor_mounted()) {
#if CFG_TUD_VENDOR_TXRX_BUFFERED
        // Never append another short DAP response to a pending bulk IN packet.
        if (tud_vendor_write_available() < CFG_TUD_VENDOR_TX_BUFSIZE) {
            tud_vendor_write_flush();
            vTaskDelay(1);
            continue;
        }
#endif
        const uint32_t written = tud_vendor_write(data, length);
#if CFG_TUD_VENDOR_TXRX_BUFFERED
        tud_vendor_write_flush();
#endif
        data += written;
        length -= written;
        if (length) vTaskDelay(1);
    }
}

void usb_worker(void *arg)
{
    const auto queue = static_cast<QueueHandle_t>(arg);
    UsbCommand command{};
    std::array<uint8_t, board_config::kCmsisDapReportSize> reply{};
    uint32_t session = 0;
    for (;;) {
        if (xQueueReceive(queue, &command, portMAX_DELAY) != pdTRUE) continue;
        size_t n = 0;
        swd::lock();
        const uint32_t current = g_usb_session.load();
        if (current != session) {
            release_session(g_usb);
            g_usb.activity_tick = 0;
            session = current;
        }
        if (command.length && command.session == current && tud_vendor_mounted()) {
            n = process_locked(g_usb, command.abort_generation, command.data.data(), command.length,
                               reply.data(), reply.size(), board_config::kCmsisDapReportSize, 1);
        }
        swd::unlock();
        send_usb_response(reply.data(), n, session);
    }
}

bool active_recent(const Transport &transport, uint32_t window_ms)
{
    const uint32_t last = transport.activity_tick.load();
    return last != 0 && xTaskGetTickCount() - last <= pdMS_TO_TICKS(window_ms);
}

} // namespace

namespace cmsis_dap {

bool is_connected() { return g_usb.connected || g_network.connected; }

bool is_dap_busy()
{
    return (g_usb.connected && active_recent(g_usb, 2000)) ||
           (g_network.connected && active_recent(g_network, 2000));
}

bool is_dap_active_recent(uint32_t window_ms)
{
    return active_recent(g_usb, window_ms) || active_recent(g_network, window_ms);
}

void request_transfer_abort(bool network)
{
    Transport &transport = network ? g_network : g_usb;
    transport.abort_generation.fetch_add(1, std::memory_order_relaxed);
}

void network_disconnected()
{
    swd::lock();
    release_session(g_network);
    g_network.activity_tick = 0;
    swd::unlock();
}

esp_err_t init()
{
    if (g_usb_queue.load()) return ESP_OK;
    ESP_RETURN_ON_ERROR(swd::init(), kTag, "swd init failed");
    QueueHandle_t queue = xQueueCreate(4, sizeof(UsbCommand));
    if (!queue) return ESP_ERR_NO_MEM;
    if (xTaskCreate(usb_worker, "dap_usb", 4096, queue, 4, nullptr) != pdPASS) {
        vQueueDelete(queue);
        return ESP_ERR_NO_MEM;
    }
    g_usb_queue = queue;
    ESP_LOGI(kTag, "CMSIS-DAP ready on SWCLK=%d SWD_IN=%d SWD_OUT=%d SWD_DIR=%d",
             board_config::kSwclkPin,
             board_config::kSwdInputPin,
             board_config::kSwdOutputPin,
             board_config::kSwdDirPin);
    return ESP_OK;
}

void poll()
{
    if (!tud_vendor_mounted() && g_usb_present.exchange(false)) {
        ++g_usb_session;
        request_transfer_abort(false);
        // Wake the worker for cleanup. A full queue already guarantees a wakeup.
        const UsbCommand wake{};
        xQueueSend(g_usb_queue.load(), &wake, 0);
    }
}

void on_vendor_data(const uint8_t *buffer, size_t length)
{
    if (!buffer || !length) return;
    if (buffer[0] == kCmdTransferAbort) {
        request_transfer_abort(false);
        return;
    }
    const QueueHandle_t queue = g_usb_queue.load();
    if (!queue || length > board_config::kCmsisDapReportSize) return;
    g_usb_present = true;
    UsbCommand command{};
    command.session = g_usb_session.load();
    command.abort_generation = g_usb.abort_generation.load();
    command.length = length;
    std::memcpy(command.data.data(), buffer, length);
    if (xQueueSend(queue, &command, 0) != pdTRUE) {
        ESP_LOGW(kTag, "USB DAP queue full (advertised packet count is one)");
    }
}

size_t request_command_size(const uint8_t *cmd, size_t max_len)
{
    size_t response_size;
    return measure_command(cmd, max_len, response_size);
}

size_t process_command_ex(const uint8_t *input, size_t input_len,
                          uint8_t *output, size_t output_max,
                          uint16_t packet_size, uint8_t packet_count)
{
    if (!input || !input_len) return 0;
    if (input[0] == kCmdTransferAbort) {
        request_transfer_abort(true);
        return 0;
    }
    if (!output || !output_max) return 0;
    const uint32_t generation = g_network.abort_generation.load();
    swd::lock();
    const size_t n = process_locked(g_network, generation, input, input_len, output, output_max,
                                    packet_size, packet_count);
    swd::unlock();
    return n;
}

size_t process_command(const uint8_t *input, size_t input_len,
                       uint8_t *output, size_t output_max)
{
    return process_command_ex(input, input_len, output, output_max,
                              board_config::kCmsisDapReportSize, 1);
}

} // namespace cmsis_dap

// TinyUSB vendor callbacks
#if CFG_TUD_API_V0_19_COMPAT
extern "C" void tud_vendor_rx_cb(uint8_t itf, uint8_t const* buffer, uint16_t bufsize)
#else
extern "C" void tud_vendor_rx_cb(uint8_t itf, uint8_t const* buffer, uint32_t bufsize)
#endif
{
    if (buffer != nullptr && bufsize > 0) {
        cmsis_dap::on_vendor_data(buffer, bufsize);
        return;
    }

#if CFG_TUD_VENDOR_TXRX_BUFFERED
    // With buffered TinyUSB vendor RX, the callback receives no payload. The
    // FIFO contains the current bulk OUT transfer (one endpoint-MPS report).
    // Read it once rather than draining across transfer boundaries.
    std::array<uint8_t, board_config::kCmsisDapReportSize> report{};
    const uint32_t available = tud_vendor_n_available(itf);
    if (available == 0) {
        return;
    }
    if (available > report.size()) {
        ESP_LOGW(kTag, "Discarding oversized vendor RX transfer: %lu bytes", (unsigned long)available);
        tud_vendor_n_read_flush(itf);
        return;
    }
    const uint32_t n = tud_vendor_n_read(itf, report.data(), available);
    if (n > 0) {
        cmsis_dap::on_vendor_data(report.data(), n);
    }
#else
    // In direct-callback mode an empty callback carries no data.
    (void)itf;
#endif
}

extern "C" void tud_vendor_tx_cb(uint8_t itf, uint32_t sent_bytes)
{
    (void)itf;
    (void)sent_bytes;
}
