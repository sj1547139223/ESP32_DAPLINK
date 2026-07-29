#include "flash_rpc_transport.h"

#include <algorithm>
#include <array>
#include <cstdio>
#include <vector>

namespace {
int fail(const char *stage, const esp_dap::FlashRpcTransport &transport)
{
    std::fprintf(stderr, "FAIL: %s: %s\n", stage, transport.last_error().c_str());
    return 1;
}
}

int main()
{
    constexpr uint32_t session = 0x46534D4B; // "FSMK"
    constexpr uint32_t start = 0x08000000;
    std::vector<uint8_t> image(39584);
    for (size_t i = 0; i < image.size(); ++i)
        image[i] = static_cast<uint8_t>((i * 37 + 11) & 0xFF);

    const uint32_t crc = esp_dap::flash_crc32(image.data(), image.size());
    std::array<uint8_t, 32> sha{};
    if (!esp_dap::flash_sha256(image.data(), image.size(), sha)) {
        std::fputs("FAIL: calculate SHA-256\n", stderr);
        return 1;
    }

    std::vector<uint8_t> algorithm(4096);
    algorithm[0] = 0x7F; algorithm[1] = 'E'; algorithm[2] = 'L'; algorithm[3] = 'F';
    for (size_t i = 4; i < algorithm.size(); ++i)
        algorithm[i] = static_cast<uint8_t>((i * 17 + 3) & 0xFF);
    esp_dap::AlgorithmMetadata metadata{};
    metadata.flash_start = start;
    metadata.flash_size = 0x20000;
    metadata.ram_start = 0x20000000;
    metadata.ram_size = 0x8000;
    metadata.target_core = 4;
    metadata.abi_flags = 1;
    metadata.name = "fixture.FLM";

    esp_dap::FlashRpcTransport transport;
    if (!transport.open("127.0.0.1", 33245)) return fail("connect", transport);
    std::array<uint8_t, 32> algorithm_digest{};
    bool cache_hit = false;
    if (!transport.ensure_algorithm(metadata, algorithm.data(), algorithm.size(),
                                    algorithm_digest, cache_hit) || cache_hit)
        return fail("ALGO upload", transport);
    if (!transport.ensure_algorithm(metadata, algorithm.data(), algorithm.size(),
                                    algorithm_digest, cache_hit) || !cache_hit)
        return fail("ALGO cache hit", transport);
    std::vector<std::array<uint8_t, 32>> algorithms{algorithm_digest};
    bool image_cache_hit = false;
    if (!transport.begin(session, start, static_cast<uint32_t>(image.size()), crc,
                         0x07, 8000000, algorithms, sha, image_cache_hit) ||
        image_cache_hit)
        return fail("FLASH_BEGIN cache miss", transport);
    for (uint32_t offset = 0; offset < image.size();) {
        const size_t amount = std::min<size_t>(1024, image.size() - offset);
        if (!transport.data(session, offset, image.data() + offset, amount))
            return fail("FLASH_DATA", transport);
        offset += static_cast<uint32_t>(amount);
    }
    esp_dap::FlashResult result{};
    if (!transport.end(session, crc, sha, result)) return fail("FLASH_END", transport);
    if (result.state != 2 || result.total != image.size() || result.crc32 != crc ||
        result.verify_ok != 1 || result.sha256 != sha) {
        std::fputs("FAIL: flash completion fields\n", stderr);
        return 1;
    }

    // The second identical transaction reuses the probe-side image and sends
    // no FLASH_DATA chunks.
    const uint32_t cached_session = session + 1;
    image_cache_hit = false;
    if (!transport.begin(cached_session, start, static_cast<uint32_t>(image.size()), crc,
                         0x07, 8000000, algorithms, sha, image_cache_hit) ||
        !image_cache_hit)
        return fail("FLASH_BEGIN image cache hit", transport);
    result = {};
    if (!transport.end(cached_session, crc, sha, result) ||
        result.state != 2 || result.sha256 != sha)
        return fail("FLASH_END cached image", transport);
    std::puts("PASS: C++ FLM/image cache + FLASH_BEGIN/DATA/END -> mock flash service");
    return 0;
}
