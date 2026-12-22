#include "board_config.h"

#include "esp_check.h"
#include "esp_rom_sys.h"
#include "esp_timer.h"
#include "freertos/FreeRTOS.h"

namespace board_config {

void configure_swd_gpio()
{
    ESP_ERROR_CHECK(gpio_set_direction(kSwdOutputPin, GPIO_MODE_DISABLE));
    ESP_ERROR_CHECK(gpio_set_level(kSwdOutputPin, 1));
    ESP_ERROR_CHECK(gpio_set_level(kSwclkPin, 1));
    ESP_ERROR_CHECK(gpio_set_level(kSwdDirPin, 1));
    ESP_ERROR_CHECK(gpio_set_level(kNrstPin, 1));

    gpio_config_t out_cfg = {
        .pin_bit_mask = (1ULL << kSwclkPin) | (1ULL << kSwdDirPin),
        .mode = GPIO_MODE_OUTPUT,
        .pull_up_en = GPIO_PULLUP_DISABLE,
        .pull_down_en = GPIO_PULLDOWN_DISABLE,
        .intr_type = GPIO_INTR_DISABLE,
    };
    ESP_ERROR_CHECK(gpio_config(&out_cfg));

    // As in swd_out_enable(), let U5 release port A after DIR rises (~25 ns).
    esp_rom_delay_us(1);
    out_cfg.pin_bit_mask = 1ULL << kSwdOutputPin;
    ESP_ERROR_CHECK(gpio_config(&out_cfg));

    const gpio_config_t in_cfg = {
        .pin_bit_mask = (1ULL << kSwdInputPin),
        .mode = GPIO_MODE_INPUT,
        .pull_up_en = GPIO_PULLUP_ENABLE,
        .pull_down_en = GPIO_PULLDOWN_DISABLE,
        .intr_type = GPIO_INTR_DISABLE,
    };
    ESP_ERROR_CHECK(gpio_config(&in_cfg));

    // nRST: open-drain output, idle HIGH (deasserted)
    const gpio_config_t nrst_cfg = {
        .pin_bit_mask = (1ULL << kNrstPin),
        .mode = GPIO_MODE_INPUT_OUTPUT_OD,
        .pull_up_en = GPIO_PULLUP_ENABLE,
        .pull_down_en = GPIO_PULLDOWN_DISABLE,
        .intr_type = GPIO_INTR_DISABLE,
    };
    ESP_ERROR_CHECK(gpio_config(&nrst_cfg));
}

void configure_led_gpio()
{
    ESP_ERROR_CHECK(gpio_set_level(kLedRedPin, 1));
    ESP_ERROR_CHECK(gpio_set_level(kLedGreenPin, 1));
    const gpio_config_t led_cfg = {
        .pin_bit_mask = (1ULL << kLedRedPin) | (1ULL << kLedGreenPin),
        .mode = GPIO_MODE_OUTPUT,
        .pull_up_en = GPIO_PULLUP_DISABLE,
        .pull_down_en = GPIO_PULLDOWN_DISABLE,
        .intr_type = GPIO_INTR_DISABLE,
    };
    ESP_ERROR_CHECK(gpio_config(&led_cfg));
}

void set_led_red(bool on)
{
    gpio_set_level(kLedRedPin, on ? 0 : 1);  // active-low
}

void set_led_green(bool on)
{
    gpio_set_level(kLedGreenPin, on ? 0 : 1);  // active-low
}

static portMUX_TYPE s_activity_lock = portMUX_INITIALIZER_UNLOCKED;
static ActivityState s_activity_state = ActivityState::kIdle;
static int64_t s_error_until_us = 0;

void set_activity_state(ActivityState state)
{
    portENTER_CRITICAL(&s_activity_lock);
    s_activity_state = state;
    if (state == ActivityState::kProgramming || state == ActivityState::kDebugging) {
        s_error_until_us = 0;
    }
    portEXIT_CRITICAL(&s_activity_lock);
}

ActivitySnapshot get_activity_snapshot()
{
    portENTER_CRITICAL(&s_activity_lock);
    const ActivitySnapshot snapshot{s_activity_state, s_error_until_us > esp_timer_get_time()};
    portEXIT_CRITICAL(&s_activity_lock);
    return snapshot;
}

ActivityState get_activity_state()
{
    return get_activity_snapshot().state;
}

void notify_error(uint32_t hold_ms)
{
    portENTER_CRITICAL(&s_activity_lock);
    s_error_until_us = esp_timer_get_time() + static_cast<int64_t>(hold_ms) * 1000LL;
    portEXIT_CRITICAL(&s_activity_lock);
}

void clear_error()
{
    portENTER_CRITICAL(&s_activity_lock);
    s_error_until_us = 0;
    portEXIT_CRITICAL(&s_activity_lock);
}

bool is_error_active()
{
    return get_activity_snapshot().error_active;
}

} // namespace board_config
