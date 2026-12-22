#include "dap_mux_server.h"

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <cstdio>
#include <cstring>
#include <new>
#include <unistd.h>

#include "board_config.h"
#include "cmsis_dap.h"
#include "driver/uart.h"
#include "esp_heap_caps.h"
#include "esp_log.h"
#include "esp_mac.h"
#include "esp_timer.h"
#include "esp_vfs_eventfd.h"
#include "freertos/FreeRTOS.h"
#include "freertos/queue.h"
#include "freertos/task.h"
#include "lwip/inet.h"
#include "lwip/sockets.h"
#include "usb_cdc_bridge.h"
#include "wifi_debug.h"

#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
#include "tailcat_esp.h"
#endif

namespace {

const char *kTag = "dap_mux";

constexpr uint8_t kMagic0 = 0xD4;
constexpr uint8_t kMagic1 = 0x50;
constexpr size_t kHeaderSize = 6;
constexpr size_t kMaxFramePayload = 1500;

constexpr uint8_t kChControl = 0x00;
constexpr uint8_t kChDap = 0x01;
constexpr uint8_t kChUartData = 0x02;
constexpr uint8_t kChUartCtrl = 0x03;

constexpr uint8_t kCtrlHelloReq = 0x01;
constexpr uint8_t kCtrlHelloResp = 0x02;
constexpr uint8_t kCtrlPing = 0x03;
constexpr uint8_t kCtrlPong = 0x04;
constexpr uint8_t kCtrlBusy = 0x05;

constexpr uint8_t kProtoVersion = 1;
constexpr uint8_t kCapSwd = 1U << 0;
constexpr uint8_t kCapUart = 1U << 1;

uint16_t g_port = dap_mux_server::kDefaultPort;
int g_listen4_fd = -1;
int g_listen6_fd = -1;
int g_discover_fd = -1;
int g_client_fd = -1;
bool g_client_is_v6 = false;
bool g_client_uart_enabled = false;
uint16_t g_neg_packet_size = 512;
uint8_t g_neg_packet_count = 4;
TaskHandle_t g_task_handle = nullptr;
volatile bool g_want_v6_listener = false;
int g_v6_last_errno = 0;
uint32_t g_accept_v4 = 0;
uint32_t g_accept_v6 = 0;

constexpr size_t kClientIdBytes = 16;
constexpr size_t kProbeIdChars = 12;
constexpr size_t kLegacyHello = 6;
constexpr size_t kExtendedHello = kLegacyHello + kClientIdBytes;
constexpr uint8_t kMaxPackets = 16;
constexpr size_t kSlots = kMaxPackets + 1; // One old command can still be running at reconnect.
constexpr int64_t kHelloTimeoutUs = 3000000;
constexpr int64_t kProbeTimeoutUs = 1500000;

struct Candidate {
    int fd = -1;
    bool ipv6 = false;
    int64_t deadline = 0;
    uint8_t frame[kHeaderSize + kExtendedHello] = {};
    size_t received = 0;
    bool probing = false;
    int64_t challenge = 0;
};

struct DapSlot {
    uint32_t generation;
    uint16_t size;
    uint16_t packet_size;
    uint8_t packet_count;
    uint8_t flags;
    uint8_t data[kMaxFramePayload];
};

Candidate g_candidate;
char g_probe_id[kProbeIdChars + 1];
uint8_t g_owner_id[kClientIdBytes];
bool g_extended_owner = false;
std::atomic<uint32_t> g_generation{1};
QueueHandle_t g_requests = nullptr;
QueueHandle_t g_responses = nullptr;
int g_wake_fd = -1;
DapSlot *g_free[kSlots];
size_t g_free_count = 0;
uint8_t g_rx_buf[4096];
size_t g_rx_len = 0;
uint8_t g_tx_buf[4096];
size_t g_tx_len = 0;
int64_t g_last_tx_progress = 0;
uint8_t g_uart_buf[256];
// Serial bursts are absorbed here so that DAP commands and keepalive pings queued
// behind them on the same TCP stream are not held up by the baud rate.
constexpr size_t kUartTxBurstSize = 1024 * 1024;
uint8_t g_uart_tx_internal[4096];
uint8_t *g_uart_tx = g_uart_tx_internal;
size_t g_uart_tx_size = sizeof(g_uart_tx_internal);
size_t g_uart_tx_head = 0;
size_t g_uart_tx_len = 0;

bool retryable()
{
    return errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR;
}

bool set_nonblocking(int fd)
{
    int flags = fcntl(fd, F_GETFL, 0);
    return flags >= 0 && fcntl(fd, F_SETFL, flags | O_NONBLOCK) == 0;
}

void tune_client_socket(int fd)
{
    int one = 1;
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof(one));
    setsockopt(fd, SOL_SOCKET, SO_KEEPALIVE, &one, sizeof(one));
    int idle = 12;
    int interval = 4;
    int count = 3;
    setsockopt(fd, IPPROTO_TCP, TCP_KEEPIDLE, &idle, sizeof(idle));
    setsockopt(fd, IPPROTO_TCP, TCP_KEEPINTVL, &interval, sizeof(interval));
    setsockopt(fd, IPPROTO_TCP, TCP_KEEPCNT, &count, sizeof(count));
}

