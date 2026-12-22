#pragma once

#include "esp_err.h"

namespace wifi_debug {

// Reads /usb/wifi.txt (applying WS2812B LED settings and optional Wi-Fi / Tailcat settings),
// starts Wi-Fi STA, DAP-MUX server, and Tailcat tunnel if configured.
esp_err_t init();

// Check if Wi-Fi STA has obtained an IPv4 address.
bool is_connected();

// Get deterministic 6-character device code derived from MAC address.
const char *get_device_code();

// Get station IPv4 address string (empty if not connected).
const char *get_ip_str();

// Get Tailcat self-contained invite string ("tc...").
const char *get_tailcat_invite();

// True if Tailcat mode is enabled in wifi.txt (default true).
bool is_tailcat_enabled();

// True if Tailcat DERP + WireGuard IPv6 tunnel is ready.
bool is_tailcat_ready();

// True if Wi-Fi SSID was configured in /usb/wifi.txt.
bool is_configured();

} // namespace wifi_debug
