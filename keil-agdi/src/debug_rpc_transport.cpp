#include "debug_rpc_transport.h"

#include <algorithm>
#include <cstring>
#include <winsock2.h>
#include <ws2tcpip.h>

namespace {
void put16(std::vector<uint8_t> &v, uint16_t x) { v.push_back(x); v.push_back(x >> 8); }
void put32(std::vector<uint8_t> &v, uint32_t x)
{
    v.push_back(x); v.push_back(x >> 8); v.push_back(x >> 16); v.push_back(x >> 24);
}
uint32_t get32(const uint8_t *p)
{
    return p[0] | (uint32_t(p[1]) << 8) | (uint32_t(p[2]) << 16) | (uint32_t(p[3]) << 24);
}
}

namespace esp_dap {

DebugRpcTransport::DebugRpcTransport()
{
    WSADATA data{};
    WSAStartup(MAKEWORD(2, 2), &data);
    load_working_set();
}
DebugRpcTransport::~DebugRpcTransport()
{
    save_working_set();
    close();
    WSACleanup();
}

bool DebugRpcTransport::open(const char *host, uint16_t port)
{
    std::lock_guard<std::mutex> lock(mutex_);
    if (socket_ != INVALID_SOCKET) return true;
    SOCKET s = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s == INVALID_SOCKET) { fail("socket failed"); return false; }
    sockaddr_in address{};
    address.sin_family = AF_INET;
    address.sin_port = htons(port);
    if (inet_pton(AF_INET, host, &address.sin_addr) != 1 ||
        ::connect(s, reinterpret_cast<sockaddr *>(&address), sizeof(address)) == SOCKET_ERROR) {
        closesocket(s);
        fail("connect to DAPLinkTool debug endpoint failed");
        return false;
    }
    DWORD timeout = 40000;
    setsockopt(s, SOL_SOCKET, SO_RCVTIMEO, reinterpret_cast<const char *>(&timeout), sizeof(timeout));
    setsockopt(s, SOL_SOCKET, SO_SNDTIMEO, reinterpret_cast<const char *>(&timeout), sizeof(timeout));
    // Small request/response RPCs suffer badly from Nagle + delayed-ACK
    // interaction over the relay link; send every request immediately.
    BOOL no_delay = TRUE;
    setsockopt(s, IPPROTO_TCP, TCP_NODELAY,
               reinterpret_cast<const char *>(&no_delay), sizeof(no_delay));
    socket_ = s;
    last_error_.clear();
    return true;
}

void DebugRpcTransport::close()
{
    std::lock_guard<std::mutex> lock(mutex_);
    if (socket_ != INVALID_SOCKET) closesocket(static_cast<SOCKET>(socket_));
    socket_ = INVALID_SOCKET;
    std::lock_guard<std::mutex> cache_lock(cache_mutex_);
    memory_cache_.clear();
    register_cache_.clear();
    register_cache_valid_ = false;
    ++cache_generation_;
}
bool DebugRpcTransport::is_open() const { return socket_ != INVALID_SOCKET; }
void DebugRpcTransport::fail(const std::string &message) { last_error_ = message; }
void DebugRpcTransport::invalidate_memory_cache()
{
    std::lock_guard<std::mutex> lock(cache_mutex_);
    memory_cache_.clear();
    register_cache_.clear();
    register_cache_valid_ = false;
    ++cache_generation_;
    live_cache_epoch_ = std::chrono::steady_clock::now();
}

void DebugRpcTransport::set_target_running(bool running)
{
    std::lock_guard<std::mutex> lock(cache_mutex_);
    if (target_running_ != running) {
        memory_cache_.clear();
        register_cache_.clear();
        register_cache_valid_ = false;
        ++cache_generation_;
        target_running_ = running;
        live_cache_epoch_ = std::chrono::steady_clock::now();
    } else if (live_cache_epoch_.time_since_epoch().count() == 0) {
        live_cache_epoch_ = std::chrono::steady_clock::now();
    }
}

