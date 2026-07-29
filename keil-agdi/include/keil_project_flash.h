#pragma once

#include <cstdint>
#include <string>
#include <vector>

namespace esp_dap {

struct ProjectFlashAlgorithm {
    std::string project_path;
    std::string target_name;
    std::string device;
    std::string pack_id;
    std::string description;
    std::string pack_reference;
    std::string flm_path;
    uint32_t flash_start = 0;
    uint32_t flash_size = 0;
    uint32_t ram_start = 0x20000000;
    uint32_t ram_size = 0x1000;
    uint32_t clock_hz = 0;
    uint32_t target_core = 0;
    uint32_t abi_flags = 1;
    uint32_t rw_base = 0xFFFFFFFFu;
};

bool resolve_active_project_flash(std::vector<ProjectFlashAlgorithm> &algorithms,
                                  std::string &error);

} // namespace esp_dap
