#include "flash_rpc.h"

#include <algorithm>
#include <array>
#include <cstring>
#include <string>
#include <vector>

#include "board_config.h"
#include "esp_err.h"
#include "esp_check.h"
#include "esp_log.h"
#include "esp_rom_sys.h"
#include "flash_algo.h"
#include "hex_parser.h"
#include "mbedtls/sha256.h"
#include "target_debug.h"
#include "target_probe.h"

namespace {

const char *kTag = "flash_rpc";
flash_rpc::ProgressSink g_progress_sink = nullptr;
void *g_progress_context = nullptr;
uint32_t g_progress_sequence = 0;

bool forward_progress(uint32_t phase, uint32_t address,
                      uint32_t completed, uint32_t total, void *)
{
    return !g_progress_sink || g_progress_sink(
        g_progress_sequence, phase, address, completed, total,
        g_progress_context);
}

constexpr uint8_t kCmdBegin = 0x40;
constexpr uint8_t kCmdData = 0x41;
constexpr uint8_t kCmdEnd = 0x42;
constexpr uint8_t kCmdAbort = 0x43;
constexpr uint8_t kCmdAlgorithmDeclare = 0x44;
constexpr uint8_t kCmdAlgorithmData = 0x45;
constexpr uint8_t kCmdAlgorithmEnd = 0x46;

constexpr uint8_t kStatusOk = 0;
constexpr uint8_t kStatusInvalid = 1;
constexpr uint8_t kStatusBadState = 2;
constexpr uint8_t kStatusSession = 3;
constexpr uint8_t kStatusOrder = 4;
constexpr uint8_t kStatusBounds = 5;
constexpr uint8_t kStatusChunkCrc = 6;
constexpr uint8_t kStatusSize = 7;
constexpr uint8_t kStatusImageCrc = 8;
constexpr uint8_t kStatusImageSha256 = 9;
constexpr uint8_t kStatusAlgorithm = 10;
constexpr uint8_t kStatusTarget = 11;

constexpr uint32_t kStateIdle = 0;
constexpr uint32_t kStateReceiving = 1;
constexpr uint32_t kStateComplete = 2;
constexpr uint32_t kStateAborted = 3;
constexpr uint32_t kAlgorithmHave = 1;
constexpr uint32_t kAlgorithmNeed = 2;
constexpr uint32_t kAlgorithmCached = 3;
constexpr size_t kDigestSize = 32;
constexpr size_t kMaxAlgorithmSize = 256 * 1024;
constexpr size_t kMaxImageSize = 4 * 1024 * 1024;
constexpr size_t kMaxCachedAlgorithms = 4;

uint32_t read32(const uint8_t *p)
{
    return p[0] | (uint32_t(p[1]) << 8) | (uint32_t(p[2]) << 16) |
           (uint32_t(p[3]) << 24);
}

uint16_t read16(const uint8_t *p) { return p[0] | (uint16_t(p[1]) << 8); }

void put32(std::vector<uint8_t> &output, uint32_t value)
{
    output.push_back(static_cast<uint8_t>(value));
    output.push_back(static_cast<uint8_t>(value >> 8));
    output.push_back(static_cast<uint8_t>(value >> 16));
    output.push_back(static_cast<uint8_t>(value >> 24));
}

uint32_t crc32(const uint8_t *data, size_t size)
{
    uint32_t crc = 0xFFFFFFFFu;
    for (size_t i = 0; i < size; ++i) {
        crc ^= data[i];
        for (unsigned bit = 0; bit < 8; ++bit)
            crc = (crc >> 1) ^ (0xEDB88320u & (0u - (crc & 1u)));
    }
    return ~crc;
}

bool sha256(const uint8_t *data, size_t size, std::array<uint8_t, 32> &digest)
{
    return mbedtls_sha256(data, size, digest.data(), 0) == 0;
}

struct AlgorithmMetadata {
    uint32_t file_size = 0;
    uint32_t file_crc32 = 0;
    uint32_t flash_start = 0;
    uint32_t flash_size = 0;
    uint32_t ram_start = 0;
    uint32_t ram_size = 0;
    uint32_t rw_base = 0xFFFFFFFFu;
    uint32_t target_core = 0;
    uint32_t abi_flags = 0;
    std::string name;
};

bool same_metadata(const AlgorithmMetadata &left, const AlgorithmMetadata &right)
{
    return left.file_size == right.file_size &&
           left.file_crc32 == right.file_crc32 &&
           left.flash_start == right.flash_start &&
           left.flash_size == right.flash_size &&
           left.ram_start == right.ram_start &&
           left.ram_size == right.ram_size &&
           left.rw_base == right.rw_base &&
           left.target_core == right.target_core &&
           left.abi_flags == right.abi_flags && left.name == right.name;
}

struct CachedAlgorithm {
    std::array<uint8_t, 32> digest{};
    AlgorithmMetadata metadata;
    std::vector<uint8_t> image;
};

struct PendingAlgorithm {
    bool active = false;
    std::array<uint8_t, 32> digest{};
    AlgorithmMetadata metadata;
    std::vector<uint8_t> image;
};

struct FlashTransaction {
    uint32_t state = kStateIdle;
    uint32_t session = 0;
    uint32_t start = 0;
    uint32_t total = 0;
    uint32_t expected_crc32 = 0;
    uint32_t phase_flags = 0;
    uint32_t clock_hz = 0;
    bool has_expected_sha256 = false;
    bool cache_reused = false;
    std::array<uint8_t, 32> expected_sha256{};
    std::vector<std::array<uint8_t, 32>> algorithms;
    std::vector<uint8_t> image;
};

struct CachedFlashImage {
    bool valid = false;
    uint32_t start = 0;
    uint32_t total = 0;
    uint32_t crc32 = 0;
    std::array<uint8_t, 32> sha256{};
    std::vector<uint8_t> image;
};

std::vector<CachedAlgorithm> g_cache;
PendingAlgorithm g_pending;
FlashTransaction g_flash;
CachedFlashImage g_image_cache;

CachedAlgorithm *find_algorithm(const std::array<uint8_t, 32> &digest)
{
    for (auto &entry : g_cache)
        if (entry.digest == digest) return &entry;
    return nullptr;
}

void start_response(std::vector<uint8_t> &response, uint32_t sequence,
                    uint8_t command, uint8_t status)
{
    response.clear();
    put32(response, sequence);
    response.push_back(command);
    response.push_back(status);
}

bool error_response(std::vector<uint8_t> &response, uint32_t sequence,
                    uint8_t command, uint8_t status, const char *message)
{
    start_response(response, sequence, command, status);
    if (message) response.insert(response.end(), message, message + strlen(message));
    ESP_LOGW(kTag, "command=0x%02x status=%u: %s", command, status,
             message ? message : "error");
    return true;
}

bool parse_digest(const uint8_t *data, size_t size, size_t offset,
                  std::array<uint8_t, 32> &digest)
{
    if (offset + digest.size() > size) return false;
    std::copy(data + offset, data + offset + digest.size(), digest.begin());
    return true;
}

bool ranges_cover_image(const std::vector<std::array<uint8_t, 32>> &algorithms,
                        uint32_t start, uint32_t total)
{
    if (!total) return true;
    std::vector<const CachedAlgorithm *> entries;
    for (const auto &digest : algorithms) {
        CachedAlgorithm *entry = find_algorithm(digest);
        if (!entry) return false;
        entries.push_back(entry);
    }
    std::sort(entries.begin(), entries.end(), [](const auto *a, const auto *b) {
        return a->metadata.flash_start < b->metadata.flash_start;
    });
    uint64_t cursor = start;
    const uint64_t end = uint64_t(start) + total;
    for (const auto *entry : entries) {
        const uint64_t range_start = entry->metadata.flash_start;
        const uint64_t range_end = range_start + entry->metadata.flash_size;
        if (range_end <= cursor) continue;
        if (range_start > cursor) break;
        cursor = std::max(cursor, range_end);
        if (cursor >= end) return true;
    }
    return false;
}

std::vector<hex_parser::Segment> intersect_image(const CachedAlgorithm &algorithm)
{
    std::vector<hex_parser::Segment> output;
    const uint64_t image_start = g_flash.start;
    const uint64_t image_end = image_start + g_flash.image.size();
    const uint64_t algo_start = algorithm.metadata.flash_start;
    const uint64_t algo_end = algo_start + algorithm.metadata.flash_size;
    const uint64_t begin = std::max(image_start, algo_start);
    const uint64_t end = std::min(image_end, algo_end);
    if (begin >= end) return output;
    hex_parser::Segment segment;
    segment.address = static_cast<uint32_t>(begin);
    const size_t offset = static_cast<size_t>(begin - image_start);
    segment.data.assign(g_flash.image.begin() + offset,
                        g_flash.image.begin() + offset + static_cast<size_t>(end - begin));
    output.push_back(std::move(segment));
    return output;
}

std::string g_execution_detail;

esp_err_t execute_flash_transaction()
{
    g_execution_detail.clear();
    if (!forward_progress(flash_algo::kProgressPreparing, 0, 0, 3, nullptr))
        return ESP_ERR_INVALID_STATE;
    target_probe::TargetInfo target;
    ESP_RETURN_ON_ERROR(target_probe::probe(target), kTag, "target connection failed");
    if (!forward_progress(flash_algo::kProgressPreparing, 0, 1, 3, nullptr))
        return ESP_ERR_INVALID_STATE;
    ESP_LOGI(kTag, "Executing dynamic FLM transaction: target=%s algorithms=%u bytes=%lu",
             target.name.c_str(), (unsigned)g_flash.algorithms.size(),
             (unsigned long)g_flash.image.size());

    board_config::set_activity_state(board_config::ActivityState::kProgramming);
    // Hold the core immediately after reset. Letting the user application run
    // here can start IWDG or reconfigure clocks/flash, causing the first FLM
    // EraseSector call to reset the core and time out on every download.
    esp_err_t result = target_debug::reset(true);
    if (result != ESP_OK) {
        g_execution_detail = std::string("pre-reset request: ") + esp_err_to_name(result);
        board_config::set_activity_state(board_config::ActivityState::kIdle);
        return result;
    }
    esp_rom_delay_us(20000);
    if (!forward_progress(flash_algo::kProgressPreparing, 0, 3, 3, nullptr))
        return ESP_ERR_INVALID_STATE;
    constexpr uint32_t phases[] = {
        flash_algo::kPhaseErase,
        flash_algo::kPhaseProgram,
        flash_algo::kPhaseVerify,
    };
    for (uint32_t phase : phases) {
        if (!(g_flash.phase_flags & phase)) continue;
        for (const auto &digest : g_flash.algorithms) {
            CachedAlgorithm *algorithm = find_algorithm(digest);
            if (!algorithm) { result = ESP_ERR_NOT_FOUND; break; }
            std::vector<hex_parser::Segment> segments = intersect_image(*algorithm);
            if (segments.empty()) continue;
            flash_algo::ExecutionConfig config{};
            config.ram_base = algorithm->metadata.ram_start;
            config.ram_size = algorithm->metadata.ram_size;
            config.rw_base = algorithm->metadata.rw_base;
            config.clock_hz = g_flash.clock_hz;
            config.phase_flags = phase;
            config.progress = forward_progress;
            if (phase == flash_algo::kPhaseErase &&
                !forward_progress(flash_algo::kProgressLoadingFlm, 0, 0, 1, nullptr)) {
                result = ESP_ERR_INVALID_STATE;
                break;
            }
            result = flash_algo::program_with_flm_blob(
                algorithm->image.data(), algorithm->image.size(), segments, config);
            if (result == ESP_ERR_TIMEOUT && phase == flash_algo::kPhaseErase) {
                ESP_LOGW(kTag, "Erase timed out; reset target and retry once");
                const esp_err_t reset_result = target_debug::reset(true);
                if (reset_result == ESP_OK) {
                    esp_rom_delay_us(20000);
                    result = flash_algo::program_with_flm_blob(
                        algorithm->image.data(), algorithm->image.size(), segments, config);
                } else {
                    result = reset_result;
                }
            }
            if (result != ESP_OK) {
                const char *phase_name = phase == flash_algo::kPhaseErase ? "erase" :
                    phase == flash_algo::kPhaseProgram ? "program" : "verify";
                g_execution_detail = std::string(phase_name) + ": " + esp_err_to_name(result);
                break;
            }
        }
        if (result != ESP_OK) break;
    }
    if (result == ESP_OK && (g_flash.phase_flags & flash_algo::kPhaseReset))
        result = target_debug::reset(false);
    board_config::set_activity_state(board_config::ActivityState::kIdle);
    return result;
}

bool handle_algorithm_declare(uint32_t sequence, uint8_t command,
                              const uint8_t *payload, size_t size,
                              std::vector<uint8_t> &response)
{
    if (size < 70)
        return error_response(response, sequence, command, kStatusInvalid, "algo declare short");
    std::array<uint8_t, 32> digest{};
    parse_digest(payload, size, 0, digest);
    AlgorithmMetadata metadata;
    metadata.file_size = read32(payload + 32);
    metadata.file_crc32 = read32(payload + 36);
    metadata.flash_start = read32(payload + 40);
    metadata.flash_size = read32(payload + 44);
    metadata.ram_start = read32(payload + 48);
    metadata.ram_size = read32(payload + 52);
    metadata.rw_base = read32(payload + 56);
    metadata.target_core = read32(payload + 60);
    metadata.abi_flags = read32(payload + 64);
    const uint16_t name_size = read16(payload + 68);
    if (size != 70 + name_size || !metadata.file_size ||
        metadata.file_size > kMaxAlgorithmSize || !metadata.flash_size ||
        !metadata.ram_size)
        return error_response(response, sequence, command, kStatusInvalid, "algo metadata");
    metadata.name.assign(reinterpret_cast<const char *>(payload + 70), name_size);

    if (CachedAlgorithm *cached = find_algorithm(digest)) {
        if (!same_metadata(cached->metadata, metadata))
            return error_response(response, sequence, command, kStatusAlgorithm, "algo metadata differs");
        start_response(response, sequence, command, kStatusOk);
        put32(response, kAlgorithmHave);
        put32(response, metadata.file_size);
        put32(response, metadata.file_size);
        ESP_LOGI(kTag, "ALGO_HAVE %s (%lu bytes)", metadata.name.c_str(),
                 (unsigned long)metadata.file_size);
        return true;
    }

    if (!g_pending.active || g_pending.digest != digest ||
        !same_metadata(g_pending.metadata, metadata)) {
        g_pending = {};
        g_pending.active = true;
        g_pending.digest = digest;
        g_pending.metadata = metadata;
        g_pending.image.reserve(metadata.file_size);
    }
    start_response(response, sequence, command, kStatusOk);
    put32(response, kAlgorithmNeed);
    put32(response, static_cast<uint32_t>(g_pending.image.size()));
    put32(response, metadata.file_size);
    ESP_LOGI(kTag, "ALGO_NEED %s offset=%u/%lu", metadata.name.c_str(),
             (unsigned)g_pending.image.size(), (unsigned long)metadata.file_size);
    return true;
}

bool handle_algorithm_data(uint32_t sequence, uint8_t command,
                           const uint8_t *payload, size_t size,
                           std::vector<uint8_t> &response)
{
    if (size <= 40 || !g_pending.active)
        return error_response(response, sequence, command, kStatusBadState, "algo upload inactive");
    std::array<uint8_t, 32> digest{};
    parse_digest(payload, size, 0, digest);
    if (digest != g_pending.digest)
        return error_response(response, sequence, command, kStatusAlgorithm, "algo digest");
    const uint32_t offset = read32(payload + 32);
    const uint32_t supplied_crc = read32(payload + 36);
    const uint8_t *data = payload + 40;
    const size_t amount = size - 40;
    if (offset != g_pending.image.size())
        return error_response(response, sequence, command, kStatusOrder, "algo offset");
    if (size_t(offset) + amount > g_pending.metadata.file_size)
        return error_response(response, sequence, command, kStatusBounds, "algo bounds");
    if (crc32(data, amount) != supplied_crc)
        return error_response(response, sequence, command, kStatusChunkCrc, "algo chunk crc");
    g_pending.image.insert(g_pending.image.end(), data, data + amount);
    start_response(response, sequence, command, kStatusOk);
    put32(response, kAlgorithmNeed);
    put32(response, static_cast<uint32_t>(g_pending.image.size()));
    return true;
}

bool handle_algorithm_end(uint32_t sequence, uint8_t command,
                          const uint8_t *payload, size_t size,
                          std::vector<uint8_t> &response)
{
    if (size != 36 || !g_pending.active)
        return error_response(response, sequence, command, kStatusBadState, "algo end state");
    std::array<uint8_t, 32> digest{};
    parse_digest(payload, size, 0, digest);
    const uint32_t supplied_crc = read32(payload + 32);
    if (digest != g_pending.digest)
        return error_response(response, sequence, command, kStatusAlgorithm, "algo digest");
    if (g_pending.image.size() != g_pending.metadata.file_size)
        return error_response(response, sequence, command, kStatusSize, "algo size");
    const uint32_t actual_crc = crc32(g_pending.image.data(), g_pending.image.size());
    if (actual_crc != supplied_crc || actual_crc != g_pending.metadata.file_crc32)
        return error_response(response, sequence, command, kStatusImageCrc, "algo crc");
    std::array<uint8_t, 32> actual_digest{};
    if (!sha256(g_pending.image.data(), g_pending.image.size(), actual_digest) ||
        actual_digest != digest)
        return error_response(response, sequence, command, kStatusImageSha256, "algo sha");
    if (g_pending.image.size() < 4 ||
        memcmp(g_pending.image.data(), "\x7f" "ELF", 4) != 0)
        return error_response(response, sequence, command, kStatusAlgorithm, "algo elf");

    if (g_cache.size() >= kMaxCachedAlgorithms) g_cache.erase(g_cache.begin());
    CachedAlgorithm cached;
    cached.digest = digest;
    cached.metadata = std::move(g_pending.metadata);
    cached.image = std::move(g_pending.image);
    const uint32_t file_size = static_cast<uint32_t>(cached.image.size());
    ESP_LOGI(kTag, "ALGO_CACHED %s (%lu bytes)", cached.metadata.name.c_str(),
             (unsigned long)file_size);
    g_cache.push_back(std::move(cached));
    g_pending = {};

    start_response(response, sequence, command, kStatusOk);
    put32(response, kAlgorithmCached);
    put32(response, file_size);
    put32(response, actual_crc);
    return true;
}

void preserve_flash_image_cache(const std::array<uint8_t, 32> &digest)
{
    if (g_flash.image.size() != g_flash.total) return;
    g_image_cache = {};
    g_image_cache.valid = true;
    g_image_cache.start = g_flash.start;
    g_image_cache.total = g_flash.total;
    g_image_cache.crc32 = g_flash.expected_crc32;
    g_image_cache.sha256 = digest;
    g_image_cache.image = std::move(g_flash.image);
}

bool handle_flash_begin(uint32_t sequence, uint8_t command,
                        const uint8_t *payload, size_t size,
                        std::vector<uint8_t> &response)
{
    if (size < 28)
        return error_response(response, sequence, command, kStatusInvalid, "FLASH_BEGIN v2 required");
    const uint32_t session = read32(payload);
    const uint32_t start = read32(payload + 4);
    const uint32_t total = read32(payload + 8);
    const uint32_t expected_crc = read32(payload + 12);
    const uint32_t flags = read32(payload + 16);
    const uint32_t clock_hz = read32(payload + 20);
    const uint32_t algorithm_count = read32(payload + 24);
    const size_t algorithm_bytes = size_t(algorithm_count) * kDigestSize;
    const size_t legacy_size = 28 + algorithm_bytes;
    const bool has_image_digest = size == legacy_size + kDigestSize;
    if (!algorithm_count || (size != legacy_size && !has_image_digest) ||
        !total || total > kMaxImageSize || uint64_t(start) + total > 0x100000000ull)
        return error_response(response, sequence, command, kStatusInvalid, "FLASH_BEGIN metadata");
    if (g_flash.state == kStateReceiving)
        return error_response(response, sequence, command, kStatusBadState, "flash busy");

    std::vector<std::array<uint8_t, 32>> algorithms(algorithm_count);
    for (uint32_t i = 0; i < algorithm_count; ++i) {
        parse_digest(payload, size, 28 + size_t(i) * kDigestSize, algorithms[i]);
        if (!find_algorithm(algorithms[i]))
            return error_response(response, sequence, command, kStatusAlgorithm, "algorithm not cached");
    }
    if (!ranges_cover_image(algorithms, start, total))
        return error_response(response, sequence, command, kStatusAlgorithm, "algorithm range gap");

    std::array<uint8_t, 32> image_digest{};
    if (has_image_digest)
        memcpy(image_digest.data(), payload + legacy_size, image_digest.size());
    const bool image_cache_hit = has_image_digest && g_image_cache.valid &&
        g_image_cache.start == start && g_image_cache.total == total &&
        g_image_cache.crc32 == expected_crc && g_image_cache.sha256 == image_digest &&
        g_image_cache.image.size() == total;
    if (!image_cache_hit) g_image_cache = {};

    g_flash = {};
    g_flash.state = kStateReceiving;
    g_flash.session = session;
    g_flash.start = start;
    g_flash.total = total;
    g_flash.expected_crc32 = expected_crc;
    g_flash.phase_flags = flags;
    g_flash.clock_hz = clock_hz;
    g_flash.has_expected_sha256 = has_image_digest;
    g_flash.expected_sha256 = image_digest;
    g_flash.cache_reused = image_cache_hit;
    g_flash.algorithms = std::move(algorithms);
    if (image_cache_hit) g_flash.image = std::move(g_image_cache.image);
    else g_flash.image.reserve(total);
    const uint32_t received = image_cache_hit ? total : 0;
    start_response(response, sequence, command, kStatusOk);
    put32(response, kStateReceiving);
    put32(response, received);
    put32(response, start + received);
    ESP_LOGI(kTag, "FLASH_BEGIN session=%lu start=0x%08lx bytes=%lu algorithms=%lu image_cache=%s",
             (unsigned long)session, (unsigned long)start, (unsigned long)total,
             (unsigned long)algorithm_count, image_cache_hit ? "HIT" : "MISS");
    return true;
}

bool handle_flash_data(uint32_t sequence, uint8_t command,
                       const uint8_t *payload, size_t size,
                       std::vector<uint8_t> &response)
{
    if (size <= 12 || g_flash.state != kStateReceiving)
        return error_response(response, sequence, command, kStatusBadState, "flash data state");
    const uint32_t session = read32(payload);
    const uint32_t offset = read32(payload + 4);
    const uint32_t supplied_crc = read32(payload + 8);
    const uint8_t *data = payload + 12;
    const size_t amount = size - 12;
    if (session != g_flash.session)
        return error_response(response, sequence, command, kStatusSession, "flash session");
    if (offset != g_flash.image.size())
        return error_response(response, sequence, command, kStatusOrder, "flash offset");
    if (size_t(offset) + amount > g_flash.total)
        return error_response(response, sequence, command, kStatusBounds, "flash bounds");
    if (crc32(data, amount) != supplied_crc)
        return error_response(response, sequence, command, kStatusChunkCrc, "flash chunk crc");
    g_flash.image.insert(g_flash.image.end(), data, data + amount);
    start_response(response, sequence, command, kStatusOk);
    put32(response, kStateReceiving);
    put32(response, static_cast<uint32_t>(g_flash.image.size()));
    put32(response, g_flash.start + static_cast<uint32_t>(g_flash.image.size()));
    return true;
}

bool handle_flash_end(uint32_t sequence, uint8_t command,
                      const uint8_t *payload, size_t size,
                      std::vector<uint8_t> &response)
{
    if (size != 40 || g_flash.state != kStateReceiving)
        return error_response(response, sequence, command, kStatusBadState, "flash end state");
    const uint32_t session = read32(payload);
    const uint32_t supplied_crc = read32(payload + 4);
    if (session != g_flash.session)
        return error_response(response, sequence, command, kStatusSession, "flash session");
    if (g_flash.image.size() != g_flash.total)
        return error_response(response, sequence, command, kStatusSize, "flash size");
    const uint32_t actual_crc = crc32(g_flash.image.data(), g_flash.image.size());
    if (actual_crc != supplied_crc || actual_crc != g_flash.expected_crc32)
        return error_response(response, sequence, command, kStatusImageCrc, "flash crc");
    std::array<uint8_t, 32> actual_digest{};
    if (!sha256(g_flash.image.data(), g_flash.image.size(), actual_digest) ||
        memcmp(actual_digest.data(), payload + 8, actual_digest.size()) != 0 ||
        (g_flash.has_expected_sha256 && actual_digest != g_flash.expected_sha256))
        return error_response(response, sequence, command, kStatusImageSha256, "flash sha");

    g_progress_sequence = sequence;
    const esp_err_t execution = execute_flash_transaction();
    g_progress_sequence = 0;
    if (execution != ESP_OK) {
        preserve_flash_image_cache(actual_digest);
        g_flash.state = kStateAborted;
        const std::string detail = g_execution_detail.empty()
            ? esp_err_to_name(execution) : g_execution_detail;
        return error_response(response, sequence, command, kStatusTarget,
                              detail.c_str());
    }
    preserve_flash_image_cache(actual_digest);
    g_flash.state = kStateComplete;
    start_response(response, sequence, command, kStatusOk);
    put32(response, kStateComplete);
    put32(response, g_flash.total);
    put32(response, actual_crc);
    put32(response, 1);
    response.insert(response.end(), actual_digest.begin(), actual_digest.end());
    ESP_LOGI(kTag, "FLASH_END complete session=%lu bytes=%lu",
             (unsigned long)session, (unsigned long)g_flash.total);
    return true;
}

} // namespace

