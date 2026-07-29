#pragma once

#include <array>
#include <cstddef>
#include <cstdint>
#include <mutex>
#include <string>
#include <vector>

namespace esp_dap {

enum class FlashCommand : uint8_t {
    Begin = 0x40,
    Data = 0x41,
    End = 0x42,
    Abort = 0x43,
    AlgorithmDeclare = 0x44,
    AlgorithmData = 0x45,
    AlgorithmEnd = 0x46,
    Progress = 0x47,
};

using FlashProgressCallback = bool (*)(uint32_t phase, uint32_t address,
                                       uint32_t completed, uint32_t total,
                                       void *context);

struct AlgorithmMetadata {
    uint32_t flash_start = 0;
    uint32_t flash_size = 0;
    uint32_t ram_start = 0;
    uint32_t ram_size = 0;
    uint32_t rw_base = 0xFFFFFFFFu;
    uint32_t target_core = 0;
    uint32_t abi_flags = 0;
    std::string name;
};

struct FlashResult {
    uint32_t state = 0;
    uint32_t total = 0;
    uint32_t crc32 = 0;
    uint32_t verify_ok = 0;
    std::array<uint8_t, 32> sha256{};
};

// Transaction-oriented flash image uploader.  This deliberately uses a
// separate TCP connection from the latency-sensitive debug RPC stream: a
// future remote node can queue/verify the whole image before running its FLM.
class FlashRpcTransport {
public:
    FlashRpcTransport();
    ~FlashRpcTransport();

    bool open(const char *host = "127.0.0.1", uint16_t port = 3245);
    void close();
    bool is_open() const;

    bool ensure_algorithm(const AlgorithmMetadata &metadata,
                          const uint8_t *image, size_t length,
                          std::array<uint8_t, 32> &digest, bool &cache_hit);
    bool begin(uint32_t session, uint32_t start, uint32_t total,
               uint32_t image_crc32, uint32_t flags,
               uint32_t clock_hz,
               const std::vector<std::array<uint8_t, 32>> &algorithms,
               const std::array<uint8_t, 32> &image_sha256,
               bool &image_cache_hit);
    bool data(uint32_t session, uint32_t offset, const uint8_t *bytes,
              size_t length);
    bool end(uint32_t session, uint32_t image_crc32,
             const std::array<uint8_t, 32> &sha256, FlashResult &result);
    bool abort(uint32_t session);
    void set_progress_callback(FlashProgressCallback callback, void *context);
    std::string last_error() const;

private:
    struct Response {
        uint8_t status = 0xFF;
        std::vector<uint8_t> data;
    };

    Response request(FlashCommand command, const uint8_t *data, size_t length);
    bool send_all(const uint8_t *data, size_t length);
    bool recv_all(uint8_t *data, size_t length);
    void fail(const std::string &message);

    mutable std::mutex mutex_;
    uintptr_t socket_ = static_cast<uintptr_t>(~0ull);
    uint32_t sequence_ = 1;
    std::string last_error_;
    FlashProgressCallback progress_callback_ = nullptr;
    void *progress_context_ = nullptr;
};

uint32_t flash_crc32(const uint8_t *data, size_t length);
bool flash_sha256(const uint8_t *data, size_t length,
                  std::array<uint8_t, 32> &digest);

} // namespace esp_dap
