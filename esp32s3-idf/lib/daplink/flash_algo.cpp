#include "flash_algo.h"

#include <algorithm>
#include <cstring>
#include <set>
#include <string>
#include <vector>

#include "esp_check.h"
#include "esp_log.h"
#include "freertos/FreeRTOS.h"
#include "freertos/task.h"
#include "flm_parser.h"
#include "target_debug.h"
#include "target_exec.h"

namespace {

const char *kTag = "flash_algo";

bool report_progress(const flash_algo::ExecutionConfig &config,
                     uint32_t phase, uint32_t address,
                     uint32_t completed, uint32_t total)
{
    return !config.progress || config.progress(
        phase, address, completed, total, config.progress_context);
}

esp_err_t call_init(const flm_parser::ParsedFlm &flm,
                    const target_exec::RamLayout &layout,
                    uint32_t clock_hz, uint32_t function)
{
    uint32_t result = 0;
    ESP_LOGI(kTag, "Init phase=%lu flash=0x%08lx clock=%lu",
             (unsigned long)function, (unsigned long)flm.device.dev_addr,
             (unsigned long)clock_hz);
    ESP_RETURN_ON_ERROR(
        target_exec::call_function(layout, flm.func.init,
                                   flm.device.dev_addr, clock_hz, function, 0,
                                   result, 5000),
        kTag, "Init(%lu) execution failed", (unsigned long)function);
    if (result != 0) {
        ESP_LOGE(kTag, "Init(%lu) returned %lu",
                 (unsigned long)function, (unsigned long)result);
        return ESP_FAIL;
    }
    return ESP_OK;
}

esp_err_t call_uninit(const flm_parser::ParsedFlm &flm,
                      const target_exec::RamLayout &layout,
                      uint32_t function)
{
    uint32_t result = 0;
    ESP_RETURN_ON_ERROR(
        target_exec::call_function(layout, flm.func.uninit,
                                   function, 0, 0, 0, result, 5000),
        kTag, "UnInit(%lu) execution failed", (unsigned long)function);
    if (result != 0) {
        ESP_LOGE(kTag, "UnInit(%lu) returned %lu",
                 (unsigned long)function, (unsigned long)result);
        return ESP_FAIL;
    }
    return ESP_OK;
}

uint32_t sector_size_at(const flm_parser::ParsedFlm &flm, uint32_t address,
                        uint32_t &region_base)
{
    uint32_t size = flm.device.sectors.empty()
        ? flm.device.page_size : flm.device.sectors.front().size;
    region_base = flm.device.dev_addr;
    for (const auto &sector : flm.device.sectors) {
        if (address < flm.device.dev_addr + sector.address) break;
        region_base = flm.device.dev_addr + sector.address;
        size = sector.size;
    }
    return size;
}

esp_err_t erase_segments(const flm_parser::ParsedFlm &flm,
                         const target_exec::RamLayout &layout,
                         const std::vector<hex_parser::Segment> &segments,
                         const flash_algo::ExecutionConfig &config)
{
    std::set<uint32_t> sectors;
    for (const auto &segment : segments) {
        uint32_t address = segment.address;
        const uint64_t end64 = uint64_t(segment.address) + segment.data.size();
        if (end64 > 0x100000000ull) return ESP_ERR_INVALID_SIZE;
        const uint32_t end = static_cast<uint32_t>(end64);
        while (address < end) {
            uint32_t region_base = 0;
            const uint32_t sector_size = sector_size_at(flm, address, region_base);
            if (!sector_size || address < region_base) return ESP_ERR_INVALID_ARG;
            const uint32_t sector = address - ((address - region_base) % sector_size);
            sectors.insert(sector);
            if (sector + sector_size <= sector) return ESP_ERR_INVALID_SIZE;
            address = sector + sector_size;
        }
    }

    ESP_LOGI(kTag, "Erase phase: %u sectors", (unsigned)sectors.size());
    uint32_t result = 0;
    uint32_t completed = 0;
    if (!report_progress(config, flash_algo::kPhaseErase, 0, 0,
                         static_cast<uint32_t>(sectors.size())))
        return ESP_ERR_INVALID_STATE;
    for (uint32_t address : sectors) {
        ESP_RETURN_ON_ERROR(
            target_exec::call_function(
                layout, flm.func.erase_sector, address, 0, 0, 0, result,
                std::max<uint32_t>(flm.device.timeout_erase, 5000u)),
            kTag, "EraseSector(0x%08lx) failed", (unsigned long)address);
        if (result != 0) {
            ESP_LOGE(kTag, "EraseSector(0x%08lx) returned %lu",
                     (unsigned long)address, (unsigned long)result);
            return ESP_FAIL;
        }
        ++completed;
        if (!report_progress(config, flash_algo::kPhaseErase, address,
                             completed, static_cast<uint32_t>(sectors.size())))
            return ESP_ERR_INVALID_STATE;
        vTaskDelay(1);
    }
    return ESP_OK;
}

esp_err_t program_segments(const flm_parser::ParsedFlm &flm,
                           const target_exec::RamLayout &layout,
                           const std::vector<hex_parser::Segment> &segments,
                           const flash_algo::ExecutionConfig &config)
{
    uint32_t page_size = flm.device.page_size ? flm.device.page_size : 512;
    page_size = std::min(page_size, layout.buf_size & ~3u);
    if (!page_size) return ESP_ERR_NO_MEM;

    uint32_t result = 0;
    uint32_t total = 0;
    for (const auto &segment : segments)
        total += static_cast<uint32_t>(segment.data.size());
    uint32_t completed = 0;
    if (!report_progress(config, flash_algo::kPhaseProgram, 0, 0, total))
        return ESP_ERR_INVALID_STATE;
    for (const auto &segment : segments) {
        ESP_LOGI(kTag, "Program phase: 0x%08lx (%u bytes)",
                 (unsigned long)segment.address, (unsigned)segment.data.size());
        for (size_t offset = 0; offset < segment.data.size(); offset += page_size) {
            const uint32_t chunk = static_cast<uint32_t>(
                std::min<size_t>(page_size, segment.data.size() - offset));
            ESP_RETURN_ON_ERROR(
                target_exec::upload_data(layout, segment.data.data() + offset, chunk),
                kTag, "page data upload failed");
            ESP_RETURN_ON_ERROR(
                target_exec::call_function(
                    layout, flm.func.program_page,
                    segment.address + static_cast<uint32_t>(offset),
                    chunk, layout.buf_addr, 0, result,
                    std::max<uint32_t>(flm.device.timeout_prog, 5000u)),
                kTag, "ProgramPage failed");
            if (result != 0) {
                ESP_LOGE(kTag, "ProgramPage(0x%08lx,%lu) returned %lu",
                         (unsigned long)(segment.address + offset),
                         (unsigned long)chunk, (unsigned long)result);
                return ESP_FAIL;
            }
            completed += chunk;
            if (!report_progress(config, flash_algo::kPhaseProgram,
                                 segment.address + static_cast<uint32_t>(offset),
                                 completed, total))
                return ESP_ERR_INVALID_STATE;
            vTaskDelay(1);
        }
    }
    return ESP_OK;
}

esp_err_t verify_segments(const std::vector<hex_parser::Segment> &segments,
                              const flash_algo::ExecutionConfig &config)
{
    std::vector<uint8_t> actual(1024);
    uint32_t total = 0;
    for (const auto &segment : segments)
        total += static_cast<uint32_t>(segment.data.size());
    uint32_t completed = 0;
    if (!report_progress(config, flash_algo::kPhaseVerify, 0, 0, total))
        return ESP_ERR_INVALID_STATE;
    for (const auto &segment : segments) {
        for (size_t offset = 0; offset < segment.data.size();) {
            const size_t amount = std::min(actual.size(), segment.data.size() - offset);
            ESP_RETURN_ON_ERROR(
                target_debug::read_memory(segment.address + offset,
                                          actual.data(), amount),
                kTag, "verify read failed at 0x%08lx",
                (unsigned long)(segment.address + offset));
            if (memcmp(actual.data(), segment.data.data() + offset, amount) != 0) {
                ESP_LOGE(kTag, "Verify mismatch at 0x%08lx",
                         (unsigned long)(segment.address + offset));
                return ESP_ERR_INVALID_CRC;
            }
            offset += amount;
            completed += static_cast<uint32_t>(amount);
            if (!report_progress(config, flash_algo::kPhaseVerify,
                                 segment.address + static_cast<uint32_t>(offset),
                                 completed, total))
                return ESP_ERR_INVALID_STATE;
            vTaskDelay(1);
        }
    }
    return ESP_OK;
}

esp_err_t program_with_parsed_flm(
    const flm_parser::ParsedFlm &flm,
    const std::vector<hex_parser::Segment> &segments,
    const flash_algo::ExecutionConfig &config)
{
    if (segments.empty() || !config.ram_size) return ESP_ERR_INVALID_ARG;

    target_exec::RamLayout layout{};
    ESP_RETURN_ON_ERROR(
        target_exec::setup(flm, config.ram_base, config.ram_size,
                           config.rw_base, layout),
        kTag, "algorithm setup failed");
    if ((config.phase_flags & flash_algo::kPhaseErase) &&
        !report_progress(config, flash_algo::kProgressLoadingFlm, 0, 1, 1))
        return ESP_ERR_INVALID_STATE;

    if (config.phase_flags & flash_algo::kPhaseErase) {
        ESP_RETURN_ON_ERROR(call_init(flm, layout, config.clock_hz, 1),
                            kTag, "erase Init failed");
        ESP_RETURN_ON_ERROR(erase_segments(flm, layout, segments, config),
                            kTag, "erase phase failed");
        ESP_RETURN_ON_ERROR(call_uninit(flm, layout, 1),
                            kTag, "erase UnInit failed");
    }

    if (config.phase_flags & flash_algo::kPhaseProgram) {
        ESP_RETURN_ON_ERROR(call_init(flm, layout, config.clock_hz, 2),
                            kTag, "program Init failed");
        ESP_RETURN_ON_ERROR(program_segments(flm, layout, segments, config),
                            kTag, "program phase failed");
        ESP_RETURN_ON_ERROR(call_uninit(flm, layout, 2),
                            kTag, "program UnInit failed");
    }

    if (config.phase_flags & flash_algo::kPhaseVerify) {
        ESP_RETURN_ON_ERROR(call_init(flm, layout, config.clock_hz, 3),
                            kTag, "verify Init failed");
        ESP_RETURN_ON_ERROR(verify_segments(segments, config),
                            kTag, "verify phase failed");
        ESP_RETURN_ON_ERROR(call_uninit(flm, layout, 3),
                            kTag, "verify UnInit failed");
    }

    if (config.phase_flags & flash_algo::kPhaseReset) {
        ESP_RETURN_ON_ERROR(target_debug::reset(false), kTag, "target reset failed");
    }
    ESP_LOGI(kTag, "Dynamic FLM programming complete");
    return ESP_OK;
}

} // namespace

namespace flash_algo {

esp_err_t program_with_flm(const char *flm_path,
                           const std::vector<hex_parser::Segment> &segments,
                           const ExecutionConfig &config)
{
    if (!flm_path) return ESP_ERR_INVALID_ARG;
    flm_parser::ParsedFlm flm;
    std::string error;
    ESP_RETURN_ON_ERROR(flm_parser::parse_file(flm_path, flm, error),
                        kTag, "FLM parse: %s", error.c_str());
    return program_with_parsed_flm(flm, segments, config);
}

esp_err_t program_with_flm_blob(const uint8_t *flm_data, size_t flm_size,
                                const std::vector<hex_parser::Segment> &segments,
                                const ExecutionConfig &config)
{
    if (!flm_data || !flm_size) return ESP_ERR_INVALID_ARG;
    flm_parser::ParsedFlm flm;
    std::string error;
    ESP_RETURN_ON_ERROR(flm_parser::parse_buffer(flm_data, flm_size, flm, error),
                        kTag, "FLM parse: %s", error.c_str());
    return program_with_parsed_flm(flm, segments, config);
}

} // namespace flash_algo
