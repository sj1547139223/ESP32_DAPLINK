#include "debug_rpc.h"

#include <cstring>

#include "esp_err.h"
#include "esp_rom_sys.h"
#include "esp_task_wdt.h"
#include "esp_timer.h"
#include "target_debug.h"

namespace {

constexpr uint32_t kCapabilities =
    (1u << 0) |  // memory
    (1u << 1) |  // registers
    (1u << 2) |  // run control
    (1u << 3) |  // wait32
    (1u << 4) |  // batch
    (1u << 5);   // hardware breakpoints

uint16_t get_u16(const uint8_t *p) { return p[0] | (static_cast<uint16_t>(p[1]) << 8); }
uint32_t get_u32(const uint8_t *p)
{
    return p[0] | (static_cast<uint32_t>(p[1]) << 8) |
           (static_cast<uint32_t>(p[2]) << 16) | (static_cast<uint32_t>(p[3]) << 24);
}
void put_u16(uint8_t *p, uint16_t v) { p[0] = v; p[1] = v >> 8; }
void put_u32(uint8_t *p, uint32_t v)
{
    p[0] = v; p[1] = v >> 8; p[2] = v >> 16; p[3] = v >> 24;
}

debug_rpc::Status status_from_error(esp_err_t err)
{
    if (err == ESP_OK) return debug_rpc::kOk;
    if (err == ESP_ERR_TIMEOUT) return debug_rpc::kTimeout;
    if (err == ESP_ERR_INVALID_ARG || err == ESP_ERR_INVALID_SIZE) return debug_rpc::kInvalidRequest;
    return debug_rpc::kTargetError;
}

struct Result {
    debug_rpc::Status status = debug_rpc::kOk;
    size_t length = 0;
};

Result execute_one(uint8_t command, const uint8_t *payload, size_t payload_len,
                   uint8_t *out, size_t out_cap, bool allow_batch)
{
    Result result;
    esp_err_t err = ESP_OK;

    switch (command) {
    case debug_rpc::kInfo:
        if (out_cap < 8) return {debug_rpc::kResponseTooLarge, 0};
        put_u16(out, debug_rpc::kProtocolVersion);
        put_u16(out + 2, static_cast<uint16_t>(debug_rpc::kMaxPayload));
        put_u32(out + 4, kCapabilities);
        result.length = 8;
        break;

    case debug_rpc::kConnect: {
        target_debug::ConnectInfo info;
        err = target_debug::connect(info);
        if (err == ESP_OK) {
            if (out_cap < 4) return {debug_rpc::kResponseTooLarge, 0};
            put_u32(out, info.dpidr);
            result.length = 4;
        }
        break;
    }
    case debug_rpc::kDisconnect:
        err = target_debug::disconnect();
        break;
    case debug_rpc::kReset:
        err = target_debug::reset(payload_len > 0 && (payload[0] & 1));
        break;
    case debug_rpc::kHalt:
        err = target_debug::halt(payload_len >= 4 ? get_u32(payload) : 250);
        break;
    case debug_rpc::kRun:
        err = target_debug::run();
        break;
    case debug_rpc::kStep:
        err = target_debug::step(payload_len >= 4 ? get_u32(payload) : 250);
        break;
    case debug_rpc::kReadState: {
        if (out_cap < 4) return {debug_rpc::kResponseTooLarge, 0};
        uint32_t state = 0;
        err = target_debug::read_state(state);
        if (err == ESP_OK) {
            put_u32(out, state);
            result.length = 4;
        }
        break;
    }
    case debug_rpc::kReadMemory: {
        if (payload_len != 6) return {debug_rpc::kInvalidRequest, 0};
        const uint32_t address = get_u32(payload);
        const uint16_t length = get_u16(payload + 4);
        if (length > debug_rpc::kMaxPayload || length > out_cap) return {debug_rpc::kResponseTooLarge, 0};
        err = target_debug::read_memory(address, out, length);
        if (err == ESP_OK) result.length = length;
        break;
    }
    case debug_rpc::kWriteMemory:
        if (payload_len < 4 || payload_len - 4 > debug_rpc::kMaxPayload) return {debug_rpc::kInvalidRequest, 0};
        err = target_debug::write_memory(get_u32(payload), payload + 4, payload_len - 4);
        break;

    case debug_rpc::kReadRegisters: {
        if (payload_len != 4 || out_cap < 4) return {debug_rpc::kInvalidRequest, 0};
        const uint32_t mask = get_u32(payload);
        put_u32(out, mask);
        size_t pos = 4;
        for (uint8_t reg = 0; reg < 21; ++reg) {
            if (!(mask & (1u << reg))) continue;
            if (pos + 4 > out_cap) return {debug_rpc::kResponseTooLarge, 0};
            uint32_t value = 0;
            err = target_debug::read_core_register(reg, value);
            if (err != ESP_OK) break;
            put_u32(out + pos, value);
            pos += 4;
        }
        if (err == ESP_OK) result.length = pos;
        break;
    }
    case debug_rpc::kWriteRegisters: {
        if (payload_len < 1) return {debug_rpc::kInvalidRequest, 0};
        const uint8_t count = payload[0];
        if (payload_len != 1 + static_cast<size_t>(count) * 5) return {debug_rpc::kInvalidRequest, 0};
        for (uint8_t i = 0; i < count; ++i) {
            const uint8_t *entry = payload + 1 + i * 5;
            if (entry[0] >= 21) return {debug_rpc::kInvalidRequest, 0};
            err = target_debug::write_core_register(entry[0], get_u32(entry + 1));
            if (err != ESP_OK) break;
        }
        break;
    }
    case debug_rpc::kSetBreakpoint:
        if (payload_len != 5) return {debug_rpc::kInvalidRequest, 0};
        err = target_debug::set_breakpoint(payload[0], get_u32(payload + 1));
        break;
    case debug_rpc::kClearBreakpoint:
        if (payload_len != 1) return {debug_rpc::kInvalidRequest, 0};
        err = target_debug::clear_breakpoint(payload[0]);
        break;
    case debug_rpc::kRunTo: {
        if (payload_len != 8) return {debug_rpc::kInvalidRequest, 0};
        const uint32_t address = get_u32(payload);
        const uint32_t timeout_ms = get_u32(payload + 4);
        err = target_debug::set_breakpoint(0, address);
        if (err == ESP_OK) err = target_debug::run();
        if (err == ESP_OK) {
            const int64_t deadline = esp_timer_get_time() +
                static_cast<int64_t>(timeout_ms ? timeout_ms : 30000) * 1000;
            do {
                uint32_t state = 0;
                err = target_debug::read_state(state);
                if (err != ESP_OK || (state & (1u << 17))) break;
                esp_task_wdt_reset();
                esp_rom_delay_us(200);
            } while (esp_timer_get_time() <= deadline);
            if (err == ESP_OK) {
                uint32_t state = 0;
                err = target_debug::read_state(state);
                if (err == ESP_OK && !(state & (1u << 17))) err = ESP_ERR_TIMEOUT;
            }
        }
        const esp_err_t clear_error = target_debug::clear_breakpoint(0);
        if (err == ESP_OK) err = clear_error;
        break;
    }
    case debug_rpc::kWait32: {
        if (payload_len != 20 || out_cap < 4) return {debug_rpc::kInvalidRequest, 0};
        uint32_t last = 0;
        err = target_debug::wait32(get_u32(payload), get_u32(payload + 4),
                                   get_u32(payload + 8), get_u32(payload + 12),
                                   get_u32(payload + 16), last);
        put_u32(out, last);
        result.length = 4; // return the last sampled value even on timeout
        break;
    }
    case debug_rpc::kExecuteBatch: {
        if (!allow_batch || payload_len < 1 || out_cap < 1) return {debug_rpc::kInvalidRequest, 0};
        const uint8_t count = payload[0];
        size_t in_pos = 1;
        size_t out_pos = 1;
        out[0] = count;
        for (uint8_t i = 0; i < count; ++i) {
            if (in_pos + 3 > payload_len) return {debug_rpc::kInvalidRequest, 0};
            const uint8_t sub_cmd = payload[in_pos++];
            const uint16_t sub_len = get_u16(payload + in_pos);
            in_pos += 2;
            if (in_pos + sub_len > payload_len || out_pos + 4 > out_cap) return {debug_rpc::kInvalidRequest, 0};
            Result sub = execute_one(sub_cmd, payload + in_pos, sub_len,
                                     out + out_pos + 4, out_cap - out_pos - 4, false);
            out[out_pos] = sub_cmd;
            out[out_pos + 1] = sub.status;
            put_u16(out + out_pos + 2, static_cast<uint16_t>(sub.length));
            out_pos += 4 + sub.length;
            in_pos += sub_len;
        }
        if (in_pos != payload_len) return {debug_rpc::kInvalidRequest, 0};
        result.length = out_pos;
        break;
    }
    default:
        return {debug_rpc::kUnsupported, 0};
    }

    result.status = status_from_error(err);
    if (result.status != debug_rpc::kOk && result.length == 0 && out_cap >= 4) {
        put_u32(out, static_cast<uint32_t>(err));
        result.length = 4;
    }
    return result;
}

} // namespace

namespace debug_rpc {

size_t process(const uint8_t *request, size_t request_len,
               uint8_t *response, size_t response_capacity)
{
    if (!request || request_len < 5 || !response || response_capacity < 6) return 0;
    const uint32_t sequence = get_u32(request);
    const uint8_t command = request[4];
    put_u32(response, sequence);
    response[4] = command;
    Result result = execute_one(command, request + 5, request_len - 5,
                                response + 6, response_capacity - 6, true);
    response[5] = result.status;
    return 6 + result.length;
}

} // namespace debug_rpc