namespace flash_rpc {

void set_progress_sink(ProgressSink sink, void *context)
{
    g_progress_sink = sink;
    g_progress_context = context;
}

bool process_frame(const uint8_t *request, size_t request_size,
                   std::vector<uint8_t> &response)
{
    if (!request || request_size < 5) return false;
    const uint32_t sequence = read32(request);
    const uint8_t command = request[4];
    const uint8_t *payload = request + 5;
    const size_t payload_size = request_size - 5;
    switch (command) {
    case kCmdAlgorithmDeclare:
        return handle_algorithm_declare(sequence, command, payload, payload_size, response);
    case kCmdAlgorithmData:
        return handle_algorithm_data(sequence, command, payload, payload_size, response);
    case kCmdAlgorithmEnd:
        return handle_algorithm_end(sequence, command, payload, payload_size, response);
    case kCmdBegin:
        return handle_flash_begin(sequence, command, payload, payload_size, response);
    case kCmdData:
        return handle_flash_data(sequence, command, payload, payload_size, response);
    case kCmdEnd:
        return handle_flash_end(sequence, command, payload, payload_size, response);
    case kCmdAbort: {
        if (payload_size != 4 || read32(payload) != g_flash.session)
            return error_response(response, sequence, command, kStatusSession, "abort session");
        if (g_flash.has_expected_sha256)
            preserve_flash_image_cache(g_flash.expected_sha256);
        g_flash = {};
        g_flash.state = kStateAborted;
        start_response(response, sequence, command, kStatusOk);
        put32(response, kStateAborted);
        return true;
    }
    default:
        return error_response(response, sequence, command, kStatusInvalid, "unknown command");
    }
}

void abort_active_transactions()
{
    g_pending = {};
    if (g_flash.has_expected_sha256)
        preserve_flash_image_cache(g_flash.expected_sha256);
    g_flash = {};
    g_flash.state = kStateAborted;
}

} // namespace flash_rpc
