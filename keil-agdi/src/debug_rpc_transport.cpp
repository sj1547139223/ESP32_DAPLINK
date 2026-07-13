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
}
DebugRpcTransport::~DebugRpcTransport() { close(); WSACleanup(); }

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
    socket_ = s;
    last_error_.clear();
    return true;
}

void DebugRpcTransport::close()
{
    std::lock_guard<std::mutex> lock(mutex_);
    if (socket_ != INVALID_SOCKET) closesocket(static_cast<SOCKET>(socket_));
    socket_ = INVALID_SOCKET;
}
bool DebugRpcTransport::is_open() const { return socket_ != INVALID_SOCKET; }
void DebugRpcTransport::fail(const std::string &message) { last_error_ = message; }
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
    if (response_size < 6 || response_size > 2048) { fail("invalid debug RPC response size"); return out; }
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
    auto r = request(Command::Connect); if (r.status || r.data.size() != 4) return false;
    dpidr = get32(r.data.data()); return true;
}
bool DebugRpcTransport::detach() { return request(Command::Disconnect).status == 0; }
bool DebugRpcTransport::reset(bool halt_after) { uint8_t v = halt_after; return request(Command::Reset, &v, 1).status == 0; }
bool DebugRpcTransport::halt(uint32_t timeout) { std::vector<uint8_t> p; put32(p, timeout); return request(Command::Halt, p.data(), p.size()).status == 0; }
bool DebugRpcTransport::run() { return request(Command::Run).status == 0; }
bool DebugRpcTransport::step(uint32_t timeout) { std::vector<uint8_t> p; put32(p, timeout); return request(Command::Step, p.data(), p.size()).status == 0; }
bool DebugRpcTransport::state(uint32_t &dhcsr)
{
    auto r = request(Command::ReadState); if (r.status || r.data.size() != 4) return false;
    dhcsr = get32(r.data.data()); return true;
}

bool DebugRpcTransport::read_memory(uint32_t address, uint8_t *data, size_t length)
{
    while (length) {
        const uint16_t amount = static_cast<uint16_t>(std::min<size_t>(length, 1024));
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
    while (length) {
        const size_t amount = std::min<size_t>(length, 1024);
        std::vector<uint8_t> p; put32(p, address); p.insert(p.end(), data, data + amount);
        if (request(Command::WriteMemory, p.data(), p.size()).status) return false;
        data += amount; address += static_cast<uint32_t>(amount); length -= amount;
    }
    return true;
}
bool DebugRpcTransport::read_registers(uint32_t mask, std::unordered_map<unsigned, uint32_t> &values)
{
    std::vector<uint8_t> p; put32(p, mask);
    auto r = request(Command::ReadRegisters, p.data(), p.size());
    if (r.status || r.data.size() < 4) return false;
    const uint32_t returned = get32(r.data.data()); size_t pos = 4; values.clear();
    for (unsigned reg = 0; reg < 21; ++reg) if (returned & (1u << reg)) {
        if (pos + 4 > r.data.size()) return false;
        values[reg] = get32(r.data.data() + pos); pos += 4;
    }
    return true;
}
bool DebugRpcTransport::write_register(unsigned reg, uint32_t value)
{
    std::vector<uint8_t> p{1, static_cast<uint8_t>(reg)}; put32(p, value);
    return request(Command::WriteRegisters, p.data(), p.size()).status == 0;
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

} // namespace esp_dap
