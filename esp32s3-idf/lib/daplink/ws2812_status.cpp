#include "ws2812_status.h"

#include <atomic>
#include <cctype>
#include <cstdio>
#include <cstdlib>
#include <cstring>

#include "board_config.h"
#include "cmsis_dap.h"
#include "dap_mux_server.h"
#include "driver/rmt_common.h"
#include "driver/rmt_encoder.h"
#include "driver/rmt_tx.h"
#include "esp_check.h"
#include "esp_log.h"
#include "usb_msc_volume.h"
#include "wifi_debug.h"

namespace ws2812_status {

namespace {

const char *kTag = "ws2812";

// 10 MHz RMT clock -> 1 tick = 100 ns.
// WS2812B-2020 timing: T0H=300ns, T0L=900ns; T1H=900ns, T1L=300ns; Reset >= 280us.
constexpr uint32_t kRmtResolutionHz = 10000000;

Config g_cfg{};
std::atomic<State> g_state{State::kUsbIdle};
rmt_channel_handle_t g_rmt_chan = nullptr;
rmt_encoder_handle_t g_bytes_encoder = nullptr;
bool g_ready = false;

// Persistent 3-byte GRB DMA/RMT payload buffer in internal SRAM.
uint8_t g_grb_payload[3] = {0, 0, 0};
uint32_t g_last_sent_grb = 0xFFFFFFFFUL;

int hex_nibble(char c)
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return 10 + (c - 'a');
    if (c >= 'A' && c <= 'F') return 10 + (c - 'A');
    return -1;
}

const char *trim_left(const char *s)
{
    while (*s == ' ' || *s == '\t') {
        ++s;
    }
    return s;
}

// Smooth triangular wave in [min_permille, max_permille] over period_ms (0..1000 scale).
uint32_t triangle_wave_permille(uint32_t now_ms, uint32_t period_ms,
                                uint32_t min_permille, uint32_t max_permille)
{
    if (period_ms == 0 || max_permille <= min_permille) {
        return max_permille;
    }
    const uint32_t half = period_ms / 2;
    const uint32_t phase = now_ms % period_ms;
    const uint32_t pos = (phase < half) ? phase : (period_ms - phase);
    // Slight quadratic ease-in-out for natural breathing feel on WS2812B
    const uint32_t lin = (pos * 1000U) / (half ? half : 1U);
    const uint32_t eased = (lin * lin) / 1000U;
    return min_permille + ((max_permille - min_permille) * eased) / 1000U;
}

State resolve_state(board_config::ActivitySnapshot activity)
{
    if (activity.error_active) {
        return State::kError;
    }
    if (activity.state == board_config::ActivityState::kProgramming) {
        return State::kProgramming;
    }
    if (cmsis_dap::is_connected() || cmsis_dap::is_dap_active_recent(220)) {
        return State::kDebugging;
    }
    if (dap_mux_server::is_client_connected()) {
        return State::kClientLinked;
    }
    if (wifi_debug::is_configured()) {
        const bool net_ready = wifi_debug::is_connected() &&
                               (!wifi_debug::is_tailcat_enabled() || wifi_debug::is_tailcat_ready());
        return net_ready ? State::kWirelessReady : State::kWifiConnecting;
    }
    return State::kUsbIdle;
}

void transmit_rgb_scaled(uint32_t rgb, uint32_t effect_permille)
{
    if (!g_ready || g_rmt_chan == nullptr || g_bytes_encoder == nullptr) {
        return;
    }

    uint32_t total_permille = (static_cast<uint32_t>(g_cfg.brightness) * effect_permille) / 100U;
    if (total_permille > 1000U) {
        total_permille = 1000U;
    }

    uint8_t r = static_cast<uint8_t>((((rgb >> 16) & 0xFFU) * total_permille + 500U) / 1000U);
    uint8_t g = static_cast<uint8_t>((((rgb >> 8) & 0xFFU) * total_permille + 500U) / 1000U);
    uint8_t b = static_cast<uint8_t>(((rgb & 0xFFU) * total_permille + 500U) / 1000U);

    // Ensure non-zero colors stay minimally visible at low brightness (>0) when effect > 0
    if (g_cfg.brightness > 0 && effect_permille >= 100U && rgb != 0 && r == 0 && g == 0 && b == 0) {
        if (((rgb >> 16) & 0xFFU) >= ((rgb >> 8) & 0xFFU) && ((rgb >> 16) & 0xFFU) >= (rgb & 0xFFU)) {
            r = 1;
        } else if (((rgb >> 8) & 0xFFU) >= (rgb & 0xFFU)) {
            g = 1;
        } else {
            b = 1;
        }
    }

    const uint32_t packed_grb = (static_cast<uint32_t>(g) << 16) |
                                (static_cast<uint32_t>(r) << 8) |
                                static_cast<uint32_t>(b);
    if (packed_grb == g_last_sent_grb) {
        return;
    }

    if (rmt_tx_wait_all_done(g_rmt_chan, 5) != ESP_OK) {
        return;
    }
    g_grb_payload[0] = g;
    g_grb_payload[1] = r;
    g_grb_payload[2] = b;

    const rmt_transmit_config_t tx_cfg = {
        .loop_count = 0,
        .flags = {
            .eot_level = 0,
            .queue_nonblocking = 1,
        },
    };
    if (rmt_transmit(g_rmt_chan, g_bytes_encoder, g_grb_payload, sizeof(g_grb_payload), &tx_cfg) == ESP_OK) {
        g_last_sent_grb = packed_grb;
    }
}

} // namespace

