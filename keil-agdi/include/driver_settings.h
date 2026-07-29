#pragma once

#include <cstdint>
#include <string>

namespace esp_dap {

enum class ConnectionMode : uint32_t {
    UsbCmsisDap = 0,
    Lan = 1,
    PublicRelay = 2,
};

struct DriverSettings {
    ConnectionMode mode = ConnectionMode::Lan;
    std::string lan_host = "127.0.0.1";
    uint16_t debug_port = 3244;
    uint16_t flash_port = 3245;
    std::string relay_host;
    uint16_t relay_port = 7001;
    std::string pairing_code;
    uint16_t local_debug_port = 3244;
    uint16_t local_flash_port = 3245;

    bool automatic_algorithm = true;
    std::string flm_path;
    uint32_t flash_start = 0;
    uint32_t flash_size = 0;
    uint32_t ram_start = 0x20000000;
    uint32_t ram_size = 0x1000;
    uint32_t rw_base = 0xFFFFFFFFu;
    uint32_t clock_hz = 0;
    uint32_t target_core = 0;
    uint32_t abi_flags = 1;
    uint32_t phase_flags = 0x07;
};

DriverSettings load_driver_settings();
bool save_driver_settings(const DriverSettings &settings);
bool show_driver_settings();
bool ensure_relay_helper_running(uint32_t wait_ms = 8000);
std::string relay_status_text();
std::string driver_settings_path();

} // namespace esp_dap