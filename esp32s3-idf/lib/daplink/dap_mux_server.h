#pragma once

#include <cstdint>
#include "esp_err.h"

namespace dap_mux_server {

// Default TCP port for DAP-MUX (shared by IPv4 LAN and Tailcat IPv6 tunnel).
constexpr uint16_t kDefaultPort = 3240;

// UDP LAN discovery responder port.
constexpr uint16_t kDiscoverUdpPort = 3249;

// Start the unified DAP-MUX server task (IPv4 LAN TCP + IPv6 Tailcat TCP + LAN UDP discovery).
// Safe to call once WiFi is connected; IPv6 Tailcat listener can also be enabled later.
esp_err_t start(uint16_t port = kDefaultPort);

// Enable or bind the IPv6 listener once Tailcat's lwIP IPv6 netif is up.
esp_err_t enable_ipv6_listener(uint16_t port = kDefaultPort);

// Returns true if a virtual USB client (LAN or Tailcat) is currently attached.
bool is_client_connected();

// Formats compact DAP-MUX listener/client diagnostics into buf.
void format_diag(char *buf, size_t buf_size);

} // namespace dap_mux_server