void dap_worker(void *)
{
    static uint8_t response[cmsis_dap::kMaxResponseSize];
    static_assert(sizeof(response) <= kMaxFramePayload);
    for (;;) {
        DapSlot *slot;
        if (xQueueReceive(g_requests, &slot, portMAX_DELAY) != pdTRUE) continue;
        if (!slot) {
            cmsis_dap::network_disconnected();
            continue;
        }
        if (slot->generation == g_generation.load()) {
            slot->size = cmsis_dap::process_command_ex(slot->data, slot->size, response, sizeof(response),
                                                       slot->packet_size, slot->packet_count);
            std::memcpy(slot->data, response, slot->size);
        }
        // Every queued response owns a distinct slot, so the return queue always has room.
        xQueueSend(g_responses, &slot, portMAX_DELAY);
        const uint64_t one = 1;
        write(g_wake_fd, &one, sizeof(one));
    }
}

void close_client()
{
    if (g_client_fd < 0) return;
    ESP_LOGI(kTag, "DAP-MUX %s client disconnected", g_client_is_v6 ? "Tailcat/IPv6" : "LAN/IPv4");
    ++g_generation;
    cmsis_dap::request_transfer_abort(true);
    DapSlot *slot;
    while (xQueueReceive(g_requests, &slot, 0) == pdTRUE) {
        if (slot) g_free[g_free_count++] = slot;
    }
    while (xQueueReceive(g_responses, &slot, 0) == pdTRUE) {
        g_free[g_free_count++] = slot;
    }
    // Serialize disconnect behind the executing command and ahead of the next session.
    slot = nullptr;
    xQueueSend(g_requests, &slot, 0);
    close(g_client_fd);
    g_client_fd = -1;
    if (g_client_uart_enabled) {
        usb_cdc_bridge::set_virtual_uart(false);
        g_client_uart_enabled = false;
    }
    g_uart_tx_len = 0;
    g_rx_len = 0;
    g_tx_len = 0;
}

bool flush_tx()
{
    if (!g_tx_len) return true;
    const ssize_t n = send(g_client_fd, g_tx_buf, g_tx_len, 0);
    if (n > 0) {
        g_tx_len -= n;
        if (g_tx_len) std::memmove(g_tx_buf, g_tx_buf + n, g_tx_len);
        g_last_tx_progress = esp_timer_get_time();
        return true;
    }
    return n < 0 && retryable() && esp_timer_get_time() - g_last_tx_progress < 3000000;
}

bool send_frame(uint8_t channel, uint8_t flags, const uint8_t *payload, uint16_t len)
{
    if (g_client_fd < 0 || len > kMaxFramePayload || g_tx_len + kHeaderSize + len > sizeof(g_tx_buf)) {
        return false;
    }
    uint8_t *p = g_tx_buf + g_tx_len;
    p[0] = kMagic0;
    p[1] = kMagic1;
    p[2] = channel;
    p[3] = flags;
    p[4] = static_cast<uint8_t>(len);
    p[5] = static_cast<uint8_t>(len >> 8);
    if (len) std::memcpy(p + kHeaderSize, payload, len);
    if (!g_tx_len) g_last_tx_progress = esp_timer_get_time();
    g_tx_len += kHeaderSize + len;
    return flush_tx();
}