void DebugRpcTransport::refresh_live_snapshot_if_due()
{
    std::lock_guard<std::mutex> lock(cache_mutex_);
    if (!target_running_) return;
    const auto now = std::chrono::steady_clock::now();
    // ?Vision's native Periodic Window Update is approximately one second.
    // Expire just before the next tick so one fresh snapshot serves all reads
    // belonging to that UI refresh pass.
    if (live_cache_epoch_.time_since_epoch().count() == 0 ||
        now - live_cache_epoch_ >= std::chrono::milliseconds(900)) {
        memory_cache_.clear();
        register_cache_.clear();
        register_cache_valid_ = false;
        ++cache_generation_;
        live_cache_epoch_ = now;
    }
}

namespace {
std::string working_set_path()
{
    char temp[MAX_PATH]{};
    const DWORD length = GetTempPathA(MAX_PATH, temp);
    if (!length || length >= MAX_PATH - 32) return "EspDapAgdi.prefetch.txt";
    return std::string(temp) + "EspDapAgdi.prefetch.txt";
}
}

void DebugRpcTransport::load_working_set()
{
    FILE *file = nullptr;
    if (fopen_s(&file, working_set_path().c_str(), "r") != 0 || !file) return;
    uint32_t base = 0;
    while (memory_working_set_.size() < 256 &&
           fscanf_s(file, "%x", &base) == 1) {
        if ((base >= 0x08000000u && base < 0x10000000u) ||
            (base >= 0x20000000u && base < 0x40000000u))
            memory_working_set_.insert(base & ~2047u);
    }
    std::fclose(file);
}

void DebugRpcTransport::save_working_set()
{
    std::lock_guard<std::mutex> lock(cache_mutex_);
    FILE *file = nullptr;
    if (fopen_s(&file, working_set_path().c_str(), "w") != 0 || !file) return;
    for (uint32_t base : memory_working_set_)
        std::fprintf(file, "%08lX\n", static_cast<unsigned long>(base));
    std::fclose(file);
}

bool DebugRpcTransport::prefetch_working_set()
{
    constexpr uint16_t kLineSize = 2048;
    constexpr size_t kWindow = 6; // below ESP32 Debug RPC queue depth (8)
    std::vector<uint32_t> bases;
    {
        std::lock_guard<std::mutex> cache_lock(cache_mutex_);
        for (uint32_t base : memory_working_set_)
            if (memory_cache_.find(base) == memory_cache_.end()) bases.push_back(base);
    }
    if (bases.empty()) return true;

    struct Pending { uint32_t sequence; uint32_t base; };
    for (size_t first = 0; first < bases.size(); first += kWindow) {
        const size_t count = (std::min<size_t>)(kWindow, bases.size() - first);
        std::vector<Pending> pending;
        pending.reserve(count);
        std::lock_guard<std::mutex> wire_lock(mutex_);
        if (socket_ == INVALID_SOCKET) return false;

        // Send a window before receiving any response. This turns N public
        // relay RTTs into roughly one RTT while preserving RPC ordering.
        for (size_t i = 0; i < count; ++i) {
            uint32_t sequence = sequence_++;
            if (!sequence) sequence = sequence_++;
            std::vector<uint8_t> frame;
            put32(frame, sequence);
            frame.push_back(static_cast<uint8_t>(Command::ReadMemory));
            put32(frame, bases[first + i]);
            put16(frame, kLineSize);
            const uint16_t size = static_cast<uint16_t>(frame.size());
            const uint8_t header[2] = {
                static_cast<uint8_t>(size >> 8), static_cast<uint8_t>(size)};
            if (!send_all(header, sizeof(header)) || !send_all(frame.data(), frame.size())) {
                fail("debug RPC prefetch send failed");
                return false;
            }
            pending.push_back({sequence, bases[first + i]});
        }
        for (const Pending &item : pending) {
            uint8_t header[2]{};
            if (!recv_all(header, sizeof(header))) {
                fail("debug RPC prefetch response header failed");
                return false;
            }
            const uint16_t size = (uint16_t(header[0]) << 8) | header[1];
            if (size < 6 || size > 4096) {
                fail("invalid debug RPC prefetch response size");
                return false;
            }
            std::vector<uint8_t> response(size);
            if (!recv_all(response.data(), response.size()) ||
                get32(response.data()) != item.sequence ||
                response[4] != static_cast<uint8_t>(Command::ReadMemory) ||
                response[5] != 0 || response.size() != kLineSize + 6) {
                fail("debug RPC prefetch response mismatch");
                return false;
            }
            std::vector<uint8_t> line(response.begin() + 6, response.end());
            std::lock_guard<std::mutex> cache_lock(cache_mutex_);
            if (!target_running_) memory_cache_[item.base] = std::move(line);
        }
    }
    return true;
}
std::string DebugRpcTransport::last_error() const { std::lock_guard<std::mutex> lock(mutex_); return last_error_; }

