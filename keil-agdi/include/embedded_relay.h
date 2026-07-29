#pragma once
#include <cstdint>
#include <string>
namespace esp_dap {
bool ensure_embedded_relay(const std::string &host, uint16_t port,
                           const std::string &pairing_code,
                           uint16_t debug_port, uint16_t flash_port,
                           uint32_t wait_ms);
std::string embedded_relay_status();
}
