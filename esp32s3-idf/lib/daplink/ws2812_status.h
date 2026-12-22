#pragma once

#include <cstdint>
#include "board_config.h"
#include "esp_err.h"

namespace ws2812_status {

// User-customizable WS2812B 24-bit RGB (0xRRGGBB) colors per probe state + global brightness.
// Configured via standalone /usb/led.txt on the probe U-disk (auto-created with defaults if missing):
//   brightness=25     (0..100, 0 = off)
//   usb=#2266FF       (Wired USB idle, Wi-Fi not configured)
//   wifi=#FFB800      (Wi-Fi / Tailcat connecting)
//   ready=#00CC44     (Wireless ready, waiting for PC)
//   linked=#00E5FF    (PC upper computer connected over Tailcat / LAN)
//   debug=#AA00FF     (Active SWD debug session / packet transfer)
//   prog=#FF5500      (Drag-and-drop Flash programming in progress)
//   error=#FF1122     (Programming / target error alert)
struct Config {
    uint8_t brightness = 25;
    uint32_t color_usb = 0x2266FF;
    uint32_t color_wifi = 0xFFB800;
    uint32_t color_ready = 0x00CC44;
    uint32_t color_linked = 0x00E5FF;
    uint32_t color_debug = 0xAA00FF;
    uint32_t color_prog = 0xFF5500;
    uint32_t color_error = 0xFF1122;
};

enum class State : uint8_t {
    kUsbIdle = 0,
    kWifiConnecting,
    kWirelessReady,
    kClientLinked,
    kDebugging,
    kProgramming,
    kError,
};

// Complete all palette changes before starting the LED task.
void reset_defaults();

// Load /usb/led.txt from the MSC FAT volume (creating a default led.txt template if absent).
void load_or_create_config_file();

// Parse a single "key=value" line from led.txt (returns true if it matched a LED key).
bool apply_config_line(const char *line);

// Parse "#RRGGBB", "0xRRGGBB", "RRGGBB", or "#RGB" into 0xRRGGBB.
bool parse_hex_rgb(const char *text, uint32_t *out_rgb);

// Read active configuration snapshot.
const Config &get_config();

// Initialize ESP32-S3 hardware RMT TX channel for WS2812B-2020 on board_config::kWs2812Pin.
esp_err_t init();

// After init, only the LED task may update the shared RMT payload.
void tick(uint32_t now_ms, board_config::ActivitySnapshot activity = board_config::get_activity_snapshot());

// Current resolved visual state (for diagnostics).
State current_state();

} // namespace ws2812_status
