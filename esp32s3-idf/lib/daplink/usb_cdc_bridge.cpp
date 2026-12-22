#include "usb_cdc_bridge.h"

#include <cstring>
#include <cstdio>
#include <mutex>

#include "board_config.h"
#include "dap_mux_server.h"
#include "driver/uart.h"
#include "esp_check.h"
#include "esp_attr.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_private/panic_internal.h"
#include "esp_rom_sys.h"
#include "esp_system.h"
#include "esp_timer.h"
#include "rom/rtc.h"
#include "soc/rtc_cntl_reg.h"
#include "xtensa_context.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "tinyusb_cdc_acm.h"
#include "wifi_debug.h"
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
#include "tailcat_esp.h"
#endif

namespace {

constexpr size_t kUsbRxBufferSize = 128;
constexpr size_t kUartRxBufferSize = 256;
constexpr size_t kTaskDelayMs = 10;

const char *kTag = "usb_cdc_bridge";
TaskHandle_t g_task_handle = nullptr;
std::mutex g_uart_mutex;
bool g_virtual_uart = false;
bool g_dtr = false;
volatile bool g_info_printed = false;
volatile bool g_print_info_pending = false;
volatile bool g_enter_download_pending = false;
uint32_t g_usb_cdc_baud = board_config::kBridgeDefaultBaudRate;

constexpr uart_config_t kDefaultCoding = {
    .baud_rate = board_config::kBridgeDefaultBaudRate,
    .data_bits = UART_DATA_8_BITS,
    .parity = UART_PARITY_DISABLE,
    .stop_bits = UART_STOP_BITS_1,
    .flow_ctrl = UART_HW_FLOWCTRL_DISABLE,
    .rx_flow_ctrl_thresh = 0,
    .source_clk = UART_SCLK_DEFAULT,
    .flags = {},
};
uart_config_t g_wired_coding = kDefaultCoding;
uart_config_t g_virtual_coding = kDefaultCoding;

struct RtcDiagRecord {
    uint32_t magic;
    uint32_t boot_count;
    uint32_t live_uptime_ms;
    uint32_t prev_uptime_ms;
    uint32_t reset_reason;
    uint32_t rtc_c0;
    uint32_t rtc_c1;
    uint32_t panic_count;
    uint32_t panic_core;
    uint32_t panic_exc;
    uint32_t panic_pc;
    uint32_t panic_a0;
    uint32_t panic_cause;
    uint32_t panic_vaddr;
    uint32_t panic_up_ms;
    char panic_task[20];
    char panic_msg[96];
};

RTC_NOINIT_ATTR RtcDiagRecord g_rtc_diag;
constexpr uint32_t kRtcDiagMagic = 0x52544332UL;

void init_rtc_diag_on_boot()
{
    if (g_rtc_diag.magic != kRtcDiagMagic) {
        memset(&g_rtc_diag, 0, sizeof(g_rtc_diag));
        g_rtc_diag.magic = kRtcDiagMagic;
    } else {
        g_rtc_diag.prev_uptime_ms = g_rtc_diag.live_uptime_ms;
    }
    g_rtc_diag.boot_count++;
    g_rtc_diag.live_uptime_ms = 0;
    g_rtc_diag.reset_reason = static_cast<uint32_t>(esp_reset_reason());
    g_rtc_diag.rtc_c0 = static_cast<uint32_t>(rtc_get_reset_reason(0));
    g_rtc_diag.rtc_c1 = static_cast<uint32_t>(rtc_get_reset_reason(1));
}

} // namespace

