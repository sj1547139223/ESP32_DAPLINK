#include "embedded_relay.h"

#include <atomic>
#include <mutex>
#include <string>
#include <thread>
#include <vector>
#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>

namespace {

std::atomic<bool> g_started{false};
std::atomic<bool> g_connected{false};
std::atomic<bool> g_paired{false};
std::atomic<unsigned> g_flash_acks_expected{0};
std::atomic<SOCKET> g_relay{INVALID_SOCKET};
std::atomic<SOCKET> g_debug_client{INVALID_SOCKET};
std::atomic<SOCKET> g_flash_client{INVALID_SOCKET};
std::mutex g_send_mutex;
std::mutex g_config_mutex;
std::string g_host, g_code, g_error;
uint16_t g_port = 0, g_debug_port = 3244, g_flash_port = 3245;

bool recv_all(SOCKET socket, uint8_t *data, size_t size)
{
    while (size) {
        const int got = recv(socket, reinterpret_cast<char *>(data),
                             static_cast<int>(size), 0);
        if (got <= 0) return false;
        data += got; size -= static_cast<size_t>(got);
    }
    return true;
}

bool send_all(SOCKET socket, const uint8_t *data, size_t size)
{
    while (size) {
        const int sent = send(socket, reinterpret_cast<const char *>(data),
                              static_cast<int>(size), 0);
        if (sent <= 0) return false;
        data += sent; size -= static_cast<size_t>(sent);
    }
    return true;
}

void close_socket(std::atomic<SOCKET> &slot)
{
    const SOCKET socket = slot.exchange(INVALID_SOCKET);
    if (socket != INVALID_SOCKET) closesocket(socket);
}

bool relay_send(uint8_t channel, const uint8_t *payload, size_t size)
{
    if (size + 1 > 65535) return false;
    std::lock_guard<std::mutex> lock(g_send_mutex);
    const SOCKET relay = g_relay.load();
    if (relay == INVALID_SOCKET || !g_paired.load()) return false;
    const uint16_t length = static_cast<uint16_t>(size + 1);
    const uint8_t header[3] = {
        static_cast<uint8_t>(length >> 8), static_cast<uint8_t>(length), channel};
    return send_all(relay, header, sizeof(header)) &&
           (!size || send_all(relay, payload, size));
}

void local_client_loop(SOCKET client, uint8_t channel,
                       std::atomic<SOCKET> *slot)
{
    while (slot->load() == client) {
        uint8_t header[2]{};
        if (!recv_all(client, header, 1)) break;
        // The flash host sends a raw one-byte continue/cancel ACK after an
        // interleaved progress frame. Test the state after receiving byte one,
        // because this reader may already be blocked before progress arrives.
        if (channel == 0x03) {
            unsigned expected = g_flash_acks_expected.load();
            while (expected && !g_flash_acks_expected.compare_exchange_weak(
                       expected, expected - 1)) {}
            if (expected) {
                if (!relay_send(channel, header, 1)) break;
                continue;
            }
        }
        if (!recv_all(client, header + 1, 1)) break;
        const uint16_t size = (uint16_t(header[0]) << 8) | header[1];
        if (size < 5 || size > 65530) break;
        std::vector<uint8_t> body(size);
        if (!recv_all(client, body.data(), body.size()) ||
            !relay_send(channel, body.data(), body.size())) break;
    }
    SOCKET expected = client;
    slot->compare_exchange_strong(expected, INVALID_SOCKET);
    closesocket(client);
}

SOCKET create_listener(uint16_t port)
{
    SOCKET listener = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (listener == INVALID_SOCKET) return INVALID_SOCKET;
    BOOL reuse = TRUE;
    setsockopt(listener, SOL_SOCKET, SO_REUSEADDR,
               reinterpret_cast<const char *>(&reuse), sizeof(reuse));
    sockaddr_in address{};
    address.sin_family = AF_INET;
    address.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    address.sin_port = htons(port);
    if (bind(listener, reinterpret_cast<sockaddr *>(&address), sizeof(address)) ||
        listen(listener, 2)) {
        closesocket(listener); return INVALID_SOCKET;
    }
    return listener;
}

void listener_loop(uint16_t port, uint8_t channel, std::atomic<SOCKET> *slot)
{
    for (;;) {
        SOCKET listener = create_listener(port);
        if (listener == INVALID_SOCKET) { Sleep(1000); continue; }
        for (;;) {
            SOCKET client = accept(listener, nullptr, nullptr);
            if (client == INVALID_SOCKET) break;
            BOOL no_delay = TRUE;
            setsockopt(client, IPPROTO_TCP, TCP_NODELAY,
                       reinterpret_cast<const char *>(&no_delay), sizeof(no_delay));
            close_socket(*slot);
            slot->store(client);
            std::thread(local_client_loop, client, channel, slot).detach();
        }
        closesocket(listener);
    }
}

SOCKET connect_relay(const std::string &host, uint16_t port)
{
    addrinfo hints{}; hints.ai_family = AF_UNSPEC; hints.ai_socktype = SOCK_STREAM;
    hints.ai_protocol = IPPROTO_TCP;
    addrinfo *list = nullptr;
    char service[16]{}; sprintf_s(service, "%u", static_cast<unsigned>(port));
    if (getaddrinfo(host.c_str(), service, &hints, &list)) return INVALID_SOCKET;
    SOCKET result = INVALID_SOCKET;
    for (addrinfo *item = list; item; item = item->ai_next) {
        SOCKET candidate = socket(item->ai_family, item->ai_socktype, item->ai_protocol);
        if (candidate == INVALID_SOCKET) continue;
        if (!connect(candidate, item->ai_addr, static_cast<int>(item->ai_addrlen))) {
            result = candidate; break;
        }
        closesocket(candidate);
    }
    freeaddrinfo(list);
    if (result != INVALID_SOCKET) {
        BOOL no_delay = TRUE, keep_alive = TRUE;
        setsockopt(result, IPPROTO_TCP, TCP_NODELAY,
                   reinterpret_cast<const char *>(&no_delay), sizeof(no_delay));
        setsockopt(result, SOL_SOCKET, SO_KEEPALIVE,
                   reinterpret_cast<const char *>(&keep_alive), sizeof(keep_alive));
    }
    return result;
}

bool register_and_pair(SOCKET relay, const std::string &code)
{
    if (code.empty() || code.size() > 16) return false;
    std::vector<uint8_t> registration{0x02, static_cast<uint8_t>(code.size())};
    registration.insert(registration.end(), code.begin(), code.end());
    if (!send_all(relay, registration.data(), registration.size())) return false;
    for (;;) {
        uint8_t status = 0;
        if (!recv_all(relay, &status, 1)) return false;
        if (status == 0x00) continue;
        if (status != 0x01) return false;
        uint8_t peer[3]{};
        if (!recv_all(relay, peer, sizeof(peer))) return false;
        std::vector<uint8_t> ip(peer[2]);
        return ip.empty() || recv_all(relay, ip.data(), ip.size());
    }
}

void relay_loop()
{
    WSADATA data{}; WSAStartup(MAKEWORD(2, 2), &data);
    std::thread(listener_loop, g_debug_port, 0x06, &g_debug_client).detach();
    std::thread(listener_loop, g_flash_port, 0x03, &g_flash_client).detach();
    for (;;) {
        std::string host, code; uint16_t port;
        {
            std::lock_guard<std::mutex> lock(g_config_mutex);
            host = g_host; code = g_code; port = g_port;
        }
        SOCKET relay = connect_relay(host, port);
        if (relay == INVALID_SOCKET) {
            g_error = "connect failed"; Sleep(1000); continue;
        }
        g_relay.store(relay); g_connected.store(true);
        if (!register_and_pair(relay, code)) {
            g_error = "pairing failed"; g_connected.store(false);
            close_socket(g_relay); Sleep(1000); continue;
        }
        g_paired.store(true); g_error.clear();
        for (;;) {
            uint8_t header[2]{};
            if (!recv_all(relay, header, sizeof(header))) break;
            const uint16_t size = (uint16_t(header[0]) << 8) | header[1];
            if (!size || size > 65535) break;
            std::vector<uint8_t> frame(size);
            if (!recv_all(relay, frame.data(), frame.size())) break;
            if (frame.size() == 1 && frame[0] == 0x02) {
                g_paired.store(false);
                close_socket(g_debug_client); close_socket(g_flash_client);
                continue;
            }
            if (!g_paired.load() && frame.size() >= 1 && frame[0] == 0x01) {
                g_paired.store(true);
                continue;
            }
            const uint8_t channel = frame[0];
            if (channel != 0x03 && channel != 0x06) continue;
            const SOCKET client = channel == 0x03
                ? g_flash_client.load() : g_debug_client.load();
            if (client == INVALID_SOCKET) continue;
            const size_t payload_size = frame.size() - 1;
            if (channel == 0x03 && payload_size >= 6 && frame[5] == 0x47)
                g_flash_acks_expected.fetch_add(1);
            const uint8_t local_header[2] = {
                static_cast<uint8_t>(payload_size >> 8),
                static_cast<uint8_t>(payload_size)};
            if (!send_all(client, local_header, sizeof(local_header)) ||
                (payload_size && !send_all(client, frame.data() + 1, payload_size))) {
                if (channel == 0x03) close_socket(g_flash_client);
                else close_socket(g_debug_client);
            }
        }
        g_paired.store(false); g_connected.store(false);
        close_socket(g_relay); close_socket(g_debug_client); close_socket(g_flash_client);
        Sleep(500);
    }
}

} // namespace

namespace esp_dap {

bool ensure_embedded_relay(const std::string &host, uint16_t port,
                           const std::string &pairing_code,
                           uint16_t debug_port, uint16_t flash_port,
                           uint32_t wait_ms)
{
    {
        std::lock_guard<std::mutex> lock(g_config_mutex);
        g_host = host; g_port = port; g_code = pairing_code;
        g_debug_port = debug_port; g_flash_port = flash_port;
    }
    if (!g_started.exchange(true)) std::thread(relay_loop).detach();
    const DWORD started = GetTickCount();
    do {
        if (g_paired.load()) return true;
        Sleep(50);
    } while (GetTickCount() - started < wait_ms);
    return g_paired.load();
}

std::string embedded_relay_status()
{
    std::lock_guard<std::mutex> lock(g_config_mutex);
    std::string state = g_paired.load() ? "Paired" :
                        g_connected.load() ? "Waiting for device" : "Connecting";
    return "Embedded relay: " + state + " | " + g_host + ":" +
           std::to_string(g_port) + " | Code: " + g_code +
           (g_error.empty() ? "" : " | " + g_error);
}

} // namespace esp_dap
