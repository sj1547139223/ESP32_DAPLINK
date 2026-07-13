#pragma once

#include <cstddef>
#include <cstdint>
#include <mutex>
#include <string>
#include <unordered_map>
#include <vector>

namespace esp_dap {

enum class Command : uint8_t {
    Info = 0x00, Connect = 0x01, Disconnect = 0x02, Reset = 0x03,
    Halt = 0x04, Run = 0x05, Step = 0x06, ReadState = 0x07,
    ReadMemory = 0x10, WriteMemory = 0x11,
    ReadRegisters = 0x12, WriteRegisters = 0x13,
    SetBreakpoint = 0x20, ClearBreakpoint = 0x21,
    Wait32 = 0x30, ExecuteBatch = 0x31,
};

struct Response {
    uint8_t status = 0;
    std::vector<uint8_t> data;
};

class DebugRpcTransport {
public:
    DebugRpcTransport();
    ~DebugRpcTransport();
    bool open(const char *host = "127.0.0.1", uint16_t port = 3244);
    void close();
    bool is_open() const;

    Response request(Command command, const uint8_t *data = nullptr, size_t length = 0);
    bool attach(uint32_t &dpidr);
    bool detach();
    bool reset(bool halt);
    bool halt(uint32_t timeout_ms = 250);
    bool run();
    bool step(uint32_t timeout_ms = 250);
    bool state(uint32_t &dhcsr);
    bool read_memory(uint32_t address, uint8_t *data, size_t length);
    bool write_memory(uint32_t address, const uint8_t *data, size_t length);
    bool read_registers(uint32_t mask, std::unordered_map<unsigned, uint32_t> &values);
    bool write_register(unsigned reg, uint32_t value);
    bool set_breakpoint(uint8_t slot, uint32_t address);
    bool clear_breakpoint(uint8_t slot);
    std::string last_error() const;

private:
    bool send_all(const uint8_t *data, size_t length);
    bool recv_all(uint8_t *data, size_t length);
    void fail(const std::string &message);

    mutable std::mutex mutex_;
    uintptr_t socket_ = static_cast<uintptr_t>(~0ull);
    uint32_t sequence_ = 1;
    std::string last_error_;
};

} // namespace esp_dap