extern "C" void __real_esp_panic_handler(panic_info_t *info);
extern "C" void __wrap_esp_panic_handler(panic_info_t *info)
{
    if (g_rtc_diag.magic != kRtcDiagMagic) {
        memset(&g_rtc_diag, 0, sizeof(g_rtc_diag));
        g_rtc_diag.magic = kRtcDiagMagic;
    }
    g_rtc_diag.panic_count++;
    g_rtc_diag.panic_up_ms = static_cast<uint32_t>(esp_timer_get_time() / 1000LL);
    if (info) {
        g_rtc_diag.panic_core = static_cast<uint32_t>(info->core);
        g_rtc_diag.panic_exc = static_cast<uint32_t>(info->exception);
        g_rtc_diag.panic_pc = static_cast<uint32_t>(reinterpret_cast<uintptr_t>(info->addr));
        if (info->frame) {
            const auto *f = reinterpret_cast<const XtExcFrame *>(info->frame);
            if (g_rtc_diag.panic_pc == 0) {
                g_rtc_diag.panic_pc = static_cast<uint32_t>(f->pc);
            }
            g_rtc_diag.panic_a0 = static_cast<uint32_t>(f->a0);
            g_rtc_diag.panic_cause = static_cast<uint32_t>(f->exccause);
            g_rtc_diag.panic_vaddr = static_cast<uint32_t>(f->excvaddr);
        }
        const char *src = nullptr;
        if (g_panic_abort && g_panic_abort_details) {
            src = g_panic_abort_details;
        } else if (info->reason) {
            src = info->reason;
        } else if (info->description) {
            src = info->description;
        }
        if (src) {
            size_t i = 0;
            while (src[i] != '\0' && i + 1 < sizeof(g_rtc_diag.panic_msg)) {
                g_rtc_diag.panic_msg[i] = src[i];
                ++i;
            }
            g_rtc_diag.panic_msg[i] = '\0';
        }
    }
    TaskHandle_t cur = xTaskGetCurrentTaskHandle();
    const char *tname = cur ? pcTaskGetName(cur) : "none";
    if (tname) {
        size_t i = 0;
        while (tname[i] != '\0' && i + 1 < sizeof(g_rtc_diag.panic_task)) {
            g_rtc_diag.panic_task[i] = tname[i];
            ++i;
        }
        g_rtc_diag.panic_task[i] = '\0';
    }
    __real_esp_panic_handler(info);
}

