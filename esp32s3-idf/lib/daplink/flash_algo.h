#pragma once

#include <cstddef>
#include <cstdint>
#include <vector>

#include "esp_err.h"
#include "hex_parser.h"

namespace flash_algo {

constexpr uint32_t kPhaseErase = 1u << 0;
constexpr uint32_t kPhaseProgram = 1u << 1;
constexpr uint32_t kPhaseVerify = 1u << 2;
constexpr uint32_t kPhaseReset = 1u << 3;
// Status-only progress phases; these are not FLASH_BEGIN execution flags.
constexpr uint32_t kProgressPreparing = 0x100u;
constexpr uint32_t kProgressLoadingFlm = 0x200u;
constexpr uint32_t kAllProgrammingPhases = kPhaseErase | kPhaseProgram | kPhaseVerify;

using ProgressCallback = bool (*)(uint32_t phase, uint32_t address,
                                  uint32_t completed, uint32_t total,
                                  void *context);

struct ExecutionConfig {
    uint32_t ram_base = 0x20000000;
    uint32_t ram_size = 0;
    // Absolute runtime R9. 0xFFFFFFFF derives it from the FLM PrgData symbol.
    uint32_t rw_base = 0xFFFFFFFFu;
    uint32_t clock_hz = 0;
    uint32_t phase_flags = kAllProgrammingPhases;
    ProgressCallback progress = nullptr;
    void *progress_context = nullptr;
};

/// Program a target exclusively with a host/USB supplied FLM.
esp_err_t program_with_flm(const char *flm_path,
                           const std::vector<hex_parser::Segment> &segments,
                           const ExecutionConfig &config);

/// Program with an FLM blob received through the remote algorithm cache.
esp_err_t program_with_flm_blob(const uint8_t *flm_data, size_t flm_size,
                                const std::vector<hex_parser::Segment> &segments,
                                const ExecutionConfig &config);

} // namespace flash_algo