void reset_defaults()
{
    g_cfg = Config{};
}

bool parse_hex_rgb(const char *text, uint32_t *out_rgb)
{
    if (text == nullptr || out_rgb == nullptr) {
        return false;
    }
    const char *p = trim_left(text);
    if (*p == '#') {
        ++p;
    } else if (p[0] == '0' && (p[1] == 'x' || p[1] == 'X')) {
        p += 2;
    }

    size_t hex_len = 0;
    while (hex_nibble(p[hex_len]) >= 0) {
        ++hex_len;
    }
    const char *rest = trim_left(p + hex_len);
    if (*rest != '\0' && *rest != '\r' && *rest != '\n') {
        return false;
    }

    if (hex_len == 6) {
        uint32_t v = 0;
        for (size_t i = 0; i < 6; ++i) {
            v = (v << 4) | static_cast<uint32_t>(hex_nibble(p[i]));
        }
        *out_rgb = v;
        return true;
    }
    if (hex_len == 3) {
        const uint32_t r = static_cast<uint32_t>(hex_nibble(p[0]));
        const uint32_t g = static_cast<uint32_t>(hex_nibble(p[1]));
        const uint32_t b = static_cast<uint32_t>(hex_nibble(p[2]));
        *out_rgb = ((r * 0x11U) << 16) | ((g * 0x11U) << 8) | (b * 0x11U);
        return true;
    }
    return false;
}

bool apply_config_line(const char *line)
{
    if (line == nullptr) {
        return false;
    }
    line = trim_left(line);
    // Support both clean keys in led.txt (brightness=, usb=, ...) and led_* prefixed aliases.
    if (std::strncmp(line, "led_", 4) == 0) {
        line += 4;
    }
    if (std::strncmp(line, "brightness=", 11) == 0) {
        const char *val = trim_left(line + 11);
        if (*val != '\0') {
            int pct = std::atoi(val);
            if (pct < 0) pct = 0;
            if (pct > 100) pct = 100;
            g_cfg.brightness = static_cast<uint8_t>(pct);
        }
        return true;
    }

    struct ColorField {
        const char *prefix;
        size_t prefix_len;
        uint32_t *dst;
    };
    const ColorField fields[] = {
        {"usb=",    4, &g_cfg.color_usb},
        {"wifi=",   5, &g_cfg.color_wifi},
        {"ready=",  6, &g_cfg.color_ready},
        {"linked=", 7, &g_cfg.color_linked},
        {"debug=",  6, &g_cfg.color_debug},
        {"prog=",   5, &g_cfg.color_prog},
        {"error=",  6, &g_cfg.color_error},
    };
    for (const auto &f : fields) {
        if (std::strncmp(line, f.prefix, f.prefix_len) == 0) {
            uint32_t parsed = 0;
            if (parse_hex_rgb(line + f.prefix_len, &parsed)) {
                *f.dst = parsed;
            } else {
                ESP_LOGW(kTag, "Ignoring invalid color value for %.*s in led.txt",
                         static_cast<int>(f.prefix_len - 1), f.prefix);
            }
            return true;
        }
    }
    return false;
}