bool DebugRpcTransport::send_all(const uint8_t *data, size_t length)
{
    while (length) {
        int sent = ::send(static_cast<SOCKET>(socket_), reinterpret_cast<const char *>(data),
                          static_cast<int>(length), 0);
        if (sent <= 0) return false;
        data += sent; length -= sent;
    }
    return true;
}
bool DebugRpcTransport::recv_all(uint8_t *data, size_t length)
{
    while (length) {
        int got = ::recv(static_cast<SOCKET>(socket_), reinterpret_cast<char *>(data),
                         static_cast<int>(length), 0);
        if (got <= 0) return false;
        data += got; length -= got;
    }
    return true;
}

Response DebugRpcTransport::request(Command command, const uint8_t *data, size_t length)
{
    std::lock_guard<std::mutex> lock(mutex_);
    Response out{0xFF, {}};
    if (socket_ == INVALID_SOCKET) { fail("transport is closed"); return out; }
    uint32_t sequence = sequence_++;
    if (sequence == 0) sequence = sequence_++;
    std::vector<uint8_t> frame;
    frame.reserve(5 + length);
    put32(frame, sequence);
    frame.push_back(static_cast<uint8_t>(command));
    if (length) frame.insert(frame.end(), data, data + length);
    const uint16_t size = static_cast<uint16_t>(frame.size());
    uint8_t header[2] = {static_cast<uint8_t>(size >> 8), static_cast<uint8_t>(size)};
    if (!send_all(header, 2) || !send_all(frame.data(), frame.size())) {
        fail("debug RPC send failed"); return out;
    }
    if (!recv_all(header, 2)) { fail("debug RPC response header failed"); return out; }
    const uint16_t response_size = (uint16_t(header[0]) << 8) | header[1];
    if (response_size < 6 || response_size > 4096) { fail("invalid debug RPC response size"); return out; }
    std::vector<uint8_t> response(response_size);
    if (!recv_all(response.data(), response.size())) { fail("debug RPC response failed"); return out; }
    if (get32(response.data()) != sequence || response[4] != static_cast<uint8_t>(command)) {
        fail("debug RPC correlation mismatch"); return out;
    }
    out.status = response[5];
    out.data.assign(response.begin() + 6, response.end());
    if (out.status) fail("target returned debug RPC status " + std::to_string(out.status));
    else last_error_.clear();
    return out;
}

bool DebugRpcTransport::attach(uint32_t &dpidr)
{
    invalidate_memory_cache();
    auto r = request(Command::Connect); if (r.status || r.data.size() != 4) return false;
    dpidr = get32(r.data.data()); return true;
}
bool DebugRpcTransport::detach()
{
    invalidate_memory_cache();
    return request(Command::Disconnect).status == 0;
}
bool DebugRpcTransport::reset(bool halt_after)
{
    invalidate_memory_cache();
    uint8_t v = halt_after;
    const bool ok = request(Command::Reset, &v, 1).status == 0;
    if (ok) set_target_running(!halt_after);
    if (ok && halt_after) prefetch_working_set();
    return ok;
}
bool DebugRpcTransport::halt(uint32_t timeout)
{
    std::vector<uint8_t> p; put32(p, timeout);
    const bool ok = request(Command::Halt, p.data(), p.size()).status == 0;
    invalidate_memory_cache();
    if (ok) {
        set_target_running(false);
        prefetch_working_set();
    }
    return ok;
}
bool DebugRpcTransport::run()
{
    invalidate_memory_cache();
    const bool ok = request(Command::Run).status == 0;
    if (ok) set_target_running(true);
    return ok;
}
bool DebugRpcTransport::step(uint32_t timeout)
{
    invalidate_memory_cache();
    std::vector<uint8_t> p; put32(p, timeout);
    const bool ok = request(Command::Step, p.data(), p.size()).status == 0;
    if (ok) {
        set_target_running(false);
        prefetch_working_set();
    }
    return ok;
}
bool DebugRpcTransport::state(uint32_t &dhcsr)
{
    auto r = request(Command::ReadState); if (r.status || r.data.size() != 4) return false;
    dhcsr = get32(r.data.data());
    const bool halted = (dhcsr & (1u << 17)) != 0;
    set_target_running(!halted);
    if (halted) prefetch_working_set();
    return true;
}

