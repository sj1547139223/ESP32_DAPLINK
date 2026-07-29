#include "keil_project_flash.h"

#include <algorithm>
#include <cctype>
#include <fstream>
#include <regex>
#include <sstream>
#include <windows.h>

extern "C" IMAGE_DOS_HEADER __ImageBase;

namespace {

struct WindowSearch { std::string project; };

BOOL CALLBACK find_project_window(HWND window, LPARAM opaque)
{
    DWORD pid = 0;
    GetWindowThreadProcessId(window, &pid);
    if (pid != GetCurrentProcessId() || !IsWindowVisible(window)) return TRUE;
    char title[2048]{};
    GetWindowTextA(window, title, sizeof(title));
    std::string value(title);
    const size_t marker = value.find(".uvprojx");
    if (marker == std::string::npos) return TRUE;
    const size_t begin = value.rfind(" - ", marker);
    std::string path = value.substr(begin == std::string::npos ? 0 : begin + 3,
                                    marker + 8 - (begin == std::string::npos ? 0 : begin + 3));
    if (GetFileAttributesA(path.c_str()) == INVALID_FILE_ATTRIBUTES) {
        path = value.substr(0, marker + 8);
    }
    if (GetFileAttributesA(path.c_str()) != INVALID_FILE_ATTRIBUTES) {
        reinterpret_cast<WindowSearch *>(opaque)->project = path;
        return FALSE;
    }
    return TRUE;
}

std::string read_file(const std::string &path)
{
    std::ifstream file(path, std::ios::binary);
    if (!file) return {};
    std::ostringstream out; out << file.rdbuf(); return out.str();
}

std::string xml_decode(std::string value)
{
    const std::pair<const char *, const char *> entities[] = {
        {"&amp;", "&"}, {"&lt;", "<"}, {"&gt;", ">"},
        {"&quot;", "\""}, {"&apos;", "'"},
    };
    for (const auto &entity : entities) {
        size_t pos = 0;
        while ((pos = value.find(entity.first, pos)) != std::string::npos) {
            value.replace(pos, strlen(entity.first), entity.second);
            pos += strlen(entity.second);
        }
    }
    return value;
}

std::string tag(const std::string &xml, const char *name)
{
    const std::string open = std::string("<") + name + ">";
    const std::string close = std::string("</") + name + ">";
    const size_t begin = xml.find(open);
    if (begin == std::string::npos) return {};
    const size_t end = xml.find(close, begin + open.size());
    if (end == std::string::npos) return {};
    return xml_decode(xml.substr(begin + open.size(), end - begin - open.size()));
}

std::string target_block(const std::string &xml, const std::string &target_name)
{
    size_t cursor = 0;
    while ((cursor = xml.find("<Target>", cursor)) != std::string::npos) {
        const size_t end = xml.find("</Target>", cursor);
        if (end == std::string::npos) break;
        std::string block = xml.substr(cursor, end + 9 - cursor);
        if (target_name.empty() || tag(block, "TargetName") == target_name) return block;
        cursor = end + 9;
    }
    return {};
}

std::string option_path(const std::string &project_path)
{
    std::string opt = project_path;
    if (opt.size() >= 8) opt.replace(opt.size() - 8, 8, ".uvoptx");
    return opt;
}

std::string registry_driver(const std::string &target, const char *key)
{
    size_t cursor = 0;
    while ((cursor = target.find("<SetRegEntry>", cursor)) != std::string::npos) {
        const size_t end = target.find("</SetRegEntry>", cursor);
        if (end == std::string::npos) break;
        const std::string entry = target.substr(cursor, end + 14 - cursor);
        if (tag(entry, "Key") == key) return tag(entry, "Name");
        cursor = end + 14;
    }
    return {};
}

std::string active_target_name(const std::string &project_path)
{
    const std::string xml = read_file(option_path(project_path));
    size_t cursor = 0;
    while ((cursor = xml.find("<Target>", cursor)) != std::string::npos) {
        const size_t end = xml.find("</Target>", cursor);
        if (end == std::string::npos) break;
        const std::string block = xml.substr(cursor, end + 9 - cursor);
        if (tag(block, "IsCurrentTarget") == "1") return tag(block, "TargetName");
        cursor = end + 9;
    }
    return {};
}

uint32_t hex_value(const std::string &value, uint32_t fallback = 0)
{
    if (value.empty()) return fallback;
    char *end = nullptr;
    const unsigned long parsed = strtoul(value.c_str(), &end, 16);
    return end && !*end ? static_cast<uint32_t>(parsed) : fallback;
}

uint32_t decimal_value(const std::string &value, uint32_t fallback = 0)
{
    if (value.empty()) return fallback;
    char *end = nullptr;
    const unsigned long parsed = strtoul(value.c_str(), &end, 10);
    return end && !*end ? static_cast<uint32_t>(parsed) : fallback;
}

std::string keil_pack_root()
{
    char override_path[MAX_PATH]{};
    const DWORD override_size = GetEnvironmentVariableA(
        "ESP_DAP_KEIL_ARM", override_path, MAX_PATH);
    if (override_size && override_size < MAX_PATH)
        return std::string(override_path) + "\\PACK";
    char module[MAX_PATH]{};
    GetModuleFileNameA(reinterpret_cast<HMODULE>(&__ImageBase), module, MAX_PATH);
    std::string path(module);
    for (int i = 0; i < 2; ++i) {
        const size_t slash = path.find_last_of("\\/");
        if (slash == std::string::npos) return {};
        path.resize(slash);
    }
    return path + "\\PACK";
}

std::string pack_directory(const std::string &pack_id)
{
    const size_t first = pack_id.find('.');
    if (first == std::string::npos) return {};
    size_t version = std::string::npos;
    for (size_t pos = first + 1; pos + 1 < pack_id.size(); ++pos) {
        if (pack_id[pos] == '.' && std::isdigit(
                static_cast<unsigned char>(pack_id[pos + 1]))) {
            version = pos;
            break;
        }
    }
    if (version == std::string::npos) return {};
    return keil_pack_root() + "\\" + pack_id.substr(0, first) + "\\" +
           pack_id.substr(first + 1, version - first - 1) + "\\" +
           pack_id.substr(version + 1);
}

std::string resolve_pack_reference(const std::string &reference,
                                   const std::string &pack_id)
{
    std::string relative = reference;
    if (relative.rfind("$$Device:", 0) == 0) {
        const size_t dollar = relative.find('$', 9);
        if (dollar == std::string::npos) return {};
        relative = relative.substr(dollar + 1);
    }
    std::replace(relative.begin(), relative.end(), '/', '\\');
    if (relative.size() > 2 && relative[1] == ':') return relative;
    return pack_directory(pack_id) + "\\" + relative;
}

uint32_t parse_cpu_core(const std::string &cpu)
{
    if (cpu.find("M0") != std::string::npos) return 1;
    if (cpu.find("M3") != std::string::npos) return 3;
    if (cpu.find("M4") != std::string::npos) return 4;
    if (cpu.find("M7") != std::string::npos) return 7;
    if (cpu.find("M23") != std::string::npos) return 23;
    if (cpu.find("M33") != std::string::npos) return 33;
    return 0;
}

uint32_t capture_number(const std::string &text, const std::regex &pattern,
                        uint32_t fallback, bool hex)
{
    std::smatch match;
    if (!std::regex_search(text, match, pattern)) return fallback;
    return hex ? hex_value(match[1].str(), fallback)
               : decimal_value(match[1].str(), fallback);
}

} // namespace