namespace {

void load_or_create_led_file_cb(void *ctx)
{
    (void)ctx;
    reset_defaults();

    FILE *f = std::fopen(board_config::kUsbLedConfigFile, "r");
    if (f != nullptr) {
        char line[160];
        while (std::fgets(line, sizeof(line), f)) {
            size_t len = std::strlen(line);
            while (len > 0 && (line[len - 1] == '\n' || line[len - 1] == '\r')) {
                line[--len] = '\0';
            }
            char *p = line;
            if (len >= 3 &&
                static_cast<uint8_t>(p[0]) == 0xEF &&
                static_cast<uint8_t>(p[1]) == 0xBB &&
                static_cast<uint8_t>(p[2]) == 0xBF) {
                p += 3;
            }
            p = const_cast<char *>(trim_left(p));
            if (*p == '\0' || *p == '#') {
                continue;
            }
            apply_config_line(p);
        }
        std::fclose(f);
        ESP_LOGI(kTag, "Loaded %s (brightness=%u%%)",
                 board_config::kUsbLedConfigFile,
                 static_cast<unsigned>(g_cfg.brightness));
        return;
    }

    // Auto-create default self-documented /usb/led.txt once if absent.
    FILE *wf = std::fopen(board_config::kUsbLedConfigFile, "w");
    if (wf == nullptr) {
        ESP_LOGW(kTag, "Could not create default %s", board_config::kUsbLedConfigFile);
        return;
    }
    std::fprintf(wf,
                 "# ESP32-S3 DAPLink WS2812B 状态灯配置文件 (修改保存后按 RESET 键生效)\r\n"
                 "# 全局亮度: 0~100 (0 = 关闭状态灯，默认 25)\r\n"
                 "brightness=%u\r\n"
                 "\r\n"
                 "# 各运行状态 RGB 颜色 (#RRGGBB)\r\n"
                 "usb=#%06lX\r\n"
                 "wifi=#%06lX\r\n"
                 "ready=#%06lX\r\n"
                 "linked=#%06lX\r\n"
                 "debug=#%06lX\r\n"
                 "prog=#%06lX\r\n"
                 "error=#%06lX\r\n",
                 static_cast<unsigned>(g_cfg.brightness),
                 static_cast<unsigned long>(g_cfg.color_usb),
                 static_cast<unsigned long>(g_cfg.color_wifi),
                 static_cast<unsigned long>(g_cfg.color_ready),
                 static_cast<unsigned long>(g_cfg.color_linked),
                 static_cast<unsigned long>(g_cfg.color_debug),
                 static_cast<unsigned long>(g_cfg.color_prog),
                 static_cast<unsigned long>(g_cfg.color_error));
    std::fflush(wf);
    std::fclose(wf);
    ESP_LOGI(kTag, "Created default %s", board_config::kUsbLedConfigFile);
}

} // namespace

void load_or_create_config_file()
{
    usb_msc_volume::with_app_mount(load_or_create_led_file_cb, nullptr);
}

const Config &get_config()
{
    return g_cfg;
}

