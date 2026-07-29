#include "native_rpc_server.h"

#include <algorithm>
#include <cerrno>
#include <cstring>
#include <vector>

#include "debug_rpc.h"
#include "esp_log.h"
#include "flash_rpc.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "lwip/sockets.h"
#include "lwip/netdb.h"

namespace {

const char *kTag = "native_rpc";
constexpr size_t kMaximumFrame = 4096;

enum class Service { kDebug, kFlash };

struct Server {
    uint16_t port;
    Service service;
    int listener = -1;
    int client = -1;
    std::vector<uint8_t> input;
    uint32_t progress_phase = 0;
    uint32_t progress_percent = UINT32_MAX;
    TickType_t progress_last_emit = 0;
};

Server g_debug{3244, Service::kDebug, -1, -1, {}};
Server g_flash{3245, Service::kFlash, -1, -1, {}};

void close_client(Server &server)
{
    if (server.client >= 0) close(server.client);
    server.client = -1;
    server.input.clear();
    if (server.service == Service::kFlash) flash_rpc::abort_active_transactions();
}

bool send_all(int socket_fd, const uint8_t *data, size_t size)
{
    const TickType_t started = xTaskGetTickCount();
    while (size) {
        const int sent = send(socket_fd, data, size, 0);
        if (sent > 0) {
            data += sent;
            size -= static_cast<size_t>(sent);
            continue;
        }
        if (sent < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) {
            // Debug memory prefetch can temporarily fill lwIP's nonblocking
            // send buffer. Preserve the client and wait for TCP backpressure
            // to clear instead of dropping the complete debug session.
            if (xTaskGetTickCount() - started >= pdMS_TO_TICKS(3000)) return false;
            vTaskDelay(pdMS_TO_TICKS(1));
            continue;
        }
        return false;
    }
    return true;
}

void put32(std::vector<uint8_t> &v, uint32_t value)
{
    v.push_back(static_cast<uint8_t>(value));
    v.push_back(static_cast<uint8_t>(value >> 8));
    v.push_back(static_cast<uint8_t>(value >> 16));
    v.push_back(static_cast<uint8_t>(value >> 24));
}

bool send_response(Server &server, const uint8_t *data, size_t size)
{
    if (!size || size > 0xFFFF) return false;
    const uint8_t header[2] = {
        static_cast<uint8_t>(size >> 8), static_cast<uint8_t>(size),
    };
    return send_all(server.client, header, sizeof(header)) &&
           send_all(server.client, data, size);
}

bool emit_flash_progress(uint32_t sequence, uint32_t phase,
                         uint32_t address, uint32_t completed,
                         uint32_t total, void *context)
{
    auto &server = *static_cast<Server *>(context);
    if (server.client < 0) return false;

    // Drain all ACKs currently available. A non-zero byte is an asynchronous
    // cancellation request; lack of an ACK never stalls the target FLM.
    for (;;) {
        uint8_t control = 0;
        const int received = recv(server.client, &control, 1, 0);
        if (received == 1) {
            if (control) return false;
            continue;
        }
        if (received == 0) return false;
        if (errno == EAGAIN || errno == EWOULDBLOCK) break;
        return false;
    }

    const uint32_t percent = total
        ? std::min<uint32_t>(100, uint32_t((uint64_t(completed) * 100) / total))
        : 0;
    const TickType_t now = xTaskGetTickCount();
    const bool boundary = phase != server.progress_phase || completed == 0 ||
                          (total && completed >= total);
    const bool interval_due = (now - server.progress_last_emit) >= pdMS_TO_TICKS(125);
    if (!boundary && (!interval_due || percent == server.progress_percent)) return true;

    std::vector<uint8_t> frame;
    put32(frame, sequence);
    frame.push_back(0x47); // FLASH_PROGRESS
    frame.push_back(0);    // status
    put32(frame, phase);
    put32(frame, address);
    put32(frame, completed);
    put32(frame, total);
    if (!send_response(server, frame.data(), frame.size())) return false;
    server.progress_phase = phase;
    server.progress_percent = percent;
    server.progress_last_emit = now;
    return true;
}

void process_body(Server &server, const uint8_t *body, size_t size)
{
    if (server.service == Service::kDebug) {
        uint8_t response[debug_rpc::kMaxPayload + 40];
        const size_t response_size = debug_rpc::process(
            body, size, response, sizeof(response));
        if (!response_size || !send_response(server, response, response_size))
            close_client(server);
        return;
    }
    std::vector<uint8_t> response;
    if (size >= 5 && body[4] == 0x42) {
        server.progress_phase = 0;
        server.progress_percent = UINT32_MAX;
        server.progress_last_emit = 0;
    }
    flash_rpc::set_progress_sink(emit_flash_progress, &server);
    const bool processed = flash_rpc::process_frame(body, size, response);
    flash_rpc::set_progress_sink(nullptr, nullptr);
    if (!processed || !send_response(server, response.data(), response.size()))
        close_client(server);
}

void process_input(Server &server)
{
    while (server.input.size() >= 2) {
        const size_t frame_size = (size_t(server.input[0]) << 8) | server.input[1];
        if (frame_size < 5 || frame_size > kMaximumFrame) {
            ESP_LOGW(kTag, "port %u invalid frame size %u", server.port,
                     (unsigned)frame_size);
            close_client(server);
            return;
        }
        if (server.input.size() < frame_size + 2) return;
        std::vector<uint8_t> body(server.input.begin() + 2,
                                  server.input.begin() + 2 + frame_size);
        server.input.erase(server.input.begin(), server.input.begin() + 2 + frame_size);
        process_body(server, body.data(), body.size());
        if (server.client < 0) return;
    }
}

void start_one(Server &server)
{
    sockaddr_in address{};
    address.sin_family = AF_INET;
    address.sin_addr.s_addr = htonl(INADDR_ANY);
    address.sin_port = htons(server.port);
    server.listener = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (server.listener < 0) return;
    int enabled = 1;
    setsockopt(server.listener, SOL_SOCKET, SO_REUSEADDR, &enabled, sizeof(enabled));
    int flags = fcntl(server.listener, F_GETFL, 0);
    fcntl(server.listener, F_SETFL, flags | O_NONBLOCK);
    if (bind(server.listener, reinterpret_cast<sockaddr *>(&address), sizeof(address)) < 0 ||
        listen(server.listener, 1) < 0) {
        close(server.listener);
        server.listener = -1;
        return;
    }
    ESP_LOGI(kTag, "%s RPC listening on %u",
             server.service == Service::kDebug ? "Debug" : "Flash", server.port);
}

void poll_one(Server &server)
{
    if (server.listener < 0) return;
    if (server.client < 0) {
        sockaddr_in peer{};
        socklen_t peer_size = sizeof(peer);
        server.client = accept(server.listener, reinterpret_cast<sockaddr *>(&peer), &peer_size);
        if (server.client >= 0) {
            int flags = fcntl(server.client, F_GETFL, 0);
            fcntl(server.client, F_SETFL, flags | O_NONBLOCK);
            int enabled = 1;
            setsockopt(server.client, IPPROTO_TCP, TCP_NODELAY, &enabled, sizeof(enabled));
            server.input.clear();
            ESP_LOGI(kTag, "port %u client connected", server.port);
        }
    }
    if (server.client < 0) return;
    uint8_t chunk[1536];
    const int received = recv(server.client, chunk, sizeof(chunk), 0);
    if (received > 0) {
        if (server.input.size() + received > kMaximumFrame + 2) {
            close_client(server);
            return;
        }
        server.input.insert(server.input.end(), chunk, chunk + received);
        process_input(server);
    } else if (received == 0 ||
               (received < 0 && errno != EAGAIN && errno != EWOULDBLOCK)) {
        close_client(server);
    }
}

} // namespace

namespace native_rpc_server {

void start()
{
    start_one(g_debug);
    start_one(g_flash);
}

void poll()
{
    poll_one(g_debug);
    poll_one(g_flash);
}

} // namespace native_rpc_server