namespace {

bool update_coding(bool wireless, uint32_t baud, uint8_t stop_bits, uint8_t parity, uint8_t data_bits)
{
    // CDC uses 1.5 stop bits with five data bits, and two with six to eight.
    if (baud < 300 || baud > 4000000 || data_bits < 5 || data_bits > 8 ||
        parity > 2 || stop_bits > 2 || (stop_bits == 1 && data_bits != 5) ||
        (stop_bits == 2 && data_bits == 5)) {
        return false;
    }
    constexpr uart_word_length_t bits[] = {UART_DATA_5_BITS, UART_DATA_6_BITS, UART_DATA_7_BITS, UART_DATA_8_BITS};
    constexpr uart_parity_t parities[] = {UART_PARITY_DISABLE, UART_PARITY_ODD, UART_PARITY_EVEN};
    constexpr uart_stop_bits_t stops[] = {UART_STOP_BITS_1, UART_STOP_BITS_1_5, UART_STOP_BITS_2};
    uart_config_t cfg = kDefaultCoding;
    cfg.baud_rate = static_cast<int>(baud);
    cfg.data_bits = bits[data_bits - 5];
    cfg.parity = parities[parity];
    cfg.stop_bits = stops[stop_bits];

    std::lock_guard<std::mutex> lock(g_uart_mutex);
    if (wireless == g_virtual_uart && uart_param_config(board_config::kBridgeUart, &cfg) != ESP_OK) {
        return false;
    }
    (wireless ? g_virtual_coding : g_wired_coding) = cfg;
    return true;
}

void cdc_rx_callback(int itf, cdcacm_event_t *event)
{
    (void)event;
    uint8_t buffer[kUsbRxBufferSize];
    size_t rx_size = 0;
    const tinyusb_cdcacm_itf_t port = static_cast<tinyusb_cdcacm_itf_t>(itf);
    if (tinyusb_cdcacm_read(port, buffer, sizeof(buffer), &rx_size) == ESP_OK && rx_size > 0) {
        std::lock_guard<std::mutex> lock(g_uart_mutex);
        if (!g_virtual_uart) {
            uart_write_bytes(board_config::kBridgeUart, buffer, rx_size);
        }
    }
}

void cdc_line_coding_changed_callback(int itf, cdcacm_event_t *event)
{
    (void)itf;
    const auto *coding = event->line_coding_changed_data.p_line_coding;
    if (!coding) return;
    g_usb_cdc_baud = coding->bit_rate;
    // The wired 1200-bps touch arms the bootloader without reconfiguring UART.
    if (coding->bit_rate != 1200 &&
        !update_coding(false, coding->bit_rate, coding->stop_bits, coding->parity, coding->data_bits)) {
        ESP_LOGW(kTag, "Invalid or unsupported wired CDC line coding");
    }
}

void cdc_line_state_changed_callback(int itf, cdcacm_event_t *event)
{
    (void)itf;
    bool dtr = event->line_state_changed_data.dtr;
    if (g_dtr && !dtr && g_usb_cdc_baud == 1200) {
        g_enter_download_pending = true;
    } else if (!g_dtr && dtr) {
        g_print_info_pending = true;
    }
    g_dtr = dtr;
}

void task_entry(void *)
{
    uint8_t uart_buffer[kUartRxBufferSize];
    while (true) {
        g_rtc_diag.live_uptime_ms = static_cast<uint32_t>(esp_timer_get_time() / 1000LL);
        if (g_enter_download_pending) {
            vTaskDelay(pdMS_TO_TICKS(60));
            REG_SET_BIT(RTC_CNTL_OPTION1_REG, RTC_CNTL_FORCE_DOWNLOAD_BOOT);
            esp_restart();
        }
        // Deferred print of WiFi info (triggered by DTR or WiFi connect)
        if (g_print_info_pending) {
            g_print_info_pending = false;
            // Small delay to let USB host start polling
            vTaskDelay(pdMS_TO_TICKS(100));
            if (wifi_debug::is_configured()) {
                const char *code = wifi_debug::get_device_code();
                const char *ip = wifi_debug::get_ip_str();
                const char *invite = wifi_debug::get_tailcat_invite();
                /* Single CDC writer. Keep the complete status line off the task stack. */
                static char msg[1664];
                static char tc_diag[768];
                static char rst_diag[256];
                char mux_diag[128] = {};
                dap_mux_server::format_diag(mux_diag, sizeof(mux_diag));
                snprintf(rst_diag, sizeof(rst_diag),
                         "rst[b=%lu r=%lu c=%lu/%lu up=%lu prev=%lu hp=%lu/%lu p=%lu pc=0x%08lx a0=0x%08lx ex=%lu/%lu va=0x%08lx t=%s m=%.48s]",
                         (unsigned long)g_rtc_diag.boot_count,
                         (unsigned long)g_rtc_diag.reset_reason,
                         (unsigned long)g_rtc_diag.rtc_c0,
                         (unsigned long)g_rtc_diag.rtc_c1,
                         (unsigned long)(esp_timer_get_time() / 1000LL),
                         (unsigned long)g_rtc_diag.prev_uptime_ms,
                         (unsigned long)heap_caps_get_free_size(MALLOC_CAP_INTERNAL),
                         (unsigned long)heap_caps_get_minimum_free_size(MALLOC_CAP_INTERNAL),
                         (unsigned long)g_rtc_diag.panic_count,
                         (unsigned long)g_rtc_diag.panic_pc,
                         (unsigned long)g_rtc_diag.panic_a0,
                         (unsigned long)g_rtc_diag.panic_exc,
                         (unsigned long)g_rtc_diag.panic_cause,
                         (unsigned long)g_rtc_diag.panic_vaddr,
                         g_rtc_diag.panic_task[0] ? g_rtc_diag.panic_task : "-",
                         g_rtc_diag.panic_msg[0] ? g_rtc_diag.panic_msg : "-");
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
                tailcat_esp_format_diag(tc_diag, sizeof(tc_diag));
#endif
                int len;
                if (ip[0] != '\0' && invite[0] != '\0') {
                    len = snprintf(msg, sizeof(msg),
                                   "\r\n[DAPLink] LAN: %s:3240  Code: %s\r\n[DAPLink] Tailcat (%s): %s\r\n[DAPLink] Diag: %s | %s | %s\r\n",
                                   ip, code,
                                   wifi_debug::is_tailcat_ready() ? "ready" : "connecting",
                                   invite, rst_diag, mux_diag, tc_diag);
                } else if (ip[0] != '\0') {
                    len = snprintf(msg, sizeof(msg),
                                   "\r\n[DAPLink] LAN: %s:3240  Code: %s\r\n[DAPLink] Diag: %s | %s\r\n",
                                   ip, code, rst_diag, mux_diag);
                } else {
                    len = snprintf(msg, sizeof(msg),
                                   "\r\n[DAPLink] WiFi connecting...  Code: %s | %s\r\n", code, rst_diag);
                }
                if (len > 0) {
                    if (len >= (int)sizeof(msg)) len = (int)sizeof(msg) - 1;
                    size_t offset = 0;
                    const TickType_t start = xTaskGetTickCount();
                    while (offset < (size_t)len && xTaskGetTickCount() - start < pdMS_TO_TICKS(80)) {
                        offset += tinyusb_cdcacm_write_queue(TINYUSB_CDC_ACM_0,
                                                           (const uint8_t *)msg + offset, (size_t)len - offset);
                        tinyusb_cdcacm_write_flush(TINYUSB_CDC_ACM_0, 0);
                        if (offset < (size_t)len) vTaskDelay(1);
                    }
                }
            }
        }

        int read = 0;
        {
            std::lock_guard<std::mutex> lock(g_uart_mutex);
            if (!g_virtual_uart) {
                read = uart_read_bytes(board_config::kBridgeUart, uart_buffer, sizeof(uart_buffer), 0);
            }
        }
        if (read > 0) {
            tinyusb_cdcacm_write_queue(TINYUSB_CDC_ACM_0, uart_buffer, static_cast<size_t>(read));
            tinyusb_cdcacm_write_flush(TINYUSB_CDC_ACM_0, 0);
        }
        vTaskDelay(pdMS_TO_TICKS(kTaskDelayMs));
    }
}

} // namespace