bool drain_responses()
{
    DapSlot *slot;
    while (!g_tx_len && xQueueReceive(g_responses, &slot, 0) == pdTRUE) {
        const bool current = slot->generation == g_generation.load();
        const bool ok = !current || send_frame(kChDap, slot->flags, slot->data, slot->size);
        g_free[g_free_count++] = slot;
        if (!ok) return false;
    }
    return true;
}

bool flush_uart_tx()
{
    if (!g_uart_tx_len) return true;
    // uart_write_bytes can block for seconds at a low baud rate.
    const int n = uart_tx_chars(board_config::kBridgeUart,
                                reinterpret_cast<const char *>(g_uart_tx + g_uart_tx_head),
                                std::min(g_uart_tx_len, g_uart_tx_size - g_uart_tx_head));
    if (n < 0) return false;
    g_uart_tx_head = (g_uart_tx_head + n) % g_uart_tx_size;
    g_uart_tx_len -= n;
    return true;
}

void close_candidate(bool busy)
{
    if (busy) {
        const uint8_t reply[] = {kMagic0, kMagic1, kChControl, kCtrlBusy, 0, 0};
        send(g_candidate.fd, reply, sizeof(reply), 0);
    }
    close(g_candidate.fd);
    g_candidate = {};
}

bool handle_frame(uint8_t channel, uint8_t flags, const uint8_t *payload, uint16_t len)
{
    if (channel == kChControl && flags == kCtrlPong) {
        if (g_candidate.probing && len == sizeof(g_candidate.challenge) &&
            std::memcmp(payload, &g_candidate.challenge, len) == 0) {
            close_candidate(true);
        }
        return true;
    }
    // New owner traffic also proves that the old connection is not half-open.
    if (g_candidate.probing && (channel == kChDap || channel == kChUartData ||
        channel == kChUartCtrl || (channel == kChControl && flags == kCtrlPing))) {
        close_candidate(true);
    }

    switch (channel) {
    case kChControl:
        if (flags == kCtrlPing) return send_frame(kChControl, kCtrlPong, payload, len);
        return true;

    case kChDap: {
        if (!len) return true;
        if (payload[0] == 0x07) {
            cmsis_dap::request_transfer_abort(true);
            return true;
        }
        if (!g_free_count) return false;
        DapSlot *slot = g_free[--g_free_count];
        slot->generation = g_generation.load();
        slot->size = len;
        slot->packet_size = g_neg_packet_size;
        slot->packet_count = g_neg_packet_count;
        slot->flags = flags;
        std::memcpy(slot->data, payload, len);
        if (xQueueSend(g_requests, &slot, 0) != pdTRUE) {
            g_free[g_free_count++] = slot;
            return false;
        }
        return true;
    }

    case kChUartData: {
        if (!g_client_uart_enabled || !len) return true;
        if (g_uart_tx_len + len > g_uart_tx_size) return false;
        const size_t tail = (g_uart_tx_head + g_uart_tx_len) % g_uart_tx_size;
        const size_t first = std::min<size_t>(len, g_uart_tx_size - tail);
        std::memcpy(g_uart_tx + tail, payload, first);
        std::memcpy(g_uart_tx, payload + first, len - first);
        g_uart_tx_len += len;
        return flush_uart_tx();
    }

    case kChUartCtrl:
        if (g_client_uart_enabled && len == 7) {
            const uint32_t baud = payload[0] | (payload[1] << 8) | (payload[2] << 16) |
                                  (static_cast<uint32_t>(payload[3]) << 24);
            if (!usb_cdc_bridge::set_virtual_line_coding(baud, payload[4], payload[5], payload[6])) {
                ESP_LOGW(kTag, "Invalid or unsupported virtual CDC line coding");
            }
        }
        return true;

    default:
        return true;
    }
}

