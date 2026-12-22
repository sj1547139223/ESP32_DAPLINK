#pragma once

#include <cstdint>
#include "esp_err.h"

namespace usb_cdc_bridge {

esp_err_t init();
void task();

// Only the MUX socket owner changes virtual CDC ownership and coding.
bool set_virtual_uart(bool enabled);
bool set_virtual_line_coding(uint32_t baud, uint8_t stop_bits, uint8_t parity, uint8_t data_bits);

// Write WiFi connection info (IP + code) to CDC if terminal is open.
void print_wifi_info();

} // namespace usb_cdc_bridge