namespace esp_dap {

bool resolve_active_project_flash(std::vector<ProjectFlashAlgorithm> &algorithms,
                                  std::string &error)
{
    algorithms.clear(); error.clear();
    WindowSearch search{};
    char project_override[2048]{};
    const DWORD override_size = GetEnvironmentVariableA(
        "ESP_DAP_UVPROJX", project_override, sizeof(project_override));
    if (override_size && override_size < sizeof(project_override))
        search.project = project_override;
    else
        EnumWindows(find_project_window, reinterpret_cast<LPARAM>(&search));
    if (search.project.empty()) { error = "active .uvprojx was not found"; return false; }
    const std::string xml = read_file(search.project);
    if (xml.empty()) { error = "active project could not be read"; return false; }
    std::string target_name = active_target_name(search.project);
    std::string block = target_block(xml, target_name);
    if (block.empty()) { error = "active target was not found in project"; return false; }
    if (target_name.empty()) target_name = tag(block, "TargetName");
    const std::string device = tag(block, "Device");
    const std::string pack_id = tag(block, "PackID");
    const std::string cpu = tag(block, "Cpu");
    std::string driver = tag(block, "FlashDriverDll");
    if (driver.empty()) {
        const std::string option_xml = read_file(option_path(search.project));
        const std::string option_target = target_block(option_xml, target_name);
        // Pack-based Cortex projects often leave FlashDriverDll empty and store
        // the selected algorithms in the CMSIS-DAP registry profile instead.
        driver = registry_driver(option_target, "CMSIS_AGDI");
        if (driver.empty()) driver = registry_driver(option_target, "JL2CM3");
    }
    if (pack_id.empty() || driver.empty()) {
        error = "project PackID or selected Pack algorithm is empty"; return false;
    }
    const uint32_t ram_start = capture_number(driver, std::regex("-FD([0-9A-Fa-f]+)"), 0x20000000, true);
    const uint32_t ram_size = capture_number(driver, std::regex("-FC([0-9A-Fa-f]+)"), 0x1000, true);
    const uint32_t clock = capture_number(cpu, std::regex("CLOCK\\(([0-9]+)\\)"), 0, false);
    const std::regex algorithm_pattern(
        "-FF([0-9A-Fa-f])([^ ]+)\\s+-FS\\1([0-9A-Fa-f]+)\\s+"
        "-FL\\1([0-9A-Fa-f]+)\\s+-FP\\1\\(([^)]+)\\)");
    for (std::sregex_iterator it(driver.begin(), driver.end(), algorithm_pattern), end;
         it != end; ++it) {
        ProjectFlashAlgorithm item{};
        item.project_path = search.project;
        item.target_name = target_name;
        item.device = device;
        item.pack_id = pack_id;
        item.description = (*it)[2].str();
        item.flash_start = hex_value((*it)[3].str());
        item.flash_size = hex_value((*it)[4].str());
        item.pack_reference = (*it)[5].str();
        item.flm_path = resolve_pack_reference(item.pack_reference, pack_id);
        item.ram_start = ram_start;
        item.ram_size = ram_size;
        item.clock_hz = clock;
        item.target_core = parse_cpu_core(cpu);
        if (GetFileAttributesA(item.flm_path.c_str()) == INVALID_FILE_ATTRIBUTES) {
            error = "project FLM does not exist: " + item.flm_path;
            algorithms.clear(); return false;
        }
        algorithms.push_back(std::move(item));
    }
    if (algorithms.empty()) { error = "no -FF/-FS/-FL/-FP algorithm in FlashDriverDll"; return false; }
    return true;
}

} // namespace esp_dap