bool drain_rx_frames()
{
    size_t consumed = 0;
    while (g_rx_len - consumed >= kHeaderSize) {
        const uint8_t *p = g_rx_buf + consumed;
        if (p[0] != kMagic0 || p[1] != kMagic1) {
            // Re-sync byte-by-byte on invalid magic.
            consumed++;
            continue;
        }
        const uint8_t channel = p[2];
        const uint8_t flags = p[3];
        const uint16_t payload_len = static_cast<uint16_t>(p[4] | (p[5] << 8));
        if (payload_len > kMaxFramePayload) {
            ESP_LOGW(kTag, "Oversized frame (%u bytes), closing client", payload_len);
            return false;
        }
        const size_t total = kHeaderSize + payload_len;
        if (g_rx_len - consumed < total) {
            break;
        }
        // The UART drains at the baud rate. Keep the frame until it fits so TCP
        // flow control slows the sender instead of the session being dropped.
        if (channel == kChUartData && g_client_uart_enabled &&
            g_uart_tx_len + payload_len > g_uart_tx_size) {
            break;
        }
        // Data queued ahead of a line coding change must leave at the old baud rate.
        if (channel == kChUartCtrl && g_uart_tx_len) {
            break;
        }
        if (!handle_frame(channel, flags, p + kHeaderSize, payload_len)) {
            return false;
        }
        consumed += total;
    }
    if (consumed > 0) {
        const size_t remaining = g_rx_len - consumed;
        if (remaining > 0) {
            std::memmove(g_rx_buf, g_rx_buf + consumed, remaining);
        }
        g_rx_len = remaining;
    }
    return true;
}

int create_tcp_listener_v4(uint16_t port)
{
    int fd = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (fd < 0) return -1;
    int one = 1;
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
    set_nonblocking(fd);

    sockaddr_in addr = {};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_ANY);
    addr.sin_port = htons(port);
    if (bind(fd, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) < 0 || listen(fd, 2) < 0) {
        ESP_LOGE(kTag, "IPv4 bind/listen failed on port %u: errno=%d", port, errno);
        close(fd);
        return -1;
    }
    ESP_LOGI(kTag, "DAP-MUX IPv4 LAN listener ready on port %u", port);
    return fd;
}

int create_tcp_listener_v6(uint16_t port)
{
#if LWIP_IPV6
    int fd = socket(AF_INET6, SOCK_STREAM, IPPROTO_TCP);
    if (fd < 0) {
        g_v6_last_errno = errno;
        return -1;
    }
    int one = 1;
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
    setsockopt(fd, IPPROTO_IPV6, IPV6_V6ONLY, &one, sizeof(one));
    set_nonblocking(fd);

    sockaddr_in6 addr6 = {};
    addr6.sin6_family = AF_INET6;
    addr6.sin6_addr = in6addr_any;
    addr6.sin6_port = htons(port);
    if (bind(fd, reinterpret_cast<sockaddr *>(&addr6), sizeof(addr6)) < 0 || listen(fd, 2) < 0) {
        g_v6_last_errno = errno;
        ESP_LOGW(kTag, "IPv6 bind/listen deferred on port %u: errno=%d", port, g_v6_last_errno);
        close(fd);
        return -1;
    }
    g_v6_last_errno = 0;
    ESP_LOGI(kTag, "DAP-MUX IPv6 (Tailcat) listener ready on port %u", port);
    return fd;
#else
    (void)port;
    return -1;
#endif
}

int create_discover_udp_socket(uint16_t port)
{
    int fd = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP);
    if (fd < 0) return -1;
    int one = 1;
    setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
    set_nonblocking(fd);

    sockaddr_in addr = {};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_ANY);
    addr.sin_port = htons(port);
    if (bind(fd, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) < 0) {
        close(fd);
        return -1;
    }
    ESP_LOGI(kTag, "LAN discovery UDP responder listening on port %u", port);
    return fd;
}

void handle_discover_packet()
{
    if (g_discover_fd < 0) return;
    char req[64] = {};
    sockaddr_in peer = {};
    socklen_t peer_len = sizeof(peer);
    int n = recvfrom(g_discover_fd, req, sizeof(req) - 1, 0,
                     reinterpret_cast<sockaddr *>(&peer), &peer_len);
    if (n <= 0) return;
    if (std::strstr(req, "DAPLINK_DISCOVER") == nullptr) return;

    bool tc_ready = false;
#ifdef CONFIG_DAPLINK_TAILCAT_ENABLE
    tc_ready = tailcat_esp_is_ready();
#endif
    char reply[256];
    int rlen = std::snprintf(
        reply, sizeof(reply),
        "{\"id\":\"%s\",\"name\":\"ESP32S3 CMSIS-DAP\",\"ip\":\"%s\",\"port\":%u,\"proto\":\"dap-mux-v1\",\"tailcat_ready\":%s}",
        g_probe_id,
        wifi_debug::get_ip_str(),
        static_cast<unsigned>(g_port),
        tc_ready ? "true" : "false");
    if (rlen > 0 && static_cast<size_t>(rlen) < sizeof(reply)) {
        sendto(g_discover_fd, reply, static_cast<size_t>(rlen), 0,
               reinterpret_cast<sockaddr *>(&peer), peer_len);
    }
}