namespace usb_cdc_bridge {

esp_err_t init()
{
    init_rtc_diag_on_boot();
    ESP_RETURN_ON_ERROR(uart_driver_install(board_config::kBridgeUart, 8192, 0, 0, nullptr, 0), kTag, "uart install failed");
    ESP_RETURN_ON_ERROR(uart_param_config(board_config::kBridgeUart, &kDefaultCoding), kTag, "uart config failed");
    ESP_RETURN_ON_ERROR(uart_set_pin(board_config::kBridgeUart, board_config::kBridgeTxPin, board_config::kBridgeRxPin, UART_PIN_NO_CHANGE, UART_PIN_NO_CHANGE), kTag, "uart pin config failed");
    // UART idle level is HIGH. Keep RX biased when the target TX is
    // disconnected or high-impedance so noise is not decoded as random bytes.
    ESP_RETURN_ON_ERROR(gpio_set_pull_mode(board_config::kBridgeRxPin, GPIO_PULLUP_ONLY),
                        kTag, "uart rx pull-up config failed");

    const tinyusb_config_cdcacm_t acm_cfg = {
        .cdc_port = TINYUSB_CDC_ACM_0,
        .callback_rx = &cdc_rx_callback,
        .callback_rx_wanted_char = nullptr,
        .callback_line_state_changed = &cdc_line_state_changed_callback,
        .callback_line_coding_changed = &cdc_line_coding_changed_callback,
    };
    ESP_RETURN_ON_ERROR(tinyusb_cdcacm_init(&acm_cfg), kTag, "cdc init failed");

    if (g_task_handle == nullptr) {
        xTaskCreate(task_entry, "usb_cdc_bridge", 4096, nullptr, 5, &g_task_handle);
    }

    ESP_LOGI(kTag, "CDC bridge ready on UART1 TX=%d RX=%d", board_config::kBridgeTxPin, board_config::kBridgeRxPin);
    return ESP_OK;
}

void task()
{
}

bool set_virtual_uart(bool enabled)
{
    std::lock_guard<std::mutex> lock(g_uart_mutex);
    if (enabled == g_virtual_uart) return true;
    const auto &cfg = enabled ? g_virtual_coding : g_wired_coding;
    if (uart_param_config(board_config::kBridgeUart, &cfg) != ESP_OK) {
        ESP_LOGE(kTag, "UART ownership change failed");
        return false;
    }
    uart_flush_input(board_config::kBridgeUart);
    g_virtual_uart = enabled;
    if (!enabled) g_virtual_coding = kDefaultCoding;
    return true;
}

bool set_virtual_line_coding(uint32_t baud, uint8_t stop_bits, uint8_t parity, uint8_t data_bits)
{
    return update_coding(true, baud, stop_bits, parity, data_bits);
}

void print_wifi_info()
{
    g_print_info_pending = true;
}

} // namespace usb_cdc_bridge
