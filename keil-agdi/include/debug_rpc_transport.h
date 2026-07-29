#pragma once

#include <cstddef>
#include <cstdint>
#include <chrono>
#include <mutex>
#include <string>
#include <unordered_map>
#include <unordered_set>
#include <vector>

namespace esp_dap {

enum class Command : uint8_t {
    Info = 0x00, Connect = 0x01, Disconnect = 0x02, Reset = 0x03,
    Halt = 0x04, Run = 0x05, Step = 0x06, ReadState = 0x07,
    ReadMemory = 0x10, WriteMemory = 0x11,
    ReadRegisters = 0x12, WriteRegisters = 0x13,
    SetBreakpoint = 0x20, ClearBreakpoint = 0x21, RunTo = 0x22,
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
    bool write_registers(const std::unordered_map<unsigned, uint32_t> &values);
    bool write_register(unsigned reg, uint32_t value);
    bool set_breakpoint(uint8_t slot, uint32_t address);
    bool clear_breakpoint(uint8_t slot);
    bool run_to(uint32_t address, uint32_t timeout_ms = 30000);
    std::string last_error() const;

private:
    bool send_all(const uint8_t *data, size_t length);
    bool recv_all(uint8_t *data, size_t length);
    void fail(const std::string &message);
    void invalidate_memory_cache();
    void set_target_running(bool running);
    void refresh_live_snapshot_if_due();
    bool prefetch_working_set();
    void load_working_set();
    void save_working_set();

    mutable std::mutex mutex_;
    mutable std::mutex cache_mutex_;
    std::unordered_map<uint32_t, std::vector<uint8_t>> memory_cache_;
    std::unordered_set<uint32_t> memory_working_set_;
    std::unordered_map<unsigned, uint32_t> register_cache_;
    bool register_cache_valid_ = false;
    bool target_running_ = false;
    uint64_t cache_generation_ = 0;
    std::chrono::steady_clock::time_point live_cache_epoch_{};
    uintptr_t socket_ = static_cast<uintptr_t>(~0ull);
    uint32_t sequence_ = 1;
    std::string last_error_;
};

} // namespace esp_dap