void accept_candidate(int listener_fd, bool is_v6)
{
    if (g_candidate.fd >= 0) return;
    int fd = accept(listener_fd, nullptr, nullptr);
    if (fd < 0) return;
    if (!set_nonblocking(fd)) {
        close(fd);
        return;
    }
    tune_client_socket(fd);
    g_candidate.fd = fd;
    g_candidate.ipv6 = is_v6;
    g_candidate.deadline = esp_timer_get_time() + kHelloTimeoutUs;
}

void promote_candidate()
{
    const uint8_t *hello = g_candidate.frame + kHeaderSize;
    close_client();
    g_extended_owner = g_candidate.frame[4] == kExtendedHello;
    std::memcpy(g_owner_id, hello + kLegacyHello, sizeof(g_owner_id));
    g_client_fd = g_candidate.fd;
    g_client_is_v6 = g_candidate.ipv6;
    g_neg_packet_size = hello[1] | (hello[2] << 8);
    if (g_neg_packet_size < 64) g_neg_packet_size = 64;
    if (g_neg_packet_size > 1088) g_neg_packet_size = 1088;
    g_neg_packet_count = hello[3];
    if (!g_neg_packet_count) g_neg_packet_count = 1;
    if (g_neg_packet_count > kMaxPackets) g_neg_packet_count = kMaxPackets;
    g_client_uart_enabled = hello[5] != 0;
    g_candidate = {};
    if (g_client_uart_enabled && !usb_cdc_bridge::set_virtual_uart(true)) {
        close_client();
        return;
    }

    static constexpr char kBoardName[] = "ESP32S3 CMSIS-DAP";
    constexpr uint8_t name_len = sizeof(kBoardName) - 1;
    uint8_t resp[6 + name_len + kProbeIdChars] = {
        kProtoVersion, static_cast<uint8_t>(g_neg_packet_size), static_cast<uint8_t>(g_neg_packet_size >> 8),
        g_neg_packet_count, kCapSwd | kCapUart, name_len,
    };
    std::memcpy(resp + 6, kBoardName, name_len);
    std::memcpy(resp + 6 + name_len, g_probe_id, kProbeIdChars);
    if (!send_frame(kChControl, kCtrlHelloResp, resp, sizeof(resp))) {
        close_client();
        return;
    }
    if (g_client_is_v6) ++g_accept_v6;
    else ++g_accept_v4;
    ESP_LOGI(kTag, "HELLO %s pkt=%u count=%u uart=%d", g_client_is_v6 ? "IPv6" : "IPv4",
             g_neg_packet_size, g_neg_packet_count, g_client_uart_enabled);
}

void read_candidate()
{
    auto &c = g_candidate;
    // Leave any pipelined first command in the socket until ownership is settled.
    const size_t target = c.received < kHeaderSize ? kHeaderSize : kHeaderSize + c.frame[4];
    const ssize_t n = recv(c.fd, c.frame + c.received, target - c.received, 0);
    if (n <= 0) {
        if (!n || !retryable()) close_candidate(false);
        return;
    }
    c.received += n;
    if (c.received < target) return;
    const uint8_t len = c.frame[4];
    if (target == kHeaderSize) {
        if (c.frame[0] != kMagic0 || c.frame[1] != kMagic1 || c.frame[2] != kChControl ||
            c.frame[3] != kCtrlHelloReq || c.frame[5] || (len != kLegacyHello && len != kExtendedHello)) {
            close_candidate(false);
        }
        return;
    }
    const uint8_t *hello = c.frame + kHeaderSize;
    const uint8_t *id = hello + kLegacyHello;
    constexpr uint8_t zero[kClientIdBytes] = {};
    const bool extended = len == kExtendedHello;
    if (hello[0] != kProtoVersion || (extended && std::memcmp(id, zero, sizeof(zero)) == 0)) {
        close_candidate(false);
        return;
    }
    if (g_client_fd < 0 || (extended && g_extended_owner && !std::memcmp(id, g_owner_id, sizeof(g_owner_id)))) {
        promote_candidate();
        return;
    }
    // Legacy clients never promised to echo a server ping. Let TCP keepalive expire them.
    if (!g_extended_owner || g_tx_len) {
        close_candidate(true);
        return;
    }
    c.challenge = esp_timer_get_time();
    c.deadline = c.challenge + kProbeTimeoutUs;
    c.probing = true;
    if (!send_frame(kChControl, kCtrlPing, reinterpret_cast<const uint8_t *>(&c.challenge), sizeof(c.challenge))) {
        close_client();
    } else if (g_tx_len) {
        close_candidate(true);
    }
}