bool DebugRpcTransport::read_memory(uint32_t address, uint8_t *data, size_t length)
{
    refresh_live_snapshot_if_due();
    // While Cortex-M is halted, code and SRAM are stable. Keil asks for many
    // adjacent 1/2/4/32-byte values one call at a time; over a public relay
    // that otherwise costs one RTT per value. Cache 1 KiB aligned lines and
    // invalidate them on every run/step/reset/halt/write operation.
    const uint64_t end_address = uint64_t(address) + length;
    const bool cacheable = length && end_address <= 0x100000000ull &&
        ((address >= 0x08000000u && end_address <= 0x10000000ull) ||
         (address >= 0x20000000u && end_address <= 0x40000000ull));
    if (cacheable) {
        constexpr uint32_t kLineSize = 2048;
        while (length) {
            const uint32_t base = address & ~(kLineSize - 1u);
            const size_t offset = address - base;
            const size_t amount = std::min<size_t>(length, kLineSize - offset);
            std::vector<uint8_t> line;
            uint64_t generation = 0;
            {
                std::lock_guard<std::mutex> lock(cache_mutex_);
                if (memory_working_set_.size() < 256)
                    memory_working_set_.insert(base);
                auto found = memory_cache_.find(base);
                if (found != memory_cache_.end()) line = found->second;
                generation = cache_generation_;
            }
            if (line.empty()) {
                std::vector<uint8_t> payload; put32(payload, base); put16(payload, kLineSize);
                auto response = request(Command::ReadMemory, payload.data(), payload.size());
                if (response.status || response.data.size() != kLineSize) return false;
                line = std::move(response.data);
                std::lock_guard<std::mutex> lock(cache_mutex_);
                // Avoid clear-all cache thrashing in projects whose variables
                // and code span more than 64 lines. The PC can cheaply retain
                // a 2 MiB halted-target snapshot.
                if (memory_cache_.size() >= 1024 &&
                    memory_cache_.find(base) == memory_cache_.end())
                    memory_cache_.erase(memory_cache_.begin());
                if (memory_working_set_.size() < 256)
                    memory_working_set_.insert(base);
                // A run/halt transition invalidated the cache while this line
                // was in flight; returning it is fine, poisoning the fresh
                // post-transition cache with it is not.
                if (cache_generation_ == generation)
                    memory_cache_[base] = line;
            }
            std::memcpy(data, line.data() + offset, amount);
            data += amount; address += static_cast<uint32_t>(amount); length -= amount;
        }
        return true;
    }
    while (length) {
        const uint16_t amount = static_cast<uint16_t>(std::min<size_t>(length, 2048));
        std::vector<uint8_t> p; put32(p, address); put16(p, amount);
        auto r = request(Command::ReadMemory, p.data(), p.size());
        if (r.status || r.data.size() != amount) return false;
        std::memcpy(data, r.data.data(), amount);
        data += amount; address += amount; length -= amount;
    }
    return true;
}

