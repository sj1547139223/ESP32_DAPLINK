#include "wifi_debug.h"

#include <cstdio>
#include <cstdlib>
#include <cstring>

#include "board_config.h"
#include "dap_mux_server.h"
#include "usb_cdc_bridge.h"
#include "usb_msc_volume.h"
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
#include "tailcat_esp.h"
#endif

#include "esp_check.h"
#include "esp_event.h"
#include "esp_log.h"
#include "esp_mac.h"
#include "esp_netif.h"
#include "esp_wifi.h"
#include "freertos/FreeRTOS.h"
#include "freertos/event_groups.h"
#include "freertos/task.h"
#include "lwip/inet.h"
#include "lwip/sockets.h"
#include "nvs_flash.h"

namespace {

const char *kTag = "wifi_debug";
// Higher TX power couples into the SWD wires and corrupts transfers.
constexpr int8_t kWifiTxPowerQdbm = 34; // 8.5 dBm (unit: 0.25 dBm)

char g_ssid[33] = {};
char g_password[65] = {};
char g_device_code[16] = {};

bool g_tailcat_enabled = false;
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
tailcat_esp_config_t g_tailcat_config = {};
char g_tailcat_derp_host[128] = {};
char g_tailcat_sntp_server[64] = {};
char g_tailcat_pair_key[128] = {};
#endif

bool g_config_read_ok = false;
bool g_wifi_configured = false;
bool g_wifi_connected = false;
char g_ip_str[16] = {};
EventGroupHandle_t g_wifi_events = nullptr;
constexpr int kWifiConnectedBit = BIT0;

void read_wifi_config_cb(void *ctx)
{
    (void)ctx;
    FILE *f = fopen("/usb/wifi.txt", "r");
    if (!f) {
        ESP_LOGI(kTag, "No /usb/wifi.txt found, running in wired USB mode");
        g_config_read_ok = false;
        return;
    }

#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    tailcat_esp_config_default(&g_tailcat_config);
    bool enable_tailcat = true;
    bool valid_tailcat = true;
#endif
    char line[300];
    for (;;) {
        size_t len = 0;
        bool invalid_line = false;
        int ch;
        // Consume the entire physical line so its tail cannot become another setting.
        while ((ch = std::fgetc(f)) != EOF && ch != '\n') {
            if (ch == '\0' || len == sizeof(line) - 1) {
                invalid_line = true;
            } else {
                line[len++] = static_cast<char>(ch);
            }
        }
        if (ch == EOF && !len && !invalid_line) break;
        while (len && line[len - 1] == '\r') --len;
        line[len] = '\0';
        // Strip UTF-8 BOM on first line if present
        char *p = line;
        if (len >= 3 &&
            static_cast<uint8_t>(p[0]) == 0xEF &&
            static_cast<uint8_t>(p[1]) == 0xBB &&
            static_cast<uint8_t>(p[2]) == 0xBF) {
            p += 3;
        }
        while (*p == ' ' || *p == '\t') {
            ++p;
        }
        if (*p == '#') continue;
        if (invalid_line) {
            ESP_LOGE(kTag, "Invalid or overlong wifi.txt line");
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
            valid_tailcat = false;
#endif
            continue;
        }
        if (*p == '\0') continue;

        if (std::strncmp(p, "ssid=", 5) == 0) {
            std::strncpy(g_ssid, p + 5, sizeof(g_ssid) - 1);
        } else if (std::strncmp(p, "pass=", 5) == 0) {
            std::strncpy(g_password, p + 5, sizeof(g_password) - 1);
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
        } else if (std::strncmp(p, "tailcat=", 8) == 0) {
            enable_tailcat = (p[8] != '0' && p[8] != 'f' && p[8] != 'F');
        } else if (std::strncmp(p, "derp_host=", 10) == 0) {
            std::strncpy(g_tailcat_derp_host, p + 10, sizeof(g_tailcat_derp_host) - 1);
            if (g_tailcat_derp_host[0]) g_tailcat_config.derp_host = g_tailcat_derp_host;
        } else if (std::strncmp(p, "derp_ip=", 8) == 0) {
            struct in_addr addr = {};
            if (inet_pton(AF_INET, p + 8, &addr) == 1 && addr.s_addr != 0) {
                g_tailcat_config.derp_ipv4_nbo = addr.s_addr;
            } else {
                ESP_LOGW(kTag, "Ignoring invalid derp_ip in wifi.txt");
            }
        } else if (std::strncmp(p, "derp_port=", 10) == 0) {
            int port = std::atoi(p + 10);
            if (port > 0 && port <= 65535) {
                g_tailcat_config.derp_port = static_cast<uint16_t>(port);
            }
        } else if (std::strncmp(p, "stun_port=", 10) == 0) {
            int port = std::atoi(p + 10);
            if (p[10] && port >= 0 && port <= 65535) {
                g_tailcat_config.stun_port = static_cast<uint16_t>(port);
            }
        } else if (std::strncmp(p, "portmap=", 8) == 0) {
            const char *mode = p + 8;
            if (std::strcmp(mode, "lease") == 0) g_tailcat_config.portmap_mode = TC_PORTMAP_LEASE;
            else if (std::strcmp(mode, "discover") == 0) g_tailcat_config.portmap_mode = TC_PORTMAP_DISCOVER;
            else if (std::strcmp(mode, "off") == 0) g_tailcat_config.portmap_mode = TC_PORTMAP_OFF;
            else ESP_LOGW(kTag, "Unknown portmap setting in wifi.txt");
        } else if (std::strncmp(p, "verify_cert=", 12) == 0) {
            if (p[12]) g_tailcat_config.verify_cert = (p[12] != '0' && p[12] != 'f' && p[12] != 'F');
        } else if (std::strncmp(p, "sntp=", 5) == 0) {
            std::strncpy(g_tailcat_sntp_server, p + 5, sizeof(g_tailcat_sntp_server) - 1);
            if (g_tailcat_sntp_server[0]) g_tailcat_config.sntp_server = g_tailcat_sntp_server;
        } else if (std::strncmp(p, "pair_key=", 9) == 0) {
            const char *key = p + 9;
            key += std::strspn(key, " \t\r\n");
            size_t n = std::strlen(key);
            while (n && std::strchr(" \t\r\n", key[n - 1])) --n;
            if (n >= sizeof(g_tailcat_pair_key) || std::memchr(key, '\r', n)) {
                ESP_LOGE(kTag, "Invalid pair_key in wifi.txt (maximum 127 bytes, single line)");
                valid_tailcat = false;
                continue;
            }
            std::memcpy(g_tailcat_pair_key, key, n);
            g_tailcat_pair_key[n] = '\0';
            g_tailcat_config.pair_key = n ? g_tailcat_pair_key : nullptr;
#endif
        }
    }
    if (std::ferror(f)) {
        std::fclose(f);
        ESP_LOGE(kTag, "Failed to read wifi.txt");
        g_config_read_ok = false;
        return;
    }
    std::fclose(f);

    if (g_ssid[0] == '\0') {
        ESP_LOGI(kTag, "wifi.txt has no ssid=; wireless disabled");
        g_config_read_ok = false;
        return;
    }

#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    g_tailcat_enabled = enable_tailcat && valid_tailcat;
#endif
    ESP_LOGI(kTag, "Wi-Fi configured: SSID=%s tailcat=%d", g_ssid, g_tailcat_enabled ? 1 : 0);
    g_config_read_ok = true;
}

void wifi_event_handler(void *arg, esp_event_base_t event_base,
                        int32_t event_id, void *event_data)
{
    (void)arg;
    if (event_base == WIFI_EVENT && event_id == WIFI_EVENT_STA_START) {
        esp_wifi_connect();
    } else if (event_base == WIFI_EVENT && event_id == WIFI_EVENT_STA_DISCONNECTED) {
        g_wifi_connected = false;
        xEventGroupClearBits(g_wifi_events, kWifiConnectedBit);
        ESP_LOGW(kTag, "Wi-Fi disconnected, reconnecting...");
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
        tailcat_esp_notify_net_change(false);
#endif
        esp_wifi_connect();
    } else if (event_base == IP_EVENT && event_id == IP_EVENT_STA_GOT_IP) {
        auto *event = static_cast<ip_event_got_ip_t *>(event_data);
        esp_ip4addr_ntoa(&event->ip_info.ip, g_ip_str, sizeof(g_ip_str));
        ESP_LOGW(kTag, "Wi-Fi connected! IP: %s, DAP-MUX port: %u",
                 g_ip_str, static_cast<unsigned>(dap_mux_server::kDefaultPort));
        g_wifi_connected = true;
        xEventGroupSetBits(g_wifi_events, kWifiConnectedBit);
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
        tailcat_esp_notify_net_change(true);
#endif
        usb_cdc_bridge::print_wifi_info();
    }
}

void generate_device_code()
{
    uint8_t mac[6] = {};
    esp_read_mac(mac, ESP_MAC_WIFI_STA);
    uint32_t seed = static_cast<uint32_t>(mac[0]) |
                    (static_cast<uint32_t>(mac[1]) << 8) |
                    (static_cast<uint32_t>(mac[2]) << 16) |
                    (static_cast<uint32_t>(mac[3]) << 24);
    seed ^= static_cast<uint32_t>(mac[4]) | (static_cast<uint32_t>(mac[5]) << 8);
    constexpr char kCharset[] = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789";
    for (int i = 0; i < 6; ++i) {
        g_device_code[i] = kCharset[seed % 32];
        seed = seed * 1103515245U + 12345U;
    }
    g_device_code[6] = '\0';
}

esp_err_t init_wifi()
{
    esp_err_t nvs_ret = nvs_flash_init();
    if (nvs_ret == ESP_ERR_NVS_NO_FREE_PAGES || nvs_ret == ESP_ERR_NVS_NEW_VERSION_FOUND) {
        ESP_ERROR_CHECK(nvs_flash_erase());
        nvs_ret = nvs_flash_init();
    }
    ESP_RETURN_ON_ERROR(nvs_ret, kTag, "NVS init");

    g_wifi_events = xEventGroupCreate();
    ESP_RETURN_ON_ERROR(esp_netif_init(), kTag, "netif init");

    esp_err_t loop_ret = esp_event_loop_create_default();
    if (loop_ret != ESP_OK && loop_ret != ESP_ERR_INVALID_STATE) {
        ESP_RETURN_ON_ERROR(loop_ret, kTag, "event loop");
    }

    esp_netif_create_default_wifi_sta();

    wifi_init_config_t cfg = WIFI_INIT_CONFIG_DEFAULT();
    ESP_RETURN_ON_ERROR(esp_wifi_init(&cfg), kTag, "wifi init");

    esp_event_handler_instance_t inst_any, inst_got_ip;
    ESP_RETURN_ON_ERROR(
        esp_event_handler_instance_register(WIFI_EVENT, ESP_EVENT_ANY_ID,
                                            &wifi_event_handler, nullptr, &inst_any),
        kTag, "register wifi event");
    ESP_RETURN_ON_ERROR(
        esp_event_handler_instance_register(IP_EVENT, IP_EVENT_STA_GOT_IP,
                                            &wifi_event_handler, nullptr, &inst_got_ip),
        kTag, "register ip event");

    wifi_config_t wifi_cfg = {};
    std::strncpy(reinterpret_cast<char *>(wifi_cfg.sta.ssid), g_ssid, sizeof(wifi_cfg.sta.ssid) - 1);
    std::strncpy(reinterpret_cast<char *>(wifi_cfg.sta.password), g_password, sizeof(wifi_cfg.sta.password) - 1);
    wifi_cfg.sta.threshold.authmode = g_password[0] ? WIFI_AUTH_WPA_PSK : WIFI_AUTH_OPEN;
    wifi_cfg.sta.sae_pwe_h2e = WPA3_SAE_PWE_BOTH;
    wifi_cfg.sta.pmf_cfg.capable = true;
    wifi_cfg.sta.pmf_cfg.required = false;

    ESP_RETURN_ON_ERROR(esp_wifi_set_mode(WIFI_MODE_STA), kTag, "set STA mode");
    ESP_RETURN_ON_ERROR(esp_wifi_set_config(WIFI_IF_STA, &wifi_cfg), kTag, "set config");
    ESP_RETURN_ON_ERROR(esp_wifi_start(), kTag, "wifi start");
    ESP_RETURN_ON_ERROR(esp_wifi_set_ps(WIFI_PS_NONE), kTag, "disable Wi-Fi power save");
    ESP_RETURN_ON_ERROR(esp_wifi_set_max_tx_power(kWifiTxPowerQdbm), kTag, "set Wi-Fi TX power");
    return ESP_OK;
}

#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
void write_tailcat_file_cb(void *ctx)
{
    (void)ctx;
    const char *invite = tailcat_esp_get_invite();
    if (!invite || invite[0] == '\0') {
        return;
    }
    FILE *rf = std::fopen("/usb/TAILCAT.TXT", "r");
    if (rf) {
        static char existing[640];
        std::memset(existing, 0, sizeof(existing));
        size_t n = std::fread(existing, 1, sizeof(existing) - 1, rf);
        std::fclose(rf);
        existing[n] = '\0';
        if (n > 0 && std::strstr(existing, invite) != nullptr) {
            return;
        }
    }
    FILE *f = std::fopen("/usb/TAILCAT.TXT", "w");
    if (!f) {
        ESP_LOGW(kTag, "Failed to write /usb/TAILCAT.TXT");
        return;
    }
    std::fprintf(f, "# ESP32-S3 DAPLink Tailcat Invite (contains secret PSK; keep private)\r\n");
    std::fprintf(f, "invite=%s\r\n", invite);
    std::fprintf(f, "ipv6=%s\r\n", tailcat_esp_get_ipv6_str());
    std::fprintf(f, "port=%u\r\n", static_cast<unsigned>(dap_mux_server::kDefaultPort));
    std::fprintf(f, "\r\n# Usage on PC:\r\n");
    std::fprintf(f, "#   dap-usb.exe -tailcat\r\n");
    std::fflush(f);
    std::fclose(f);
    ESP_LOGI(kTag, "Wrote Tailcat invite to /usb/TAILCAT.TXT");
}

void on_tailcat_ready(const char *invite, const char *ipv6_str, void *ctx)
{
    (void)invite;
    (void)ctx;
    ESP_LOGW(kTag, "Tailcat ready! IPv6=[%s]", ipv6_str);
    dap_mux_server::enable_ipv6_listener(dap_mux_server::kDefaultPort);
    usb_cdc_bridge::print_wifi_info();
}
#endif

void wifi_startup_task(void *arg)
{
    (void)arg;
    xEventGroupWaitBits(g_wifi_events, kWifiConnectedBit, pdFALSE, pdTRUE, portMAX_DELAY);
    vTaskDelay(pdMS_TO_TICKS(600));

    while (dap_mux_server::start(dap_mux_server::kDefaultPort) != ESP_OK) {
        ESP_LOGE(kTag, "Cannot start DAP-MUX; retrying in 5 seconds");
        vTaskDelay(pdMS_TO_TICKS(5000));
    }

#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    if (g_tailcat_enabled) {
        g_tailcat_config.on_ready = on_tailcat_ready;
        if (tailcat_esp_start(&g_tailcat_config) != ESP_OK) {
            ESP_LOGE(kTag, "tailcat_esp_start failed");
        }
    }
#endif