void check_candidate()
{
    if (g_candidate.fd < 0) return;
    if (esp_timer_get_time() < g_candidate.deadline && (!g_candidate.probing || g_client_fd >= 0)) return;
    if (!g_candidate.probing) {
        close_candidate(false);
        return;
    }
    uint8_t byte;
    const int n = recv(g_candidate.fd, &byte, 1, MSG_PEEK);
    if (!n || (n < 0 && !retryable())) {
        close_candidate(false);
        return;
    }
    promote_candidate();
}

void poll_uart_tx_to_client()
{
    if (!g_client_uart_enabled) return;
    const int64_t deadline = esp_timer_get_time() + 1500;
    for (unsigned i = 0; i < 16 && !g_tx_len && esp_timer_get_time() < deadline; ++i) {
        if (uxQueueMessagesWaiting(g_responses)) break;
        const int n = uart_read_bytes(board_config::kBridgeUart, g_uart_buf, sizeof(g_uart_buf), 0);
        if (n <= 0) break;
        if (!send_frame(kChUartData, 0, g_uart_buf, n)) {
            close_client();
            break;
        }
    }
}

void dap_mux_task(void *)
{
    g_listen4_fd = create_tcp_listener_v4(g_port);
    g_discover_fd = create_discover_udp_socket(dap_mux_server::kDiscoverUdpPort);
    if (g_want_v6_listener) {
        g_listen6_fd = create_tcp_listener_v6(g_port);
    }

    TickType_t last_v6_retry = 0;
    while (true) {
        if (g_want_v6_listener && g_listen6_fd < 0) {
            TickType_t now = xTaskGetTickCount();
            if (last_v6_retry == 0 || (now - last_v6_retry) >= pdMS_TO_TICKS(2000)) {
                last_v6_retry = now;
                g_listen6_fd = create_tcp_listener_v6(g_port);
            }
        }

        fd_set rfds;
        FD_ZERO(&rfds);
        int max_fd = -1;
        auto add_fd = [&](int fd) {
            if (fd >= 0) {
                FD_SET(fd, &rfds);
                if (fd > max_fd) max_fd = fd;
            }
        };
        if (g_candidate.fd < 0) {
            add_fd(g_listen4_fd);
            add_fd(g_listen6_fd);
        } else if (!g_candidate.probing) {
            add_fd(g_candidate.fd);
        }
        add_fd(g_discover_fd);
        // A full buffer is waiting for UART space; recv() of zero bytes would look like EOF.
        if (g_rx_len < sizeof(g_rx_buf)) add_fd(g_client_fd);
        add_fd(g_wake_fd);
        fd_set wfds;
        FD_ZERO(&wfds);
        if (g_tx_len) {
            FD_SET(g_client_fd, &wfds);
            if (g_client_fd > max_fd) max_fd = g_client_fd;
        }

        timeval tv = {};
        tv.tv_usec = g_uart_tx_len ? 1000 : (g_client_uart_enabled ? 3000 : 25000);
        const int ready = select(max_fd + 1, &rfds, &wfds, nullptr, &tv);
        if (ready > 0) {
            if (FD_ISSET(g_wake_fd, &rfds)) {
                uint64_t value;
                read(g_wake_fd, &value, sizeof(value));
            }
            if (g_client_fd >= 0 && FD_ISSET(g_client_fd, &rfds)) {
                const size_t space = sizeof(g_rx_buf) - g_rx_len;
                const ssize_t n = recv(g_client_fd, g_rx_buf + g_rx_len, space, 0);
                if (n > 0) {
                    g_rx_len += n;
                    if (!drain_rx_frames()) close_client();
                } else if (!n || !retryable()) {
                    close_client();
                }
            }
            if (g_candidate.fd >= 0 && !g_candidate.probing && FD_ISSET(g_candidate.fd, &rfds)) {
                read_candidate();
            }
            if (g_listen4_fd >= 0 && FD_ISSET(g_listen4_fd, &rfds)) {
                accept_candidate(g_listen4_fd, false);
            }
            if (g_listen6_fd >= 0 && FD_ISSET(g_listen6_fd, &rfds)) {
                accept_candidate(g_listen6_fd, true);
            }
            if (g_discover_fd >= 0 && FD_ISSET(g_discover_fd, &rfds)) {
                handle_discover_packet();
            }
        } else if (ready < 0) {
            vTaskDelay(1);
        }
        check_candidate();
        if (!flush_tx() || !drain_responses() || !flush_uart_tx()) close_client();
        if (g_client_fd >= 0 && g_rx_len && !drain_rx_frames()) close_client();
        poll_uart_tx_to_client();
    }
}

} // namespace

