#pragma once

#include "driver/gpio.h"
#include "driver/uart.h"

namespace board_config {

constexpr gpio_num_t kSwclkPin = GPIO_NUM_7;
constexpr gpio_num_t kSwdInputPin = GPIO_NUM_5;
constexpr gpio_num_t kSwdOutputPin = GPIO_NUM_6;
// SN74LVC1T45 (U5) direction control for SWDIO: 1 = A->B (ESP32->Target), 0 = B->A (Target->ESP32).
constexpr gpio_num_t kSwdDirPin = GPIO_NUM_9;
constexpr gpio_num_t kNrstPin = GPIO_NUM_3;
constexpr gpio_num_t kLedRedPin = GPIO_NUM_38;
constexpr gpio_num_t kLedGreenPin = GPIO_NUM_21;
constexpr gpio_num_t kWs2812Pin = GPIO_NUM_10;
constexpr uart_port_t kBridgeUart = UART_NUM_1;
constexpr gpio_num_t kBridgeTxPin = GPIO_NUM_17;
constexpr gpio_num_t kBridgeRxPin = GPIO_NUM_18;
constexpr int kBridgeDefaultBaudRate = 115200;
constexpr const char *kUsbMountPath = "/usb";
constexpr const char *kUsbLedConfigFile = "/usb/led.txt";
constexpr const char *kUsbStatusFile = "/usb/DETAILS.TXT";
constexpr const char *kUsbErrorFile = "/usb/FAIL.TXT";
constexpr const char *kUsbIndexFile = "/usb/INDEX.HTM";
constexpr const char *kMscPartitionLabel = "mscfat";

constexpr uint16_t kCmsisDapReportSize = 64;
constexpr uint16_t kUsbVendorId = APP_USB_VID;
constexpr uint16_t kUsbProductId = APP_USB_PID;

void configure_swd_gpio();
void configure_led_gpio();
void set_led_red(bool on);
void set_led_green(bool on);

// Activity state for LED indication
enum class ActivityState {
    kIdle,        // No activity
    kProgramming, // Flash programming in progress
    kDebugging,   // CMSIS-DAP debug session active
};

struct ActivitySnapshot {
    ActivityState state;
    bool error_active;
};

void set_activity_state(ActivityState state);
ActivitySnapshot get_activity_snapshot();
ActivityState get_activity_state();
void notify_error(uint32_t hold_ms = 8000);
void clear_error();
bool is_error_active();

} // namespace board_config