esp_err_t init()
{
    if (g_ready) {
        return ESP_OK;
    }

    const rmt_tx_channel_config_t chan_cfg = {
        .gpio_num = board_config::kWs2812Pin,
        .clk_src = RMT_CLK_SRC_DEFAULT,
        .resolution_hz = kRmtResolutionHz,
        .mem_block_symbols = 64,
        .trans_queue_depth = 2,
        .intr_priority = 0,
        .flags = {
            .invert_out = 0,
            .with_dma = 0,
            .io_loop_back = 0,
            .io_od_mode = 0,
            .allow_pd = 0,
        },
    };
    ESP_RETURN_ON_ERROR(rmt_new_tx_channel(&chan_cfg, &g_rmt_chan), kTag, "rmt_new_tx_channel failed");

    rmt_bytes_encoder_config_t enc_cfg = {};
    enc_cfg.bit0.duration0 = 3; // 300 ns HIGH
    enc_cfg.bit0.level0 = 1;
    enc_cfg.bit0.duration1 = 9; // 900 ns LOW
    enc_cfg.bit0.level1 = 0;
    enc_cfg.bit1.duration0 = 9; // 900 ns HIGH
    enc_cfg.bit1.level0 = 1;
    enc_cfg.bit1.duration1 = 3; // 300 ns LOW
    enc_cfg.bit1.level1 = 0;
    enc_cfg.flags.msb_first = 1;

    esp_err_t err = rmt_new_bytes_encoder(&enc_cfg, &g_bytes_encoder);
    if (err != ESP_OK) {
        rmt_del_channel(g_rmt_chan);
        g_rmt_chan = nullptr;
        return err;
    }

    err = rmt_enable(g_rmt_chan);
    if (err != ESP_OK) {
        rmt_del_encoder(g_bytes_encoder);
        rmt_del_channel(g_rmt_chan);
        g_bytes_encoder = nullptr;
        g_rmt_chan = nullptr;
        return err;
    }

    g_ready = true;
    g_last_sent_grb = 0xFFFFFFFFUL;
    ESP_LOGI(kTag, "WS2812B RMT ready on GPIO%d (brightness=%u%%)",
             static_cast<int>(board_config::kWs2812Pin),
             static_cast<unsigned>(g_cfg.brightness));
    tick(0);
    return ESP_OK;
}

void tick(uint32_t now_ms, board_config::ActivitySnapshot activity)
{
    const State state = resolve_state(activity);
    g_state.store(state, std::memory_order_relaxed);
    uint32_t rgb = g_cfg.color_usb;
    uint32_t effect_permille = 1000U;

    switch (state) {
    case State::kError: {
        rgb = g_cfg.color_error;
        // Double-flash error pattern over 800 ms cycle
        const uint32_t ph = now_ms % 800U;
        const bool on = (ph < 120U) || (ph >= 220U && ph < 340U);
        effect_permille = on ? 1000U : 40U;
        break;
    }
    case State::kProgramming: {
        rgb = g_cfg.color_prog;
        // Fast programming pulse (160 ms cycle)
        effect_permille = ((now_ms % 160U) < 90U) ? 1000U : 200U;
        break;
    }
    case State::kDebugging: {
        rgb = g_cfg.color_debug;
        if (cmsis_dap::is_dap_active_recent(160)) {
            // Crisp high-frequency data shimmer during live SWD transfers
            effect_permille = ((now_ms % 120U) < 65U) ? 1000U : 260U;
        } else {
            // Steady debug-connected glow while halted / idle in IDE
            effect_permille = 880U;
        }
        break;
    }
    case State::kClientLinked: {
        rgb = g_cfg.color_linked;
        effect_permille = 1000U;
        break;
    }
    case State::kWirelessReady: {
        rgb = g_cfg.color_ready;
        // Calm slow breathing (3.2 s period, 22%..100%)
        effect_permille = triangle_wave_permille(now_ms, 3200U, 220U, 1000U);
        break;
    }
    case State::kWifiConnecting: {
        rgb = g_cfg.color_wifi;
        // Medium connecting pulse (1.4 s period, 10%..100%)
        effect_permille = triangle_wave_permille(now_ms, 1400U, 100U, 1000U);
        break;
    }
    case State::kUsbIdle:
    default: {
        rgb = g_cfg.color_usb;
        effect_permille = 720U;
        break;
    }
    }

    transmit_rgb_scaled(rgb, effect_permille);
}

State current_state()
{
    return g_state.load(std::memory_order_relaxed);
}

} // namespace ws2812_status