namespace dap_mux_server {

esp_err_t start(uint16_t port)
{
    g_port = port;
    if (g_task_handle != nullptr) {
        return ESP_OK;
    }
    uint8_t mac[6];
    const esp_err_t mac_err = esp_read_mac(mac, ESP_MAC_WIFI_STA);
    if (mac_err != ESP_OK) return mac_err;
    std::snprintf(g_probe_id, sizeof(g_probe_id), "%02x%02x%02x%02x%02x%02x",
                  mac[0], mac[1], mac[2], mac[3], mac[4], mac[5]);

    const esp_vfs_eventfd_config_t cfg = {.max_fds = 1};
    const esp_err_t err = esp_vfs_eventfd_register(&cfg);
    if (err != ESP_OK && err != ESP_ERR_INVALID_STATE) return err;
    g_wake_fd = eventfd(0, 0);
    if (g_wake_fd < 0) return ESP_ERR_NO_MEM;
    if (g_uart_tx == g_uart_tx_internal) {
        if (auto *burst = static_cast<uint8_t *>(heap_caps_malloc(kUartTxBurstSize, MALLOC_CAP_SPIRAM))) {
            g_uart_tx = burst;
            g_uart_tx_size = kUartTxBurstSize;
        }
    }
    auto *pool = new (std::nothrow) DapSlot[kSlots];
    g_requests = xQueueCreate(kSlots + 1, sizeof(DapSlot *));
    g_responses = xQueueCreate(kSlots, sizeof(DapSlot *));
    TaskHandle_t worker = nullptr;
    if (pool && g_requests && g_responses) {
        for (size_t i = 0; i < kSlots; ++i) g_free[i] = pool + i;
        g_free_count = kSlots;
        if (xTaskCreatePinnedToCore(dap_worker, "mux_dap", 8192, nullptr, 5, &worker, 1) == pdPASS &&
            xTaskCreatePinnedToCore(dap_mux_task, "dap_mux", 6144, nullptr, 6, &g_task_handle, 1) == pdPASS) {
            return ESP_OK;
        }
    }
    if (worker) vTaskDelete(worker);
    if (g_requests) vQueueDelete(g_requests);
    if (g_responses) vQueueDelete(g_responses);
    delete[] pool;
    close(g_wake_fd);
    return ESP_ERR_NO_MEM;
}

esp_err_t enable_ipv6_listener(uint16_t port)
{
    g_port = port;
    g_want_v6_listener = true;
    return ESP_OK;
}

bool is_client_connected()
{
    return g_client_fd >= 0;
}

void format_diag(char *buf, size_t buf_size)
{
    if (!buf || buf_size == 0) return;
    std::snprintf(buf, buf_size,
                  "mux[v4=%d v6=%d(err=%d,want=%d) disc=%d cli=%d acc4=%lu acc6=%lu]",
                  g_listen4_fd, g_listen6_fd, g_v6_last_errno, g_want_v6_listener ? 1 : 0,
                  g_discover_fd, g_client_fd,
                  static_cast<unsigned long>(g_accept_v4),
                  static_cast<unsigned long>(g_accept_v6));
}

} // namespace dap_mux_server