bool DebugRpcTransport::write_memory(uint32_t address, const uint8_t *data, size_t length)
{
    invalidate_memory_cache();
    while (length) {
        const size_t amount = std::min<size_t>(length, 2048);
        std::vector<uint8_t> p; put32(p, address); p.insert(p.end(), data, data + amount);
        if (request(Command::WriteMemory, p.data(), p.size()).status) return false;
        data += amount; address += static_cast<uint32_t>(amount); length -= amount;
    }
    return true;
}
bool DebugRpcTransport::read_registers(uint32_t mask, std::unordered_map<unsigned, uint32_t> &values)
{
    refresh_live_snapshot_if_due();
    // Keil often requests registers individually while constructing Locals and
    // Watch. Fetch all of them once per halt and serve later requests locally.
    for (int attempt = 0; attempt < 2; ++attempt) {
        uint64_t generation = 0;
        {
            std::lock_guard<std::mutex> lock(cache_mutex_);
            if (register_cache_valid_) {
                values.clear();
                for (unsigned reg = 0; reg < 21; ++reg)
                    if (mask & (1u << reg)) values[reg] = register_cache_[reg];
                return true;
            }
            generation = cache_generation_;
        }
        constexpr uint32_t kAllRegisters = 0x001FFFFFu;
        std::vector<uint8_t> p; put32(p, kAllRegisters);
        auto r = request(Command::ReadRegisters, p.data(), p.size());
        if (r.status || r.data.size() < 4) return false;
        const uint32_t returned = get32(r.data.data()); size_t pos = 4; values.clear();
        std::unordered_map<unsigned, uint32_t> fetched;
        bool ok = true;
        for (unsigned reg = 0; reg < 21 && ok; ++reg) if (returned & (1u << reg)) {
            if (pos + 4 > r.data.size()) { ok = false; break; }
            fetched[reg] = get32(r.data.data() + pos); pos += 4;
        }
        if (!ok || pos != r.data.size()) { fail("invalid register response length"); return false; }
        {
            std::lock_guard<std::mutex> lock(cache_mutex_);
            if (cache_generation_ != generation) {
                // Run state changed while the fetch was in flight (for
                // example the target halted at a breakpoint). The fetched set
                // is stale; retry once against the new state.
                if (attempt == 0) continue;
                return false;
            }
            register_cache_ = fetched;
            register_cache_valid_ = true;
        }
        for (unsigned reg = 0; reg < 21; ++reg)
            if (mask & (1u << reg)) values[reg] = fetched[reg];
        return true;
    }
    return false;
}
bool DebugRpcTransport::write_registers(const std::unordered_map<unsigned, uint32_t> &values)
{
    if (values.size() > 21) { fail("too many register values"); return false; }
    std::vector<uint8_t> p{static_cast<uint8_t>(values.size())};
    for (unsigned reg = 0; reg < 21; ++reg) {
        auto value = values.find(reg);
        if (value == values.end()) continue;
        p.push_back(static_cast<uint8_t>(reg));
        put32(p, value->second);
    }
    const bool ok = request(Command::WriteRegisters, p.data(), p.size()).status == 0;
    if (ok) {
        std::lock_guard<std::mutex> lock(cache_mutex_);
        register_cache_valid_ = false;
        register_cache_.clear();
    }
    return ok;
}
bool DebugRpcTransport::write_register(unsigned reg, uint32_t value)
{
    if (reg >= 21) { fail("invalid register number"); return false; }
    std::vector<uint8_t> p{1, static_cast<uint8_t>(reg)}; put32(p, value);
    const bool ok = request(Command::WriteRegisters, p.data(), p.size()).status == 0;
    if (ok) {
        std::lock_guard<std::mutex> lock(cache_mutex_);
        register_cache_valid_ = false;
        register_cache_.clear();
    }
    return ok;
}
bool DebugRpcTransport::set_breakpoint(uint8_t slot, uint32_t address)
{
    std::vector<uint8_t> p{slot}; put32(p, address);
    return request(Command::SetBreakpoint, p.data(), p.size()).status == 0;
}
bool DebugRpcTransport::clear_breakpoint(uint8_t slot)
{
    return request(Command::ClearBreakpoint, &slot, 1).status == 0;
}
bool DebugRpcTransport::run_to(uint32_t address, uint32_t timeout_ms)
{
    invalidate_memory_cache();
    std::vector<uint8_t> payload;
    put32(payload, address);
    put32(payload, timeout_ms);
    const bool ok = request(Command::RunTo, payload.data(), payload.size()).status == 0;
    if (ok) {
        set_target_running(false);
        prefetch_working_set();
    }
    return ok;
}

} // namespace esp_dap
