#pragma once

#include <cstddef>
#include <cstdint>

#include "esp_err.h"

namespace target_debug {

struct ConnectInfo {
    uint32_t dpidr = 0;
};

esp_err_t connect(ConnectInfo &info);
esp_err_t disconnect();
esp_err_t reset(bool halt_after_reset);
esp_err_t halt(uint32_t timeout_ms = 250);
esp_err_t run();
esp_err_t step(uint32_t timeout_ms = 250);
esp_err_t read_state(uint32_t &dhcsr);

esp_err_t read_memory(uint32_t address, uint8_t *data, size_t length);
esp_err_t write_memory(uint32_t address, const uint8_t *data, size_t length);
esp_err_t read_core_register(uint8_t reg, uint32_t &value);
esp_err_t write_core_register(uint8_t reg, uint32_t value);
esp_err_t set_breakpoint(uint8_t slot, uint32_t address);
esp_err_t clear_breakpoint(uint8_t slot);
esp_err_t breakpoint_count(uint8_t &count);

esp_err_t wait32(uint32_t address, uint32_t mask, uint32_t expected,
                 uint32_t timeout_ms, uint32_t poll_interval_us,
                 uint32_t &last_value);

} // namespace target_debug
