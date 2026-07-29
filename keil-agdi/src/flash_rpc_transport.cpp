#include "flash_rpc_transport.h"

#include <algorithm>
#include <cstring>
#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>
#include <wincrypt.h>

namespace {
void put32(std::vector<uint8_t> &v, uint32_t x)
{
    v.push_back(static_cast<uint8_t>(x));
    v.push_back(static_cast<uint8_t>(x >> 8));
    v.push_back(static_cast<uint8_t>(x >> 16));
    v.push_back(static_cast<uint8_t>(x >> 24));
}

uint32_t get32(const uint8_t *p)
{
    return p[0] | (uint32_t(p[1]) << 8) | (uint32_t(p[2]) << 16) |
           (uint32_t(p[3]) << 24);
}
}

namespace esp_dap {

FlashRpcTransport::FlashRpcTransport()
{
    WSADATA data{};
    WSAStartup(MAKEWORD(2, 2), &data);
}

FlashRpcTransport::~FlashRpcTransport()
{
    close();
    WSACleanup();
}

bool FlashRpcTransport::open(const char *host, uint16_t port)
{
    std::lock_guard<std::mutex> lock(mutex_);
    if (socket_ != INVALID_SOCKET) return true;
    SOCKET s = ::socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (s == INVALID_SOCKET) {
        fail("flash RPC socket failed");
        return false;
    }
    sockaddr_in address{};
    address.sin_family = AF_INET;
    address.sin_port = htons(port);
    if (inet_pton(AF_INET, host, &address.sin_addr) != 1 ||
        ::connect(s, reinterpret_cast<sockaddr *>(&address), sizeof(address)) == SOCKET_ERROR) {
        closesocket(s);
        fail("connect to flash service failed");
        return false;
    }
    DWORD timeout = 180000;
    setsockopt(s, SOL_SOCKET, SO_RCVTIMEO,
               reinterpret_cast<const char *>(&timeout), sizeof(timeout));
    setsockopt(s, SOL_SOCKET, SO_SNDTIMEO,
               reinterpret_cast<const char *>(&timeout), sizeof(timeout));
    // Small request/response RPCs suffer badly from Nagle + delayed-ACK
    // interaction over the relay link; send every request immediately.
    BOOL no_delay = TRUE;
    setsockopt(s, IPPROTO_TCP, TCP_NODELAY,
               reinterpret_cast<const char *>(&no_delay), sizeof(no_delay));
    socket_ = s;
    last_error_.clear();
    return true;
}

void FlashRpcTransport::close()
{
    std::lock_guard<std::mutex> lock(mutex_);
    if (socket_ != INVALID_SOCKET) closesocket(static_cast<SOCKET>(socket_));
    socket_ = INVALID_SOCKET;
}

bool FlashRpcTransport::is_open() const { return socket_ != INVALID_SOCKET; }
void FlashRpcTransport::fail(const std::string &message) { last_error_ = message; }
std::string FlashRpcTransport::last_error() const
{
    std::lock_guard<std::mutex> lock(mutex_);
    return last_error_;
}

bool FlashRpcTransport::send_all(const uint8_t *data, size_t length)
{
    while (length) {
        int sent = ::send(static_cast<SOCKET>(socket_),
                          reinterpret_cast<const char *>(data),
                          static_cast<int>(length), 0);
        if (sent <= 0) return false;
        data += sent;
        length -= sent;
    }
    return true;
}

bool FlashRpcTransport::recv_all(uint8_t *data, size_t length)
{
    while (length) {
        int received = ::recv(static_cast<SOCKET>(socket_),
                              reinterpret_cast<char *>(data),
                              static_cast<int>(length), 0);
        if (received <= 0) return false;
        data += received;
        length -= received;
    }
    return true;
}

FlashRpcTransport::Response FlashRpcTransport::request(
    FlashCommand command, const uint8_t *data, size_t length)
{
    std::lock_guard<std::mutex> lock(mutex_);
    Response out;
    if (socket_ == INVALID_SOCKET) {
        fail("flash transport is closed");
        return out;
    }
    if (length > 65530) {
        fail("flash RPC request is too large");
        return out;
    }
    uint32_t sequence = sequence_++;
    if (!sequence) sequence = sequence_++;
    std::vector<uint8_t> frame;
    frame.reserve(5 + length);
    put32(frame, sequence);
    frame.push_back(static_cast<uint8_t>(command));
    if (length) frame.insert(frame.end(), data, data + length);
    const uint16_t size = static_cast<uint16_t>(frame.size());
    uint8_t header[2] = {static_cast<uint8_t>(size >> 8), static_cast<uint8_t>(size)};
    if (!send_all(header, sizeof(header)) || !send_all(frame.data(), frame.size())) {
        fail("flash RPC send failed");
        return out;
    }
    while (true) {
        if (!recv_all(header, sizeof(header))) {
            fail("flash RPC response header failed");
            return out;
        }
        const uint16_t response_size = (uint16_t(header[0]) << 8) | header[1];
        if (response_size < 6 || response_size > 2048) {
            fail("invalid flash RPC response size");
            return out;
        }
        std::vector<uint8_t> response(response_size);
        if (!recv_all(response.data(), response.size())) {
            fail("flash RPC response failed");
            return out;
        }
        if (get32(response.data()) != sequence) {
            fail("flash RPC sequence mismatch");
            return out;
        }
        if (response[4] == static_cast<uint8_t>(FlashCommand::Progress)) {
            if (response[5] != 0 || response.size() != 22) {
                fail("invalid FLASH_PROGRESS response");
                return out;
            }
            const uint32_t phase = get32(response.data() + 6);
            const uint32_t address = get32(response.data() + 10);
            const uint32_t completed = get32(response.data() + 14);
            const uint32_t total = get32(response.data() + 18);
            const bool keep_going = !progress_callback_ || progress_callback_(
                phase, address, completed, total, progress_context_);
            const uint8_t control = keep_going ? 0 : 1;
            if (!send_all(&control, 1)) {
                fail("FLASH_PROGRESS acknowledgement failed");
                return out;
            }
            continue;
        }
        if (response[4] != static_cast<uint8_t>(command)) {
            fail("flash RPC command mismatch");
            return out;
        }
        out.status = response[5];
        out.data.assign(response.begin() + 6, response.end());
        if (out.status) {
            std::string message = "flash service returned status " +
                                  std::to_string(out.status);
            if (!out.data.empty()) {
                std::string detail(out.data.begin(), out.data.end());
                detail.erase(std::remove_if(detail.begin(), detail.end(),
                    [](unsigned char c) { return c < 0x20 || c > 0x7e; }),
                    detail.end());
                if (!detail.empty()) message += ": " + detail;
            }
            fail(message);
        } else {
            last_error_.clear();
        }
        break;
    }
    return out;
}

bool FlashRpcTransport::ensure_algorithm(
    const AlgorithmMetadata &metadata, const uint8_t *image, size_t length,
    std::array<uint8_t, 32> &digest, bool &cache_hit)
{
    cache_hit = false;
    if ((!image && length) || length > 0xFFFFFFFFu || metadata.name.size() > 0xFFFF) {
        fail("invalid flash algorithm image or metadata");
        return false;
    }
    if (!flash_sha256(image, length, digest)) {
        fail("flash algorithm SHA-256 calculation failed");
        return false;
    }
    const uint32_t crc = flash_crc32(image, length);
    std::vector<uint8_t> declare;
    declare.insert(declare.end(), digest.begin(), digest.end());
    put32(declare, static_cast<uint32_t>(length)); put32(declare, crc);
    put32(declare, metadata.flash_start); put32(declare, metadata.flash_size);
    put32(declare, metadata.ram_start); put32(declare, metadata.ram_size);
    put32(declare, metadata.rw_base); put32(declare, metadata.target_core);
    put32(declare, metadata.abi_flags);
    const uint16_t name_length = static_cast<uint16_t>(metadata.name.size());
    declare.push_back(static_cast<uint8_t>(name_length));
    declare.push_back(static_cast<uint8_t>(name_length >> 8));
    declare.insert(declare.end(), metadata.name.begin(), metadata.name.end());
    Response declared = request(FlashCommand::AlgorithmDeclare,
                                declare.data(), declare.size());
    if (declared.status || declared.data.size() != 12) return false;
    const uint32_t cache_state = get32(declared.data.data());
    uint32_t offset = get32(declared.data.data() + 4);
    if (get32(declared.data.data() + 8) != length || offset > length) {
        fail("invalid ALGO_DECLARE response");
        return false;
    }
    if (cache_state == 1) {
        cache_hit = true;
        return offset == length;
    }
    if (cache_state != 2) {
        fail("unexpected ALGO_DECLARE cache state");
        return false;
    }
    while (offset < length) {
        const size_t amount = std::min<size_t>(1024, length - offset);
        std::vector<uint8_t> chunk;
        chunk.insert(chunk.end(), digest.begin(), digest.end());
        put32(chunk, offset);
        put32(chunk, flash_crc32(image + offset, amount));
        chunk.insert(chunk.end(), image + offset, image + offset + amount);
        Response sent = request(FlashCommand::AlgorithmData, chunk.data(), chunk.size());
        if (sent.status || sent.data.size() != 8 ||
            get32(sent.data.data()) != 2 ||
            get32(sent.data.data() + 4) != offset + amount) {
            if (!sent.status) fail("invalid ALGO_DATA response");
            return false;
        }
        offset += static_cast<uint32_t>(amount);
    }
    std::vector<uint8_t> finish;
    finish.insert(finish.end(), digest.begin(), digest.end());
    put32(finish, crc);
    Response ended = request(FlashCommand::AlgorithmEnd, finish.data(), finish.size());
    if (ended.status || ended.data.size() != 12 ||
        get32(ended.data.data()) != 3 ||
        get32(ended.data.data() + 4) != length ||
        get32(ended.data.data() + 8) != crc) {
        if (!ended.status) fail("invalid ALGO_END response");
        return false;
    }
    return true;
}

bool FlashRpcTransport::begin(
    uint32_t session, uint32_t start, uint32_t total,
    uint32_t image_crc32, uint32_t flags, uint32_t clock_hz,
    const std::vector<std::array<uint8_t, 32>> &algorithms,
    const std::array<uint8_t, 32> &image_sha256,
    bool &image_cache_hit)
{
    std::vector<uint8_t> p;
    put32(p, session); put32(p, start); put32(p, total);
    put32(p, image_crc32); put32(p, flags);
    if (!algorithms.empty()) {
        put32(p, clock_hz);
        put32(p, static_cast<uint32_t>(algorithms.size()));
        for (const auto &digest : algorithms)
            p.insert(p.end(), digest.begin(), digest.end());
        p.insert(p.end(), image_sha256.begin(), image_sha256.end());
    }
    image_cache_hit = false;
    Response r = request(FlashCommand::Begin, p.data(), p.size());
    if (r.status || r.data.size() != 12 || get32(r.data.data()) != 1) {
        if (!r.status) fail("invalid FLASH_BEGIN response");
        return false;
    }
    const uint32_t received = get32(r.data.data() + 4);
    const uint32_t next_address = get32(r.data.data() + 8);
    if (!((received == 0 && next_address == start) ||
          (received == total && next_address == start + total))) {
        fail("invalid FLASH_BEGIN cache state");
        return false;
    }
    image_cache_hit = received == total;
    return true;
}

bool FlashRpcTransport::data(uint32_t session, uint32_t offset,
                             const uint8_t *bytes, size_t length)
{
    if ((!bytes && length) || length > 1024) {
        fail("invalid flash data chunk");
        return false;
    }
    std::vector<uint8_t> p;
    p.reserve(12 + length);
    put32(p, session); put32(p, offset); put32(p, flash_crc32(bytes, length));
    if (length) p.insert(p.end(), bytes, bytes + length);
    Response r = request(FlashCommand::Data, p.data(), p.size());
    return r.status == 0 && r.data.size() == 12 &&
           get32(r.data.data()) == 1 &&
           get32(r.data.data() + 4) == offset + length;
}

bool FlashRpcTransport::end(uint32_t session, uint32_t image_crc32,
                            const std::array<uint8_t, 32> &sha256,
                            FlashResult &result)
{
    std::vector<uint8_t> p;
    put32(p, session); put32(p, image_crc32);
    p.insert(p.end(), sha256.begin(), sha256.end());
    Response r = request(FlashCommand::End, p.data(), p.size());
    if (r.status || r.data.size() != 48 || get32(r.data.data()) != 2) return false;
    result.state = get32(r.data.data());
    result.total = get32(r.data.data() + 4);
    result.crc32 = get32(r.data.data() + 8);
    result.verify_ok = get32(r.data.data() + 12);
    std::copy(r.data.begin() + 16, r.data.end(), result.sha256.begin());
    return true;
}

bool FlashRpcTransport::abort(uint32_t session)
{
    std::vector<uint8_t> p;
    put32(p, session);
    Response r = request(FlashCommand::Abort, p.data(), p.size());
    return r.status == 0 && r.data.size() == 4 &&
           get32(r.data.data()) == 3;
}


void FlashRpcTransport::set_progress_callback(FlashProgressCallback callback,
                                              void *context)
{
    std::lock_guard<std::mutex> lock(mutex_);
    progress_callback_ = callback;
    progress_context_ = context;
}

uint32_t flash_crc32(const uint8_t *data, size_t length)
{
    uint32_t crc = 0xFFFFFFFFu;
    for (size_t i = 0; i < length; ++i) {
        crc ^= data[i];
        for (unsigned bit = 0; bit < 8; ++bit)
            crc = (crc >> 1) ^ (0xEDB88320u & (0u - (crc & 1u)));
    }
    return ~crc;
}

bool flash_sha256(const uint8_t *data, size_t length,
                  std::array<uint8_t, 32> &digest)
{
    if (!data && length) return false;
    HCRYPTPROV provider = 0;
    HCRYPTHASH hash = 0;
    bool ok = CryptAcquireContextA(&provider, nullptr, nullptr, PROV_RSA_AES,
                                   CRYPT_VERIFYCONTEXT) != FALSE &&
              CryptCreateHash(provider, CALG_SHA_256, 0, 0, &hash) != FALSE;
    const uint8_t *cursor = data;
    size_t remaining = length;
    while (ok && remaining) {
        const DWORD amount = static_cast<DWORD>(
            std::min<size_t>(remaining, static_cast<size_t>(0x7FFFFFFF)));
        ok = CryptHashData(hash, cursor, amount, 0) != FALSE;
        cursor += amount;
        remaining -= amount;
    }
    DWORD digest_size = static_cast<DWORD>(digest.size());
    if (ok) ok = CryptGetHashParam(hash, HP_HASHVAL, digest.data(), &digest_size, 0) != FALSE &&
                 digest_size == digest.size();
    if (hash) CryptDestroyHash(hash);
    if (provider) CryptReleaseContext(provider, 0);
    return ok;
}

} // namespace esp_dap
