#include "app_main.h"

#include "board_config.h"
#include "cmsis_dap.h"
#include "esp_check.h"
#include "esp_log.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "tinyusb.h"
#include "tusb.h"
#include "usb_cdc_bridge.h"
#include "usb_descriptors.h"
#include "usb_msc_volume.h"
#include "wifi_debug.h"
#include "ws2812_status.h"

namespace {
const char *kTag = "app_main";
const char *kVersion = "2.0.0";

void update_leds()
{
    static uint32_t tick_cnt = 0;
    static bool green_blink_state = false;
    const auto activity = board_config::get_activity_snapshot();
    ws2812_status::tick(static_cast<uint32_t>(esp_timer_get_time() / 1000LL), activity);

    ++tick_cnt;
    if (activity.state != board_config::ActivityState::kIdle ||
        cmsis_dap::is_connected() ||
        cmsis_dap::is_dap_active_recent(180)) {
        const bool phase = ((tick_cnt / 3U) % 2U) == 0U;
        board_config::set_led_red(phase);
        board_config::set_led_green(!phase);
    } else {
        board_config::set_led_red(true);
        if (wifi_debug::is_connected()) {
            if ((tick_cnt % 12U) == 0U) {
                green_blink_state = !green_blink_state;
                board_config::set_led_green(green_blink_state);
            }
        } else {
            board_config::set_led_green(false);
        }
    }
}

void led_task(void *)
{
    while (true) {
        update_leds();
        vTaskDelay(pdMS_TO_TICKS(40));
    }
}
} // namespace

extern "C" void app_main(void)
{
    ESP_LOGI(kTag, "Starting ESP32-S3 DAPLink v%s", kVersion);

    board_config::configure_swd_gpio();
    board_config::configure_led_gpio();
    ESP_ERROR_CHECK(tinyusb_driver_install(usb_descriptors::config()));
    ESP_ERROR_CHECK(usb_cdc_bridge::init());
    ESP_ERROR_CHECK(usb_msc_volume::init());
    ESP_ERROR_CHECK(cmsis_dap::init());

    // Load standalone /usb/led.txt (auto-creates default template if missing) and start WS2812B RMT LED.
    ws2812_status::load_or_create_config_file();

    // Read /usb/wifi.txt and start Wi-Fi + Tailcat if configured.
    ESP_ERROR_CHECK(wifi_debug::init());

    // Initialize WS2812B-2020 hardware RMT status LED on GPIO10.
    if (ws2812_status::init() != ESP_OK) {
        ESP_LOGW(kTag, "WS2812B status LED init failed; continuing with discrete LEDs");
    }

    // Offline programming blocks the main task on core 0 throughout the SWD transfer.
    const bool leds_started = xTaskCreatePinnedToCore(led_task, "status_led", 3072,
                                                      nullptr, 2, nullptr, 1) == pdPASS;
    if (!leds_started) {
        ESP_LOGW(kTag, "LED task creation failed; updating LEDs in main loop");
    }

    uint32_t tick_cnt = 0;
    while (true) {
        if ((tick_cnt++ % 2U) == 0U) {
            usb_msc_volume::scan_and_process_once();
        }
        cmsis_dap::poll();
        if (!leds_started) {
            update_leds();
        }

        vTaskDelay(pdMS_TO_TICKS(40));
    }
}