    // All wireless services run in their own event-driven tasks (dap_mux, tc_engine, tc_derp).
    vTaskDelete(nullptr);
}

} // namespace

namespace wifi_debug {

esp_err_t init()
{
    usb_msc_volume::with_app_mount(read_wifi_config_cb, nullptr);
    if (!g_config_read_ok) {
        return ESP_OK;
    }
    g_wifi_configured = true;
    generate_device_code();

    esp_err_t ret = init_wifi();
    if (ret != ESP_OK) {
        ESP_LOGE(kTag, "Wi-Fi init failed: %s", esp_err_to_name(ret));
        return ret;
    }

#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    if (g_tailcat_enabled) {
        if (tailcat_esp_prepare_invite(&g_tailcat_config) == ESP_OK) {
            usb_msc_volume::with_app_mount(write_tailcat_file_cb, nullptr);
        } else {
            ESP_LOGE(kTag, "Invalid Tailcat configuration");
            g_tailcat_enabled = false;
        }
    }
#endif

    xTaskCreatePinnedToCore(wifi_startup_task, "wifi_start", 4096, nullptr, 5, nullptr, 1);
    return ESP_OK;
}

bool is_connected() { return g_wifi_connected; }
const char *get_device_code() { return g_device_code; }
const char *get_ip_str() { return g_ip_str; }

const char *get_tailcat_invite()
{
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    return tailcat_esp_get_invite();
#else
    return "";
#endif
}

bool is_tailcat_enabled() { return g_tailcat_enabled; }

bool is_tailcat_ready()
{
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    return tailcat_esp_is_ready();
#else
    return false;
#endif
}

bool is_configured() { return g_wifi_configured; }

} // namespace wifi_debug
