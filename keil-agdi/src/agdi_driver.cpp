#include "agdi_compat.h"
#include "debug_rpc_transport.h"
#include "driver_settings.h"
#include "flash_rpc_transport.h"
#include "keil_project_flash.h"

#include <algorithm>
#include <array>
#include <atomic>
#include <cstdarg>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <chrono>
#include <fstream>
#include <future>
#include <iterator>
#include <mutex>
#include <thread>
#include <unordered_map>
#include <unordered_set>
#include <vector>
#include <windows.h>

namespace {

esp_dap::DebugRpcTransport g_transport;
esp_dap::FlashRpcTransport g_flash_transport;
pCBF g_callback = nullptr;
AG_BP **g_bp_head = nullptr;
U32 *g_current_pc = nullptr;
std::atomic<bool> g_stop_requested{false};
std::atomic<bool> g_run_active{false};
std::atomic<uint32_t> g_last_halt_pc{0};
std::atomic<uint32_t> g_flash_session{1};
std::atomic<uint64_t> g_break_event_sequence{1};
std::mutex g_break_mutex;
std::mutex g_debug_connection_mutex;
std::mutex g_flash_connection_mutex;
std::string g_debug_endpoint_host;
std::string g_flash_endpoint_host;
uint16_t g_debug_endpoint_port = 0;
uint16_t g_flash_endpoint_port = 0;
std::unordered_map<uint32_t, U32> g_memory_attributes;
std::array<uint32_t, 6> g_breakpoints{};
std::mutex g_prewarm_mutex;
std::future<bool> g_prewarm_reset;
// Core registers cannot be read over DCRSR while the Cortex-M core runs.
// Serve the last halted snapshot to Keil's periodic window updates instead.
std::mutex g_reg_snapshot_mutex;
std::unordered_map<unsigned, uint32_t> g_halt_regs;
bool g_halt_regs_valid = false;

constexpr U32 kSuccess = 0;
constexpr U32 kFailure = 1;
constexpr uint32_t kDhcsrHalted = 1u << 17;
constexpr uint32_t kDhcsrResetSt = 1u << 25;
constexpr uint32_t kDhcsrAddress = 0xE000EDF0u;
constexpr uint32_t kDhcsrKey = 0xA05F0000u;
constexpr uint32_t kDhcsrDebugEn = 1u << 0;
constexpr uint32_t kDhcsrHaltReq = 1u << 1;
constexpr uint32_t kDhcsrMaskInts = 1u << 3;

// ExtBrkSupp + AG_CANHANDLEBP tell uVision that address breakpoints may be
// changed while the target executes. Notifications are applied directly to
// the remote FPB comparators; no opcode-read inference is involved.

std::mutex g_trace_mutex;

void trace(const char *format, ...);

struct BuildOutputSearch {
    HWND list = nullptr;
};

BOOL CALLBACK find_build_output_child(HWND window, LPARAM opaque)
{
    auto &search = *reinterpret_cast<BuildOutputSearch *>(opaque);
    char class_name[96]{};
    char title[96]{};
    GetClassNameA(window, class_name, sizeof(class_name));
    GetWindowTextA(window, title, sizeof(title));
    if (strcmp(class_name, "ListBox") == 0 && IsWindowVisible(window)) {
        // ?Vision keeps hidden ListBox controls for sibling tabs such as
        // "Find In Files" below the outer Build Output dock pane.  Select only
        // the visible ListBox whose immediate parent is the Build Output view.
        HWND parent = GetParent(window);
        char parent_title[96]{};
        if (parent) GetWindowTextA(parent, parent_title, sizeof(parent_title));
        if (strcmp(parent_title, "Build Output") == 0) {
            search.list = window;
            return FALSE;
        }
    }
    return TRUE;
}

BOOL CALLBACK find_uvision_window(HWND window, LPARAM opaque)
{
    DWORD process_id = 0;
    GetWindowThreadProcessId(window, &process_id);
    if (process_id != GetCurrentProcessId()) return TRUE;
    BuildOutputSearch &search = *reinterpret_cast<BuildOutputSearch *>(opaque);
    EnumChildWindows(window, find_build_output_child,
                    reinterpret_cast<LPARAM>(&search));
    return search.list ? FALSE : TRUE;
}

HWND find_build_output_list()
{
    BuildOutputSearch search{};
    EnumWindows(find_uvision_window, reinterpret_cast<LPARAM>(&search));
    return search.list;
}

bool periodic_text_matches(const char *text)
{
    char normalized[256]{};
    size_t out = 0;
    for (size_t i = 0; text && text[i] && out + 1 < sizeof(normalized); ++i) {
        if (text[i] == '&') continue;
        normalized[out++] = static_cast<char>(tolower(static_cast<unsigned char>(text[i])));
    }
    return strstr(normalized, "periodic window update") != nullptr;
}

bool find_periodic_menu_state(HMENU menu, bool &checked)
{
    const int count = GetMenuItemCount(menu);
    for (int index = 0; index < count; ++index) {
        char text[256]{};
        MENUITEMINFOA item{};
        item.cbSize = sizeof(item);
        item.fMask = MIIM_STRING | MIIM_STATE | MIIM_SUBMENU;
        item.dwTypeData = text;
        item.cch = static_cast<UINT>(sizeof(text) - 1);
        if (!GetMenuItemInfoA(menu, static_cast<UINT>(index), TRUE, &item)) continue;
        if (periodic_text_matches(text)) {
            checked = (item.fState & MFS_CHECKED) != 0;
            return true;
        }
        if (item.hSubMenu && find_periodic_menu_state(item.hSubMenu, checked)) return true;
    }
    return false;
}

struct PeriodicMenuSearch {
    bool found = false;
    bool checked = false;
};

BOOL CALLBACK find_periodic_in_all_windows(HWND window, LPARAM opaque)
{
    DWORD process_id = 0;
    GetWindowThreadProcessId(window, &process_id);
    if (process_id != GetCurrentProcessId()) return TRUE;
    HMENU menu = GetMenu(window);
    if (!menu) return TRUE;
    auto &search = *reinterpret_cast<PeriodicMenuSearch *>(opaque);
    if (find_periodic_menu_state(menu, search.checked)) {
        search.found = true;
        return FALSE;
    }
    return TRUE;
}

bool periodic_window_update_checked(bool &found)
{
    PeriodicMenuSearch search{};
    EnumWindows(find_periodic_in_all_windows, reinterpret_cast<LPARAM>(&search));
    found = search.found;
    return search.found && search.checked;
}

void append_build_output(const char *line)
{
    if (!line || !*line) return;
    HWND list = find_build_output_list();
    if (!list) {
        trace("KEIL_BUILD_OUTPUT missing line=%s", line);
        return;
    }
    const LRESULT index = SendMessageA(list, LB_ADDSTRING, 0,
                                       reinterpret_cast<LPARAM>(line));
    if (index >= 0) {
        SendMessageA(list, LB_SETTOPINDEX, static_cast<WPARAM>(index), 0);
        RedrawWindow(list, nullptr, nullptr,
                     RDW_INVALIDATE | RDW_ERASE | RDW_UPDATENOW | RDW_FRAME);
    }
    trace("KEIL_BUILD_OUTPUT index=%lld line=%s",
          static_cast<long long>(index), line);
}

void schedule_download_summary(uint64_t elapsed_ms)
{
    char line[64]{};
    sprintf_s(line, "Download Time: %.3f s",
              static_cast<double>(elapsed_ms) / 1000.0);
    const std::string summary(line);
    // Keil appends its own "Flash Load finished" line immediately after the
    // AGDI call returns. Add the duration on the next UI-idle interval without
    // invoking the debugger command interpreter.
    std::thread([summary] {
        Sleep(350);
        append_build_output(summary.c_str());
    }).detach();
}

const char *trace_path()
{
    static char path[MAX_PATH]{};
    static std::once_flag once;
    std::call_once(once, [] {
        DWORD length = GetEnvironmentVariableA("ESP_DAP_AGDI_TRACE", path, MAX_PATH);
        if (length == 1 && path[0] == '0') {
            path[0] = 0;
            return;
        }
        if (length == 0 || length >= MAX_PATH) {
            DWORD prefix = GetTempPathA(MAX_PATH, path);
            if (!prefix || prefix >= MAX_PATH - 24) {
                strcpy_s(path, "EspDapAgdi.trace.log");
            } else {
                strcat_s(path, "EspDapAgdi.trace.log");
            }
        }
    });
    return path;
}

bool verbose_rpc_trace()
{
    static const bool enabled = [] {
        char value[8]{};
        const DWORD length = GetEnvironmentVariableA(
            "ESP_DAP_AGDI_TRACE_VERBOSE", value, sizeof(value));
        return length && value[0] == '1';
    }();
    return enabled;
}

void trace(const char *format, ...)
{
    const char *path = trace_path();
    if (!path || !*path) return;
    std::lock_guard<std::mutex> lock(g_trace_mutex);
    FILE *file = nullptr;
    if (fopen_s(&file, path, "a") != 0 || !file) return;
    SYSTEMTIME now{};
    GetLocalTime(&now);
    std::fprintf(file, "%02u:%02u:%02u.%03u tid=%lu ", now.wHour, now.wMinute,
                 now.wSecond, now.wMilliseconds,
                 static_cast<unsigned long>(GetCurrentThreadId()));
    va_list args;
    va_start(args, format);
    std::vfprintf(file, format, args);
    va_end(args);
    std::fputc('\n', file);
    std::fclose(file);
}

const char *memory_code_name(U16 code)
{
    switch (code) {
    case AG_READ: return "AG_READ";
    case AG_WRITE: return "AG_WRITE";
    case AG_WROPC: return "AG_WROPC";
    case AG_RDOPC: return "AG_RDOPC";
    case AG_F_WRITE: return "AG_F_WRITE";
    case AG_F_VERIFY: return "AG_F_VERIFY";
    case AG_F_ERASE: return "AG_F_ERASE";
    case AG_F_RUN: return "AG_F_RUN";
    default: return "AG_MEM_UNKNOWN";
    }
}

bool ensure_connected()
{
    std::lock_guard<std::mutex> connection_lock(g_debug_connection_mutex);
    const esp_dap::DriverSettings settings = esp_dap::load_driver_settings();
    if (settings.mode == esp_dap::ConnectionMode::UsbCmsisDap) {
        trace("DEBUG USB CMSIS-DAP mode selected; use Keil CMSIS-DAP driver");
        return false;
    }
    if (settings.mode == esp_dap::ConnectionMode::PublicRelay &&
        !esp_dap::ensure_relay_helper_running()) {
        trace("DEBUG public relay helper unavailable status=%s",
              esp_dap::relay_status_text().c_str());
        return false;
    }
    const std::string host = settings.mode == esp_dap::ConnectionMode::PublicRelay
        ? "127.0.0.1" : settings.lan_host;
    const uint16_t port = settings.mode == esp_dap::ConnectionMode::PublicRelay
        ? settings.local_debug_port : settings.debug_port;
    if (g_transport.is_open() &&
        (g_debug_endpoint_host != host || g_debug_endpoint_port != port)) {
        trace("DEBUG endpoint changed old=%s:%u new=%s:%u; reconnecting",
              g_debug_endpoint_host.c_str(), static_cast<unsigned>(g_debug_endpoint_port),
              host.c_str(), static_cast<unsigned>(port));
        g_transport.close();
        g_debug_endpoint_host.clear();
        g_debug_endpoint_port = 0;
    }
    if (!g_transport.is_open()) {
        if (!g_transport.open(host.c_str(), port)) {
            trace("DEBUG connect failed host=%s port=%u error=%s", host.c_str(),
                  static_cast<unsigned>(port), g_transport.last_error().c_str());
            return false;
        }
        g_debug_endpoint_host = host;
        g_debug_endpoint_port = port;
        trace("DEBUG connected mode=%lu host=%s port=%u",
              static_cast<unsigned long>(settings.mode), host.c_str(),
              static_cast<unsigned>(port));
    }
    uint32_t dpidr = 0;
    return g_transport.attach(dpidr);
}

bool reconnect_debug_transport()
{
    {
        std::lock_guard<std::mutex> connection_lock(g_debug_connection_mutex);
        g_transport.close();
        g_debug_endpoint_host.clear();
        g_debug_endpoint_port = 0;
    }
    Sleep(30);
    const bool ok = ensure_connected();
    trace("DEBUG reconnect result=%u", ok ? 0u : 1u);
    return ok;
}

bool ensure_flash_connected()
{
    std::lock_guard<std::mutex> connection_lock(g_flash_connection_mutex);
    const esp_dap::DriverSettings settings = esp_dap::load_driver_settings();
    if (settings.mode == esp_dap::ConnectionMode::UsbCmsisDap) {
        trace("FLASH USB CMSIS-DAP mode selected; use Keil CMSIS-DAP driver");
        return false;
    }
    if (settings.mode == esp_dap::ConnectionMode::PublicRelay &&
        !esp_dap::ensure_relay_helper_running()) {
        trace("FLASH public relay helper unavailable status=%s",
              esp_dap::relay_status_text().c_str());
        return false;
    }
    const std::string host = settings.mode == esp_dap::ConnectionMode::PublicRelay
        ? "127.0.0.1" : settings.lan_host;
    const uint16_t port = settings.mode == esp_dap::ConnectionMode::PublicRelay
        ? settings.local_flash_port : settings.flash_port;
    if (g_flash_transport.is_open() &&
        (g_flash_endpoint_host != host || g_flash_endpoint_port != port)) {
        trace("FLASH endpoint changed old=%s:%u new=%s:%u; reconnecting",
              g_flash_endpoint_host.c_str(), static_cast<unsigned>(g_flash_endpoint_port),
              host.c_str(), static_cast<unsigned>(port));
        g_flash_transport.close();
        g_flash_endpoint_host.clear();
        g_flash_endpoint_port = 0;
    }
    if (g_flash_transport.is_open()) return true;
    if (!g_flash_transport.open(host.c_str(), port)) {
        trace("FLASH connect failed host=%s port=%u error=%s", host.c_str(),
              static_cast<unsigned>(port), g_flash_transport.last_error().c_str());
        return false;
    }
    g_flash_endpoint_host = host;
    g_flash_endpoint_port = port;
    trace("FLASH connected mode=%lu host=%s port=%u",
          static_cast<unsigned long>(settings.mode), host.c_str(),
          static_cast<unsigned>(port));
    return true;
}


uint32_t active_vector_base(uint32_t fallback = 0x08000000u)
{
    const esp_dap::DriverSettings settings = esp_dap::load_driver_settings();
    if (!settings.automatic_algorithm && settings.flash_start)
        return settings.flash_start;
    std::vector<esp_dap::ProjectFlashAlgorithm> algorithms;
    std::string error;
    if (esp_dap::resolve_active_project_flash(algorithms, error) &&
        !algorithms.empty() && algorithms.front().flash_start)
        return algorithms.front().flash_start;
    trace("RESET_VECTOR project lookup fallback=0x%08lX error=%s",
          static_cast<unsigned long>(fallback), error.c_str());
    return fallback;
}

bool restore_user_reset_vector(uint32_t vector_base, bool run_after)
{
    uint8_t vectors[8]{};
    bool vectors_read = false;
    for (unsigned attempt = 1; attempt <= 4 && !vectors_read; ++attempt) {
        if (attempt > 1) Sleep(50);
        vectors_read = g_transport.read_memory(vector_base, vectors, sizeof(vectors));
        if (!vectors_read)
            trace("RESET_VECTOR read retry=%u base=0x%08lX", attempt,
                  static_cast<unsigned long>(vector_base));
    }
    if (!vectors_read) return false;
    const uint32_t initial_sp = uint32_t(vectors[0]) | (uint32_t(vectors[1]) << 8) |
        (uint32_t(vectors[2]) << 16) | (uint32_t(vectors[3]) << 24);
    const uint32_t reset_pc = uint32_t(vectors[4]) | (uint32_t(vectors[5]) << 8) |
        (uint32_t(vectors[6]) << 16) | (uint32_t(vectors[7]) << 24);
    if (!initial_sp || initial_sp == 0xFFFFFFFFu || !(reset_pc & 1u) ||
        reset_pc == 0xFFFFFFFFu) {
        trace("RESET_VECTOR invalid base=0x%08lX sp=0x%08lX pc=0x%08lX",
              static_cast<unsigned long>(vector_base), static_cast<unsigned long>(initial_sp),
              static_cast<unsigned long>(reset_pc));
        return false;
    }

    // VTOR is optional on some M0 targets; register restoration is authoritative.
    const uint8_t vtor[4] = {static_cast<uint8_t>(vector_base),
        static_cast<uint8_t>(vector_base >> 8), static_cast<uint8_t>(vector_base >> 16),
        static_cast<uint8_t>(vector_base >> 24)};
    const bool vtor_ok = g_transport.write_memory(0xE000ED08u, vtor, sizeof(vtor));
    std::unordered_map<unsigned, uint32_t> registers{
        {13, initial_sp}, {15, reset_pc}, {16, 0x01000000u}};
    if (!g_transport.write_registers(registers)) {
        trace("RESET_VECTOR register restore failed base=0x%08lX", static_cast<unsigned long>(vector_base));
        return false;
    }
    g_last_halt_pc.store(reset_pc & ~1u);
    if (g_current_pc) *g_current_pc = reset_pc & ~1u;
    trace("RESET_VECTOR restored base=0x%08lX sp=0x%08lX pc=0x%08lX vtor=%u run=%u",
          static_cast<unsigned long>(vector_base), static_cast<unsigned long>(initial_sp),
          static_cast<unsigned long>(reset_pc), vtor_ok ? 1u : 0u, run_after ? 1u : 0u);
    return !run_after || g_transport.run();
}
bool read_algorithm_manifest(esp_dap::AlgorithmMetadata &metadata,
                             uint32_t &clock_hz,
                             std::vector<uint8_t> &algorithm,
                             uint32_t image_start,
                             uint32_t image_size)
{
    const esp_dap::DriverSettings settings = esp_dap::load_driver_settings();
    if (!settings.automatic_algorithm) {
        if (settings.flm_path.empty() || !settings.flash_size || !settings.ram_size) {
            trace("FLASH manual algorithm settings are incomplete");
            return false;
        }
        metadata.flash_start = settings.flash_start;
        metadata.flash_size = settings.flash_size;
        metadata.ram_start = settings.ram_start;
        metadata.ram_size = settings.ram_size;
        metadata.rw_base = settings.rw_base;
        metadata.target_core = settings.target_core;
        metadata.abi_flags = settings.abi_flags;
        const size_t slash = settings.flm_path.find_last_of("\\/");
        metadata.name = slash == std::string::npos
            ? settings.flm_path : settings.flm_path.substr(slash + 1);
        clock_hz = settings.clock_hz;
        std::ifstream file(settings.flm_path, std::ios::binary | std::ios::ate);
        if (!file) {
            trace("FLASH manual algorithm open failed path=%s", settings.flm_path.c_str());
            return false;
        }
        const std::streamoff file_size = file.tellg();
        if (file_size <= 0 || file_size > 64 * 1024 * 1024) return false;
        algorithm.resize(static_cast<size_t>(file_size));
        file.seekg(0);
        if (!file.read(reinterpret_cast<char *>(algorithm.data()), file_size)) return false;
        trace("FLASH manual algorithm name=%s bytes=%lu flash=0x%08lX/0x%08lX ram=0x%08lX/0x%08lX",
              metadata.name.c_str(), static_cast<unsigned long>(algorithm.size()),
              static_cast<unsigned long>(metadata.flash_start),
              static_cast<unsigned long>(metadata.flash_size),
              static_cast<unsigned long>(metadata.ram_start),
              static_cast<unsigned long>(metadata.ram_size));
        return true;
    }
    std::vector<esp_dap::ProjectFlashAlgorithm> project_algorithms;
    std::string resolve_error;
    if (!esp_dap::resolve_active_project_flash(project_algorithms, resolve_error) ||
        project_algorithms.empty()) {
        trace("FLASH auto algorithm resolution failed: %s", resolve_error.c_str());
        return false;
    }
    auto selected_it = project_algorithms.begin();
    const uint64_t image_end = uint64_t(image_start) + image_size;
    for (auto it = project_algorithms.begin(); it != project_algorithms.end(); ++it) {
        const uint64_t algorithm_end = uint64_t(it->flash_start) + it->flash_size;
        if (uint64_t(image_start) < algorithm_end && image_end > it->flash_start) {
            selected_it = it;
            break;
        }
    }
    const auto &selected = *selected_it;
    metadata.flash_start = selected.flash_start;
    metadata.flash_size = selected.flash_size;
    metadata.ram_start = selected.ram_start;
    metadata.ram_size = selected.ram_size;
    metadata.rw_base = selected.rw_base;
    metadata.target_core = selected.target_core;
    metadata.abi_flags = selected.abi_flags;
    metadata.name = selected.description.empty()
        ? selected.flm_path.substr(selected.flm_path.find_last_of("\\/") + 1)
        : selected.description;
    clock_hz = selected.clock_hz;
    std::ifstream file(selected.flm_path, std::ios::binary | std::ios::ate);
    if (!file) {
        trace("FLASH active project FLM open failed path=%s",
              selected.flm_path.c_str());
        return false;
    }
    const std::streamoff file_size = file.tellg();
    if (file_size <= 0 || file_size > 64 * 1024 * 1024) return false;
    algorithm.resize(static_cast<size_t>(file_size));
    file.seekg(0);
    if (!file.read(reinterpret_cast<char *>(algorithm.data()), file_size)) return false;
    trace("FLASH_AUTO_PROJECT project=%s target=%s device=%s pack=%s flm=%s "
          "flash=0x%08lX/0x%08lX ram=0x%08lX/0x%08lX clock=%lu",
          selected.project_path.c_str(), selected.target_name.c_str(),
          selected.device.c_str(), selected.pack_id.c_str(), selected.flm_path.c_str(),
          static_cast<unsigned long>(metadata.flash_start),
          static_cast<unsigned long>(metadata.flash_size),
          static_cast<unsigned long>(metadata.ram_start),
          static_cast<unsigned long>(metadata.ram_size),
          static_cast<unsigned long>(clock_hz));
    return true;
}

class KeilProgress {
public:
    KeilProgress()
    {
        static char label[] = "ESP-DAP Flash Download:";
        start(label);
    }

    KeilProgress(const KeilProgress &) = delete;
    KeilProgress &operator=(const KeilProgress &) = delete;

    void restart(char *label)
    {
        kill();
        start(label);
    }

    void show_result(char *text)
    {
        if (!active_ || !text) return;
        OIL progress{};
        progress.Job = PROGRESS_SETTEXT;
        progress.pos = 100;
        progress.low = 0;
        progress.hig = 100;
        progress.ctext = text;
        g_callback(AG_CB_PROGRESS, &progress);
        g_callback(AG_CB_FORCEUPDATE, nullptr);
    }

    void set(uint32_t percent, char * = nullptr)
    {
        if (!active_) return;
        percent = std::min<uint32_t>(percent, 100);
        if (last_percent_ == static_cast<int>(percent)) return;
        OIL progress{};
        progress.Job = PROGRESS_SETPOS;
        progress.pos = static_cast<I32>(percent);
        progress.low = 0;
        progress.hig = 100;
        g_callback(AG_CB_PROGRESS, &progress);
        g_callback(AG_CB_FORCEUPDATE, nullptr);
        last_percent_ = static_cast<int>(percent);
        trace("KEIL_PROGRESS phase=%s pos=%lu", current_label_,
              static_cast<unsigned long>(percent));
    }

    ~KeilProgress() { kill(); }

private:
    void start(char *label)
    {
        if (!g_callback) return;
        OIL progress{};
        progress.Job = PROGRESS_INIT;
        progress.pos = 0;
        progress.low = 0;
        progress.hig = 100;
        progress.label = label;
        progress.ctext = nullptr;
        g_callback(AG_CB_PROGRESS, &progress);
        g_callback(AG_CB_FORCEUPDATE, nullptr);
        active_ = true;
        last_percent_ = -1;
        current_label_ = label;
        trace("KEIL_PROGRESS init phase=%s", current_label_);
        set(0);
    }

    void kill()
    {
        if (!active_) return;
        OIL progress{};
        progress.Job = PROGRESS_KILL;
        progress.low = 0;
        progress.hig = 100;
        g_callback(AG_CB_PROGRESS, &progress);
        g_callback(AG_CB_FORCEUPDATE, nullptr);
        trace("KEIL_PROGRESS kill phase=%s", current_label_);
        active_ = false;
        last_percent_ = -1;
    }

    bool active_ = false;
    int last_percent_ = -1;
    const char *current_label_ = "";
};

void keil_status_message(char *message)
{
    if (!g_callback) return;
    // AG_CB_MSGSTRING updates Keil's native status pane without asking the
    // debugger command interpreter to evaluate target expressions.
    const U32 result = g_callback(AG_CB_MSGSTRING, message);
    g_callback(AG_CB_FORCEUPDATE, nullptr);
    trace("KEIL_STATUS %s callback=%lu", message,
          static_cast<unsigned long>(result));
}

struct FlashProgressContext {
    FLASHPARM *flash = nullptr;
    uint32_t total = 0;
    std::atomic<uint32_t> percent{35};
    std::atomic<uint32_t> phase_percent{0};
    std::atomic<uint32_t> phase{0};
    std::atomic<bool> event_seen{false};
};

bool on_flash_progress(uint32_t phase, uint32_t address,
                       uint32_t completed, uint32_t phase_total,
                       void *opaque)
{
    auto &context = *static_cast<FlashProgressContext *>(opaque);
    if (!context.flash || context.flash->Stop) return false;
    uint32_t base = 35, span = 0;
    const char *name = "unknown";
    if (phase == 0x100) { base = 30; span = 3; name = "preparing"; }
    else if (phase == 0x200) { base = 33; span = 2; name = "loading-flm"; }
    else if (phase == 1) { base = 35; span = 15; name = "erase"; }
    else if (phase == 2) { base = 50; span = 35; name = "program"; }
    else if (phase == 4) { base = 85; span = 13; name = "verify"; }
    const uint64_t fraction = phase_total
        ? (uint64_t(completed) * span) / phase_total : 0;
    const uint32_t percent = std::min<uint32_t>(98, base + static_cast<uint32_t>(fraction));
    context.flash->ActSize = static_cast<uint32_t>(
        (uint64_t(context.total) * percent) / 100);
    // This callback runs inside the FLASH_END receive worker.  Keep Keil UI
    // callbacks on the original AGDI thread and only publish atomic state here.
    const uint32_t phase_percent = phase_total
        ? std::min<uint32_t>(100, static_cast<uint32_t>(
              (uint64_t(completed) * 100) / phase_total))
        : 0;
    context.phase.store(phase, std::memory_order_relaxed);
    context.percent.store(percent, std::memory_order_relaxed);
    context.phase_percent.store(phase_percent, std::memory_order_relaxed);
    context.event_seen.store(true, std::memory_order_release);
    trace("FLASH_PROGRESS phase=%s address=0x%08lX completed=%lu/%lu percent=%lu Stop=%lu",
          name, static_cast<unsigned long>(address),
          static_cast<unsigned long>(completed),
          static_cast<unsigned long>(phase_total),
          static_cast<unsigned long>(percent),
          static_cast<unsigned long>(context.flash->Stop));
    return !context.flash->Stop;
}

bool upload_flash_image(FLASHPARM &flash)
{
    const auto download_started = std::chrono::steady_clock::now();
    KeilProgress keil_progress;
    static char connect_text[] = "Connecting to remote probe...";
    static char algorithm_text[] = "Loading flash algorithm...";
    static char transfer_text[] = "Transferring image...";
    keil_progress.set(0, connect_text);

    const uint32_t total = flash.many;
    const uint8_t *image = flash.image;
    flash.ActSize = 0;
    if ((!image && total) || flash.Stop) {
        trace("FLASH invalid/cancelled image=%p total=%lu Stop=%lu", image,
              static_cast<unsigned long>(total),
              static_cast<unsigned long>(flash.Stop));
        return false;
    }
    if (!ensure_flash_connected()) return false;
    keil_progress.set(2, algorithm_text);

    const uint32_t crc = esp_dap::flash_crc32(image, total);
    std::array<uint8_t, 32> sha{};
    if (!esp_dap::flash_sha256(image, total, sha)) {
        trace("FLASH SHA-256 calculation failed");
        return false;
    }
    esp_dap::AlgorithmMetadata algorithm_metadata{};
    std::vector<uint8_t> algorithm_image;
    uint32_t clock_hz = 0;
    if (!read_algorithm_manifest(algorithm_metadata, clock_hz, algorithm_image,
                                 flash.start, total))
        return false;
    std::array<uint8_t, 32> algorithm_digest{};
    bool algorithm_cache_hit = false;
    trace("ALGO_DECLARE name=%s bytes=%lu", algorithm_metadata.name.c_str(),
          static_cast<unsigned long>(algorithm_image.size()));
    if (!g_flash_transport.ensure_algorithm(
            algorithm_metadata, algorithm_image.data(), algorithm_image.size(),
            algorithm_digest, algorithm_cache_hit)) {
        trace("ALGO upload/cache failed error=%s",
              g_flash_transport.last_error().c_str());
        return false;
    }
    trace("ALGO_CACHE result=%s name=%s bytes=%lu",
          algorithm_cache_hit ? "HAVE" : "UPLOADED",
          algorithm_metadata.name.c_str(),
          static_cast<unsigned long>(algorithm_image.size()));
    flash.ActSize = total / 10;
    keil_progress.set(10, transfer_text);
    const std::vector<std::array<uint8_t, 32>> algorithms{algorithm_digest};
    uint32_t session = g_flash_session.fetch_add(1);
    if (!session) session = g_flash_session.fetch_add(1);
    const uint32_t phase_flags = esp_dap::load_driver_settings().phase_flags;
    trace("FLASH_BEGIN session=%lu start=0x%08lX total=%lu crc32=0x%08lX flags=0x%02lX",
          static_cast<unsigned long>(session), static_cast<unsigned long>(flash.start),
          static_cast<unsigned long>(total), static_cast<unsigned long>(crc),
          static_cast<unsigned long>(phase_flags));
    bool image_cache_hit = false;
    if (!g_flash_transport.begin(session, flash.start, total, crc,
                                 phase_flags, clock_hz, algorithms, sha,
                                 image_cache_hit)) {
        trace("FLASH_BEGIN failed error=%s", g_flash_transport.last_error().c_str());
        return false;
    }

    static char image_cache_label[] = "Image unchanged - cached:";
    static char image_cache_status[] = "Image unchanged; transfer skipped";
    if (image_cache_hit) {
        flash.ActSize = static_cast<uint32_t>((uint64_t(total) * 35) / 100);
        keil_progress.restart(image_cache_label);
        keil_progress.set(100);
        keil_status_message(image_cache_status);
        trace("FLASH_IMAGE_CACHE result=HIT start=0x%08lX bytes=%lu",
              static_cast<unsigned long>(flash.start), static_cast<unsigned long>(total));
    }

    for (uint32_t offset = image_cache_hit ? total : 0; offset < total;) {
        if (flash.Stop) {
            g_flash_transport.abort(session);
            trace("FLASH_ABORT session=%lu offset=%lu Stop=1",
                  static_cast<unsigned long>(session),
                  static_cast<unsigned long>(offset));
            return false;
        }
        const size_t amount = std::min<size_t>(1024, total - offset);
        if (!g_flash_transport.data(session, offset, image + offset, amount)) {
            const std::string error = g_flash_transport.last_error();
            g_flash_transport.abort(session);
            trace("FLASH_DATA failed session=%lu offset=%lu bytes=%lu error=%s",
                  static_cast<unsigned long>(session),
                  static_cast<unsigned long>(offset),
                  static_cast<unsigned long>(amount), error.c_str());
            return false;
        }
        offset += static_cast<uint32_t>(amount);
        // Network image transfer occupies 10..35% of the visible Keil
        // download progress; target-side erase/program/verify follows.
        flash.ActSize = total
            ? static_cast<uint32_t>((uint64_t(total) * 10 + uint64_t(offset) * 25) / 100)
            : 0;
        const uint32_t transfer_percent = total
            ? 10 + static_cast<uint32_t>((uint64_t(offset) * 25) / total)
            : 35;
        keil_progress.set(transfer_percent, transfer_text);
        trace("FLASH_DATA session=%lu next_offset=%lu bytes=%lu",
              static_cast<unsigned long>(session),
              static_cast<unsigned long>(offset),
              static_cast<unsigned long>(amount));
    }

    esp_dap::FlashResult result{};
    trace("FLASH_END session=%lu total=%lu", static_cast<unsigned long>(session),
          static_cast<unsigned long>(total));
    FlashProgressContext progress{};
    progress.flash = &flash;
    progress.total = total;
    g_flash_transport.set_progress_callback(on_flash_progress, &progress);

    // FLASH_END performs target erase/program/verify synchronously.  Run the
    // socket wait in a worker so the AGDI/UI thread can keep repainting.  New
    // firmware supplies exact FLASH_PROGRESS events; older firmware gets a
    // bounded elapsed-time fallback instead of freezing at 35% until completion.
    std::atomic<bool> end_done{false};
    bool ended = false;
    std::thread end_worker([&] {
        ended = g_flash_transport.end(session, crc, sha, result);
        end_done.store(true, std::memory_order_release);
    });

    static char preparing_label[] = "Preparing:";
    static char loading_flm_label[] = "Loading FLM:";
    static char erase_label[] = "Erase:";
    static char program_label[] = "Programming:";
    static char verify_label[] = "Verify:";
    static char erase_estimated_label[] = "Erase (estimated):";
    static char program_estimated_label[] = "Programming (estimated):";
    static char verify_estimated_label[] = "Verify (estimated):";
    static char waiting_result_text[] = "Waiting for probe result...";
    static char erase_done_message[] = "Erase ok";
    static char program_done_message[] = "Program ok";
    static char verify_ok_message[] = "Verify ok";

    uint32_t current_phase = 0;
    bool current_estimated = false;
    bool waiting_result_shown = false;
    bool erase_reported = false;
    bool program_reported = false;
    bool verify_reported = false;
    auto report_phase_done = [&](uint32_t phase, bool verified_result) {
        if (phase == 1 && !erase_reported) {
            append_build_output(erase_done_message);
            keil_status_message(erase_done_message);
            keil_progress.show_result(erase_done_message);
            Sleep(100);
            erase_reported = true;
        } else if (phase == 2 && !program_reported) {
            append_build_output(program_done_message);
            keil_status_message(program_done_message);
            keil_progress.show_result(program_done_message);
            Sleep(100);
            program_reported = true;
        } else if (phase == 4 && verified_result && !verify_reported) {
            append_build_output(verify_ok_message);
            keil_status_message(verify_ok_message);
            keil_progress.show_result(verify_ok_message);
            Sleep(100);
            verify_reported = true;
        }
    };
    auto enter_phase = [&](uint32_t phase, bool estimated) {
        if (phase == current_phase && estimated == current_estimated) return;
        if (current_phase && phase != current_phase) {
            keil_progress.set(100);
            // Only a forward real phase transition proves completion. Do not
            // print success when fallback switches to Preparing, or when the
            // probe retries Erase after an execution error.
            if (!current_estimated &&
                ((current_phase == 1 && phase == 2) ||
                 (current_phase == 2 && phase == 4)))
                report_phase_done(current_phase, false);
        }
        current_phase = phase;
        current_estimated = estimated;
        waiting_result_shown = false;
        if (phase == 0x100) keil_progress.restart(preparing_label);
        else if (phase == 0x200) keil_progress.restart(loading_flm_label);
        else if (phase == 1) keil_progress.restart(
            estimated ? erase_estimated_label : erase_label);
        else if (phase == 2) keil_progress.restart(
            estimated ? program_estimated_label : program_label);
        else if (phase == 4) keil_progress.restart(
            estimated ? verify_estimated_label : verify_label);
    };

    const auto wait_started = std::chrono::steady_clock::now();
    uint32_t last_fallback = 35;
    while (!end_done.load(std::memory_order_acquire)) {
        uint32_t phase = 1;
        uint32_t local_percent = 0;
        const bool has_real_progress = progress.event_seen.load(std::memory_order_acquire);
        if (has_real_progress) {
            phase = progress.phase.load(std::memory_order_relaxed);
            local_percent = progress.phase_percent.load(std::memory_order_relaxed);
        } else {
            const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                std::chrono::steady_clock::now() - wait_started).count();
            last_fallback = std::min<uint32_t>(95, 35 + static_cast<uint32_t>(elapsed / 100));
            // Older firmware has no phase events. Reserve visible time for
            // all three USB-style bars: erase ~1.0 s, program ~2.8 s, then verify.
            if (last_fallback < 45) {
                phase = 1;
                local_percent = ((last_fallback - 35) * 100) / 10;
            } else if (last_fallback < 73) {
                phase = 2;
                local_percent = ((last_fallback - 45) * 100) / 28;
            } else {
                phase = 4;
                local_percent = std::min<uint32_t>(99, ((last_fallback - 73) * 100) / 22);
            }
        }
        enter_phase(phase, !has_real_progress);
        keil_progress.set(local_percent);
        if (!has_real_progress && phase == 4 && local_percent >= 99 &&
            !waiting_result_shown) {
            keil_progress.show_result(waiting_result_text);
            keil_status_message(waiting_result_text);
            waiting_result_shown = true;
        }
        Sleep(25);
    }
    end_worker.join();
    g_flash_transport.set_progress_callback(nullptr, nullptr);
    if (!progress.event_seen.load(std::memory_order_acquire))
        trace("FLASH_PROGRESS fallback final=%lu", static_cast<unsigned long>(last_fallback));
    if (!ended) {
        trace("FLASH_END failed error=%s", g_flash_transport.last_error().c_str());
        return false;
    }
    bool verified = result.state == 2 && result.total == total &&
                          result.crc32 == crc && result.verify_ok == 1 &&
                          result.sha256 == sha;
    if (verified) {
        flash.ActSize = total;
        // Complete every enabled phase in USB-style order. Normally the live
        // progress stream has already entered all three phases; this also gives
        // older firmware a deterministic final display and result messages.
        if ((phase_flags & 1u) && !erase_reported) {
            enter_phase(1, false); keil_progress.set(100); report_phase_done(1, false);
        }
        if ((phase_flags & 2u) && !program_reported) {
            enter_phase(2, false); keil_progress.set(100); report_phase_done(2, false);
        }
        if (phase_flags & 4u) {
            enter_phase(4, false); keil_progress.set(100); report_phase_done(4, true);
        }
        const auto elapsed_ms = std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - download_started).count();
        schedule_download_summary(static_cast<uint64_t>(elapsed_ms));
        char elapsed_status[21]{};
        sprintf_s(elapsed_status, "Download %.3f s",
                  static_cast<double>(elapsed_ms) / 1000.0);
        keil_status_message(elapsed_status);
    }
    if (verified && (phase_flags & 8u)) {
        // FLM execution owns and reconfigures the target core. Rebuild the
        // debug channel even when its TCP socket still looks open, especially
        // after switching Public Relay <-> LAN in the same uVision process.
        {
            std::lock_guard<std::mutex> connection_lock(g_debug_connection_mutex);
            g_transport.close();
            g_debug_endpoint_host.clear();
            g_debug_endpoint_port = 0;
        }
        const bool connected = ensure_connected();
        bool reset_run = connected && g_transport.reset(true) &&
                         restore_user_reset_vector(flash.start, true);
        if (!reset_run && connected) reset_run = g_transport.reset(false);
        trace("FLASH_RESET_RUN result=%u vector=0x%08lX",
              reset_run ? 0u : 1u, static_cast<unsigned long>(flash.start));
        // Programming and verification already succeeded. Keep Flash Load
        // successful while reporting reset/run separately in the trace.
    }
    trace("FLASH_END result state=%lu total=%lu crc32=0x%08lX verify_ok=%lu verified=%u",
          static_cast<unsigned long>(result.state),
          static_cast<unsigned long>(result.total),
          static_cast<unsigned long>(result.crc32),
          static_cast<unsigned long>(result.verify_ok), verified ? 1u : 0u);
    return verified;
}

void begin_debug_prewarm()
{
    std::lock_guard<std::mutex> lock(g_prewarm_mutex);
    if (g_prewarm_reset.valid()) return;
    trace("DEBUG_PREWARM start (overlap AXF symbols)");
    g_prewarm_reset = std::async(std::launch::async, [] {
        const auto started = std::chrono::steady_clock::now();
        const bool ok = g_transport.reset(true);
        const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
            std::chrono::steady_clock::now() - started).count();
        trace("DEBUG_PREWARM done ok=%u elapsed_ms=%lld", ok ? 1u : 0u,
              static_cast<long long>(elapsed));
        return ok;
    });
}

bool consume_debug_prewarm(bool &available)
{
    std::future<bool> pending;
    {
        std::lock_guard<std::mutex> lock(g_prewarm_mutex);
        available = g_prewarm_reset.valid();
        if (available) pending = std::move(g_prewarm_reset);
    }
    return available && pending.get();
}

unsigned program_uvision_breakpoints();
int find_breakpoint_slot(uint32_t address);
int allocate_breakpoint_slot(uint32_t address);
bool remove_breakpoint(uint32_t address);

uint64_t next_break_event()
{
    return g_break_event_sequence.fetch_add(1);
}

bool list_breakpoint_enabled(uint32_t address)
{
    AG_BP *bp = g_bp_head ? *g_bp_head : nullptr;
    for (unsigned visited = 0; bp && visited < 256; ++visited, bp = bp->next) {
        if (bp->type == 0 && bp->Adr == address) return bp->enabled != 0;
    }
    return false;
}

bool publish_current_pc(const char *reason)
{
    std::unordered_map<unsigned, uint32_t> values;
    if (!g_transport.read_registers(0x1FFFF, values)) {
        trace("CURRENT_PC read failed reason=%s error=%s; reconnecting", reason,
              g_transport.last_error().c_str());
        if (!reconnect_debug_transport() ||
            !g_transport.read_registers(0x1FFFF, values)) {
            trace("CURRENT_PC retry failed reason=%s error=%s", reason,
                  g_transport.last_error().c_str());
            return false;
        }
    }
    const auto found = values.find(15);
    if (found == values.end()) {
        trace("CURRENT_PC missing reason=%s", reason);
        return false;
    }
    {
        std::lock_guard<std::mutex> lock(g_reg_snapshot_mutex);
        g_halt_regs = values;
        g_halt_regs_valid = true;
    }
    const U32 pc = found->second & ~1u;
    if (pc) g_last_halt_pc.store(pc);
    if (g_current_pc && pc) *g_current_pc = pc;
    trace("CURRENT_PC publish reason=%s pc=0x%08lX pointer=%p",
          reason, static_cast<unsigned long>(pc), g_current_pc);
    return true;
}

bool write_dhcsr(uint32_t value)
{
    uint8_t bytes[4] = {
        static_cast<uint8_t>(value), static_cast<uint8_t>(value >> 8),
        static_cast<uint8_t>(value >> 16), static_cast<uint8_t>(value >> 24)};
    return g_transport.write_memory(kDhcsrAddress, bytes, sizeof(bytes));
}

// Halting the core does not stop the STM32 independent watchdog unless the
// DBGMCU freeze bits are set, so a long halt at a breakpoint is followed by a
// watchdog reset moments after every resume. Program the freeze bits for the
// common STM32 register layouts; addresses the target rejects are skipped.
void freeze_target_watchdogs()
{
    struct FreezeReg { uint32_t address; uint32_t bits; const char *name; };
    static const FreezeReg kFreezeRegs[] = {
        {0xE0042004u, 0x00000307u, "DBGMCU_CR"},      // F1: low-power dbg + IWDG/WWDG stop
        {0xE0042008u, 0x00001800u, "DBGMCU_APB1_FZ"}, // F2/F4/F7/L1: WWDG/IWDG stop
    };
    for (const auto &reg : kFreezeRegs) {
        uint8_t bytes[4]{};
        if (!g_transport.read_memory(reg.address, bytes, sizeof(bytes))) continue;
        uint32_t value = static_cast<uint32_t>(bytes[0]) | (static_cast<uint32_t>(bytes[1]) << 8) |
                         (static_cast<uint32_t>(bytes[2]) << 16) | (static_cast<uint32_t>(bytes[3]) << 24);
        if ((value & reg.bits) == reg.bits) continue;
        value |= reg.bits;
        uint8_t out[4] = {
            static_cast<uint8_t>(value), static_cast<uint8_t>(value >> 8),
            static_cast<uint8_t>(value >> 16), static_cast<uint8_t>(value >> 24)};
        if (g_transport.write_memory(reg.address, out, sizeof(out)))
            trace("DEBUG watchdog freeze %s=0x%08lX", reg.name,
                  static_cast<unsigned long>(value));
    }
}

// ARMv7-M forbids changing C_MASKINTS in the same DHCSR write that clears
// C_HALT. Set C_MASKINTS while halted first so the probe's single-write step
// request stays architecturally valid, then drop it again once re-halted.
bool step_safely(uint32_t timeout_ms)
{
    write_dhcsr(kDhcsrKey | kDhcsrDebugEn | kDhcsrHaltReq | kDhcsrMaskInts);
    const bool ok = g_transport.step(timeout_ms);
    write_dhcsr(kDhcsrKey | kDhcsrDebugEn | kDhcsrHaltReq);
    return ok;
}

bool wait_until_halted()
{
    auto next_window_update = std::chrono::steady_clock::now() + std::chrono::seconds(2);
    unsigned state_failures = 0;
    while (!g_stop_requested.load()) {
        {
            std::lock_guard<std::mutex> lock(g_break_mutex);
            program_uvision_breakpoints();
        }
        uint32_t state = 0;
        if (!g_transport.state(state)) {
            // Rebuild a dead LAN/relay session before the next state poll.
            if (++state_failures > 3 || !reconnect_debug_transport()) {
                trace("RUN state poll failed error=%s",
                      g_transport.last_error().c_str());
                return false;
            }
            Sleep(100);
            continue;
        }
        state_failures = 0;
        if (state & kDhcsrResetSt) {
            // The target reset behind our back (watchdog, NRST, firmware
            // self-reset). That wipes DHCSR.C_DEBUGEN and every FPB
            // comparator, so re-arm both or no breakpoint will ever hit.
            trace("RUN target reset detected dhcsr=0x%08lX rearming",
                  static_cast<unsigned long>(state));
            write_dhcsr(kDhcsrKey | kDhcsrDebugEn);
            freeze_target_watchdogs();
            std::lock_guard<std::mutex> lock(g_break_mutex);
            std::array<uint32_t, 6> lost = g_breakpoints;
            g_breakpoints.fill(0);
            for (size_t i = 0; i < lost.size(); ++i)
                if (lost[i]) allocate_breakpoint_slot(lost[i]);
        }
        if (state & kDhcsrHalted) {
            publish_current_pc("halt-detected");
            return true;
        }

        const auto now = std::chrono::steady_clock::now();
        if (now >= next_window_update) {
            bool menu_found = false;
            const bool menu_checked = periodic_window_update_checked(menu_found);
            const bool enabled = menu_found ? menu_checked : true;
            trace("PERIODIC_UPDATE tick menu_found=%u checked=%u enabled=%u callback=%p",
                  menu_found ? 1u : 0u, menu_checked ? 1u : 0u, enabled ? 1u : 0u,
                  reinterpret_cast<void *>(g_callback));
            if (enabled && g_callback) {
                const auto update_started = std::chrono::steady_clock::now();
                const U32 result = g_callback(AG_CB_FORCEUPDATE, nullptr);
                const auto elapsed = std::chrono::duration_cast<std::chrono::milliseconds>(
                    std::chrono::steady_clock::now() - update_started).count();
                trace("PERIODIC_UPDATE complete result=%lu elapsed_ms=%lld",
                      static_cast<unsigned long>(result), static_cast<long long>(elapsed));
            }
            do {
                next_window_update += std::chrono::seconds(2);
            } while (next_window_update <= std::chrono::steady_clock::now());
        }
        Sleep(200);
    }
    const bool halted = g_transport.halt(1000);
    if (halted) publish_current_pc("stop-request");
    return halted;
}

int find_breakpoint_slot(uint32_t address)
{
    for (size_t i = 0; i < g_breakpoints.size(); ++i)
        if (g_breakpoints[i] == address) return static_cast<int>(i);
    return -1;
}

int allocate_breakpoint_slot(uint32_t address)
{
    int existing = find_breakpoint_slot(address);
    if (existing >= 0) return existing;
    for (size_t i = 0; i < g_breakpoints.size(); ++i) {
        if (!g_breakpoints[i]) {
            if (!g_transport.set_breakpoint(static_cast<uint8_t>(i), address)) return -1;
            g_breakpoints[i] = address;
            trace("BREAKPOINT remote-set slot=%lu address=0x%08lX",
                  static_cast<unsigned long>(i), static_cast<unsigned long>(address));
            return static_cast<int>(i);
        }
    }
    return -1;
}

bool remove_breakpoint(uint32_t address)
{
    int slot = find_breakpoint_slot(address);
    if (slot < 0) return true;
    if (!g_transport.clear_breakpoint(static_cast<uint8_t>(slot))) return false;
    g_breakpoints[slot] = 0;
    trace("BREAKPOINT remote-clear event=%llu slot=%d address=0x%08lX",
          static_cast<unsigned long long>(next_break_event()), slot,
          static_cast<unsigned long>(address));
    return true;
}

void clear_programmed_breakpoints()
{
    for (size_t slot = 0; slot < g_breakpoints.size(); ++slot) {
        if (!g_breakpoints[slot]) continue;
        g_transport.clear_breakpoint(static_cast<uint8_t>(slot));
        g_breakpoints[slot] = 0;
    }
}

unsigned program_uvision_breakpoints()
{
    unsigned programmed = 0;
    // The classic AGDI attribute image below stays authoritative even when
    // uVision never handed over its breakpoint list head.
    AG_BP *bp = g_bp_head ? *g_bp_head : nullptr;
    // ?Vision owns this linked list. Limit traversal defensively so a damaged
    // project-side node never holds the execution thread indefinitely.
    for (unsigned visited = 0; bp && visited < 256; ++visited, bp = bp->next) {
        if (bp->type != 0 || !bp->enabled || !bp->Adr) continue;
        const auto explicit_state = g_memory_attributes.find(bp->Adr);
        if (explicit_state != g_memory_attributes.end() &&
            (!(explicit_state->second & AG_ATR_BREAK) ||
             (explicit_state->second & AG_ATR_BPDIS)))
            continue;
        if (find_breakpoint_slot(bp->Adr) >= 0) continue;
        const int slot = allocate_breakpoint_slot(bp->Adr);
        trace("BREAKPOINT sync address=0x%08lX enabled=%u slot=%d",
              static_cast<unsigned long>(bp->Adr),
              static_cast<unsigned>(bp->enabled), slot);
        if (slot >= 0) ++programmed;
    }
    // Some current ?Vision paths update executable-memory attributes before
    // (or instead of) linking the AG_BP node, especially when a breakpoint is
    // added while the target is running. Capture that representation too.
    for (const auto &entry : g_memory_attributes) {
        if (!(entry.second & AG_ATR_BREAK) || (entry.second & AG_ATR_BPDIS)) continue;
        if (find_breakpoint_slot(entry.first) >= 0) continue;
        const int slot = allocate_breakpoint_slot(entry.first);
        if (slot >= 0) ++programmed;
    }
    if (programmed)
        trace("BREAKPOINT sync complete programmed=%u", programmed);
    return programmed;
}

} // namespace

extern "C" __declspec(dllexport) int __cdecl DllUv3Cap(unsigned long nCode, void *vp)
{
    trace("DllUv3Cap enter code=%lu vp=%p", nCode, vp);
    // Cortex target drivers shipped with current MDK identify the CPU family
    // with value 7. Calls 1/100/110 are setup/capability probes; this driver
    // has no separate settings dialog, so the default configuration is valid.
    int result = 0;
    switch (nCode) {
    case 2: result = 7; break;
    case 1:
    case 110:
        if (vp) {
            // Release the probe before the modal settings window starts its
            // live endpoint checks.  The ESP32 RPC services are intentionally
            // single-client, so retaining these sockets makes a healthy probe
            // appear disconnected/busy in the status panel.
            g_transport.close();
            g_flash_transport.close();
            esp_dap::show_driver_settings();
        }
        result = 1;
        break;
    case 100: result = 1; break;
    default: result = 0; break;
    }
    trace("DllUv3Cap leave code=%lu result=%d", nCode, result);
    return result;
}

extern "C" __declspec(dllexport) int __cdecl EnumUvARM7(void *vp, unsigned long nCode)
{
    const int result = nCode == 2 ? 7 : 0;
    trace("EnumUvARM7 code=%lu vp=%p result=%d", nCode, vp, result);
    return result;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_Init(U16 nCode, void *vp)
{
    const U16 group = nCode & 0xFF00;
    trace("AG_Init enter code=0x%04X group=0x%04X item=0x%02X vp=%p",
          nCode, group, nCode & 0x00FF, vp);
    const U16 item = nCode & 0x00FF;
    if (group == AG_INITFEATURES) {
        if (vp) {
            auto *support = static_cast<SUPP *>(vp);
            std::memset(support, 0, sizeof(*support));
            support->MemAccR = 1;
            support->RegAccR = 1;
            support->ResetR = 1;
            support->ExtBrk = 1;
            support->ExtBrkSupp = 1;
        }
        const U32 result = ensure_connected() ? kSuccess : kFailure;
        if (result == kSuccess) freeze_target_watchdogs();
        trace("AG_Init AG_INITFEATURES result=%lu", static_cast<unsigned long>(result));
        return result;
    }
    if (group == AG_GETFEATURE) {
        U32 result = 0;
        switch (item) {
        case AG_F_MEMACCR: case AG_F_REGACCR: case AG_F_RESETR:
        case AG_F_EXTBRKSUPP:
            result = 1;
            break;
        case AG_F_TRACE: case AG_F_COVERAGE: case AG_F_PALYZE: case AG_F_MEMMAP:
        default:
            result = 0;
            break;
        }
        trace("AG_Init AG_GETFEATURE item=0x%02X result=%lu", item,
              static_cast<unsigned long>(result));
        return result;
    }
    // ?Vision spends several seconds parsing AXF symbols between 0x0321
    // and 0x0322. Reset/halt and persistent RAM prefetch are independent of
    // that local work, so overlap them instead of starting after symbol load.
    if (group == AG_INITITEM && item == 0x21) {
        begin_debug_prewarm();
        return kSuccess;
    }
    if (group == AG_INITITEM && item == AG_INITBPHEAD) {
        g_bp_head = static_cast<AG_BP **>(vp);
        trace("AG_Init AG_INITBPHEAD pointer=%p head=%p", vp,
              g_bp_head ? static_cast<void *>(*g_bp_head) : nullptr);
        return kSuccess;
    }
    if (group == AG_INITITEM && item == AG_INITCURPC) {
        g_current_pc = static_cast<U32 *>(vp);
        trace("AG_Init AG_INITCURPC pointer=%p value=0x%08lX", vp,
              static_cast<unsigned long>(g_current_pc ? *g_current_pc : 0));
        return kSuccess;
    }
    if (group == AG_INITITEM && item == AG_INITCALLBACK) {
        g_callback = reinterpret_cast<pCBF>(vp);
        trace("AG_Init AG_INITCALLBACK callback=%p", vp);
        return kSuccess;
    }
    if (group == AG_INITITEM && item == AG_INITFLASHLOAD) {
        trace("FLASH AG_INITFLASHLOAD");
        return kSuccess;
    }
    if (group == AG_INITITEM && item == AG_STARTFLASHLOAD) {
        trace("FLASH AG_STARTFLASHLOAD callback=%p", reinterpret_cast<void *>(g_callback));
        if (g_callback) {
            const U32 raw = g_callback(AG_CB_GETFLASHPARAM, nullptr);
            auto *flash = reinterpret_cast<FLASHPARM *>(static_cast<uintptr_t>(raw));
            trace("FLASH AG_CB_GETFLASHPARAM return=0x%08lX ptr=%p",
                  static_cast<unsigned long>(raw), flash);
            if (flash) {
                trace("FLASH PARAM start=0x%08lX many=%lu image=%p ActSize=%lu Stop=%lu",
                      static_cast<unsigned long>(flash->start),
                      static_cast<unsigned long>(flash->many), flash->image,
                      static_cast<unsigned long>(flash->ActSize),
                      static_cast<unsigned long>(flash->Stop));
                const bool ok = upload_flash_image(*flash);
                trace("FLASH transaction completion result=%u ActSize=%lu",
                      ok ? 0u : 1u, static_cast<unsigned long>(flash->ActSize));
                return ok ? kSuccess : kFailure;
            }
        }
        trace("FLASH transaction completion result=1 (missing callback/parameters)");
        return kFailure;
    }
    if (group == AG_EXECITEM) {
        if (item == AG_RESET) {
            bool prewarm_available = false;
            const bool prewarm_ok = consume_debug_prewarm(prewarm_available);
            bool ok = prewarm_available && prewarm_ok;
            if (!ok) ok = g_transport.reset(true);
            // Another client or a slow reset can leave the core running even
            // though the reset RPC succeeded; verify and retry once so a debug
            // session always starts halted at the reset vector.
            uint32_t dhcsr = 0;
            if (ok && g_transport.state(dhcsr) && !(dhcsr & (1u << 17))) {
                trace("AG_RESET target still running dhcsr=0x%08lX retrying",
                      static_cast<unsigned long>(dhcsr));
                ok = g_transport.reset(true);
            }
            bool vector_restored = false;
            if (ok) vector_restored = restore_user_reset_vector(active_vector_base(), false);
            trace("AG_RESET result=%u prewarm=%u vector=%u", ok ? 0u : 1u,
                  prewarm_available ? 1u : 0u, vector_restored ? 1u : 0u);
            return ok ? kSuccess : kFailure;
        }
        if (item == AG_UNINIT) {
            bool prewarm_available = false;
            consume_debug_prewarm(prewarm_available);
            g_transport.detach();
            g_transport.close();
            g_flash_transport.close();
            {
                std::lock_guard<std::mutex> debug_lock(g_debug_connection_mutex);
                g_debug_endpoint_host.clear(); g_debug_endpoint_port = 0;
            }
            {
                std::lock_guard<std::mutex> flash_lock(g_flash_connection_mutex);
                g_flash_endpoint_host.clear(); g_flash_endpoint_port = 0;
            }
            return kSuccess;
        }
    }
    return kSuccess;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_MemAcc(U16 nCode, UC8 *pB, GADR *pA, UL32 nMany)
{
    const auto mem_started = std::chrono::steady_clock::now();
    if (verbose_rpc_trace())
        trace("AG_MemAcc code=0x%02X(%s) address=0x%08lX count=%lu buffer=%p",
              nCode, memory_code_name(nCode),
              static_cast<unsigned long>(pA ? pA->Adr : 0),
              static_cast<unsigned long>(nMany), pB);
    if (!pA || (!pB && nMany)) return kFailure;
    bool ok = false;
    switch (nCode) {
    case AG_READ: case AG_RDOPC:
        ok = g_transport.read_memory(pA->Adr, pB, nMany);
        break;
    case AG_WRITE: case AG_WROPC: case AG_F_WRITE:
        ok = g_transport.write_memory(pA->Adr, pB, nMany); break;
    case AG_F_VERIFY: {
        std::vector<uint8_t> actual(nMany);
        ok = g_transport.read_memory(pA->Adr, actual.data(), actual.size()) &&
             std::memcmp(actual.data(), pB, nMany) == 0;
        break;
    }
    default:
        ok = false;
    }
    if (!ok) pA->ErrAdr = pA->Adr;
    const auto mem_ms = std::chrono::duration_cast<std::chrono::milliseconds>(
        std::chrono::steady_clock::now() - mem_started).count();
    if (mem_ms >= 50)
        trace("DEBUG_SLOW mem code=0x%02X address=0x%08lX bytes=%lu elapsed_ms=%lld ok=%u",
              nCode, static_cast<unsigned long>(pA->Adr),
              static_cast<unsigned long>(nMany), static_cast<long long>(mem_ms), ok ? 1u : 0u);
    return ok ? kSuccess : kFailure;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_MemAtt(U16 nCode, UL32 nAttr, GADR *pA)
{
    if (nCode == AG_GETMEMATT) {
        U32 attributes = AG_ATR_READ | AG_ATR_WRITE | AG_ATR_EXEC | AG_ATR_THUMB;
        if (pA) {
            std::lock_guard<std::mutex> lock(g_break_mutex);
            auto found = g_memory_attributes.find(pA->Adr);
            if (found != g_memory_attributes.end()) attributes |= found->second;
        }
        return attributes;
    }
    if (nCode == AG_SETMEMATT && pA) {
        std::lock_guard<std::mutex> lock(g_break_mutex);
        g_memory_attributes[pA->Adr] = nAttr;
        if (nAttr & (AG_ATR_BREAK | AG_ATR_BPDIS))
            trace("BREAKPOINT attribute-set address=0x%08lX attr=0x%08lX",
                  static_cast<unsigned long>(pA->Adr),
                  static_cast<unsigned long>(nAttr));
        return kSuccess;
    }
    if (nCode == AG_MEMMAP) return kSuccess;
    return nAttr;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_RegAcc(U16 nCode, U32 nReg, GVAL *pV)
{
    const auto reg_started = std::chrono::steady_clock::now();
    if (!pV || nReg > 20) return kFailure;
    bool ok = false;
    if (nCode == AG_WRITE) {
        ok = g_transport.write_register(nReg, pV->u32);
    } else if (g_run_active.load()) {
        // DCRSR register reads are unpredictable while the core executes.
        std::lock_guard<std::mutex> lock(g_reg_snapshot_mutex);
        if (!g_halt_regs_valid) return kFailure;
        const auto found = g_halt_regs.find(nReg);
        if (found == g_halt_regs.end()) return kFailure;
        pV->u32 = found->second;
        ok = true;
    } else {
        std::unordered_map<unsigned, uint32_t> values;
        ok = g_transport.read_registers(1u << nReg, values);
        if (ok) {
            pV->u32 = values[nReg];
            if (nReg == 15 && g_current_pc && pV->u32)
                *g_current_pc = pV->u32 & ~1u;
        }
    }
    const auto reg_ms = std::chrono::duration_cast<std::chrono::milliseconds>(
        std::chrono::steady_clock::now() - reg_started).count();
    if (reg_ms >= 50)
        trace("DEBUG_SLOW reg code=0x%02X reg=%lu elapsed_ms=%lld ok=%u", nCode,
              static_cast<unsigned long>(nReg), static_cast<long long>(reg_ms), ok ? 1u : 0u);
    return ok ? kSuccess : kFailure;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_AllReg(U16 nCode, void *pR)
{
    if (!pR) return kFailure;
    auto *regs = static_cast<RgARM *>(pR);
    if (nCode == AG_WRITE) {
        std::unordered_map<unsigned, uint32_t> values;
        for (unsigned reg = 0; reg < 16; ++reg) values.emplace(reg, regs->cur[reg]);
        values.emplace(16, regs->cpsr);
        return g_transport.write_registers(values) ? kSuccess : kFailure;
    }
    std::unordered_map<unsigned, uint32_t> values;
    if (g_run_active.load()) {
        std::lock_guard<std::mutex> lock(g_reg_snapshot_mutex);
        if (!g_halt_regs_valid) return kFailure;
        values = g_halt_regs;
    } else if (!g_transport.read_registers(0x1FFFF, values)) {
        return kFailure;
    }
    for (unsigned reg = 0; reg < 16; ++reg) regs->cur[reg] = values[reg];
    regs->cpsr = values[16];
    if (g_current_pc && !g_run_active.load() && regs->cur[15])
        *g_current_pc = regs->cur[15] & ~1u;
    trace("AG_AllReg read pc=0x%08lX sp=0x%08lX xpsr=0x%08lX curpc=%p",
          static_cast<unsigned long>(regs->cur[15]),
          static_cast<unsigned long>(regs->cur[13]),
          static_cast<unsigned long>(regs->cpsr), g_current_pc);
    return kSuccess;
}

bool step_over_current_breakpoint()
{
    const uint32_t pc = g_last_halt_pc.load() & ~1u;
    if (!pc) return true;
    const auto found = g_memory_attributes.find(pc);
    const bool attribute_break = found != g_memory_attributes.end() &&
        (found->second & AG_ATR_BREAK) && !(found->second & AG_ATR_BPDIS);
    if (!attribute_break && !list_breakpoint_enabled(pc))
        return true;

    // FPB comparators are currently clear. Advance once before reinstalling
    // the breakpoint at the current PC, otherwise Cortex-M immediately halts
    // on the same instruction every time Run is pressed.
    trace("BREAKPOINT step-over pc=0x%08lX", static_cast<unsigned long>(pc));
    if (!step_safely(1000)) return false;
    g_last_halt_pc.store(0);
    return true;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_GoStep(U16 nCode, U32 nSteps, GADR *pA)
{
    trace("AG_GoStep code=0x%02X steps=%lu address=0x%08lX", nCode,
          static_cast<unsigned long>(nSteps),
          static_cast<unsigned long>(pA ? pA->Adr : 0));
    if (nCode == AG_STOPRUN) {
        g_stop_requested.store(true);
        return g_transport.halt(1000) ? kSuccess : kFailure;
    }
    g_stop_requested.store(false);
    if (nCode == AG_NSTEP) {
        for (U32 i = 0; i < nSteps; ++i) if (!step_safely(1000)) return kFailure;
        return kSuccess;
    }
    if (nCode == AG_GOTILADR) {
        if (!pA) return kFailure;
        {
            std::lock_guard<std::mutex> lock(g_break_mutex);
            clear_programmed_breakpoints();
            if (!step_over_current_breakpoint()) return kFailure;
            program_uvision_breakpoints();
            if (find_breakpoint_slot(pA->Adr) < 0 &&
                allocate_breakpoint_slot(pA->Adr) < 0) return kFailure;
        }
        // Short state requests release the socket between polls so the native
        // window update callback can read live RAM on its one-second cadence.
        g_run_active.store(true);
        const bool ok = g_transport.run() && wait_until_halted();
        g_run_active.store(false);
        {
            std::lock_guard<std::mutex> lock(g_break_mutex);
            clear_programmed_breakpoints();
        }
        return ok ? kSuccess : kFailure;
    }
    if (nCode == AG_GOFORBRK) {
        {
            std::lock_guard<std::mutex> lock(g_break_mutex);
            clear_programmed_breakpoints();
            if (!step_over_current_breakpoint()) return kFailure;
            program_uvision_breakpoints();
        }
        g_run_active.store(true);
        const bool ok = g_transport.run() && wait_until_halted();
        g_run_active.store(false);
        {
            std::lock_guard<std::mutex> lock(g_break_mutex);
            clear_programmed_breakpoints();
        }
        return ok ? kSuccess : kFailure;
    }
    return kFailure;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_BpInfo(U16 nCode, void *vp)
{
    // Address-specific notifications carry a GADR. The returned value is the
    // breakpoint attribute nibble, except AG_CANHANDLEBP which returns bool.
    auto *address = static_cast<GADR *>(vp);
    if ((nCode == AG_BPQUERY || nCode == AG_BPEXQUERY) && address) {
        std::lock_guard<std::mutex> lock(g_break_mutex);
        const auto found = g_memory_attributes.find(address->Adr);
        return found == g_memory_attributes.end()
            ? 0 : found->second & (AG_ATR_BREAK | AG_ATR_BPDIS);
    }

    std::lock_guard<std::mutex> lock(g_break_mutex);
    if (nCode == AG_CANHANDLEBP) {
        if (!address) return 0;
        const auto found = g_memory_attributes.find(address->Adr);
        const bool known = found != g_memory_attributes.end() &&
            (found->second & (AG_ATR_BREAK | AG_ATR_BPDIS));
        const bool installed = find_breakpoint_slot(address->Adr) >= 0;
        const bool free_slot = std::find(g_breakpoints.begin(), g_breakpoints.end(), 0u) !=
                               g_breakpoints.end();
        const U32 result = (known || installed || free_slot) ? 1u : 0u;
        trace("BREAKPOINT can-handle event=%llu address=0x%08lX running=%u result=%lu",
              static_cast<unsigned long long>(next_break_event()),
              static_cast<unsigned long>(address->Adr), g_run_active.load() ? 1u : 0u,
              static_cast<unsigned long>(result));
        return result;
    }

    if (nCode == AG_BPDISALL || nCode == AG_BPKILLALL) {
        unsigned changed = 0;
        AG_BP *bp = g_bp_head ? *g_bp_head : nullptr;
        for (unsigned visited = 0; bp && visited < 256; ++visited, bp = bp->next) {
            if (bp->type != 0 || !bp->Adr) continue;
            U32 &attributes = g_memory_attributes[bp->Adr];
            if (nCode == AG_BPDISALL)
                attributes = (attributes & ~AG_ATR_BREAK) | AG_ATR_BPDIS;
            else
                attributes &= ~(AG_ATR_BREAK | AG_ATR_BPDIS);
            ++changed;
        }
        for (auto &entry : g_memory_attributes) {
            if (nCode == AG_BPDISALL)
                entry.second = (entry.second & ~AG_ATR_BREAK) | AG_ATR_BPDIS;
            else
                entry.second &= ~(AG_ATR_BREAK | AG_ATR_BPDIS);
        }
        if (g_run_active.load()) clear_programmed_breakpoints();
        trace("AG_BpInfo notification event=%llu code=0x%02X all changed=%u running=%u",
              static_cast<unsigned long long>(next_break_event()), nCode, changed,
              g_run_active.load() ? 1u : 0u);
        return changed;
    }
    if (!address) return kSuccess;

    U32 &attributes = g_memory_attributes[address->Adr];
    const U32 previous = attributes;
    bool target_ok = true;
    switch (nCode) {
    case AG_BPSET:
    case AG_BPENABLE:
        attributes = (attributes & ~AG_ATR_BPDIS) | AG_ATR_BREAK;
        if (g_run_active.load()) target_ok = allocate_breakpoint_slot(address->Adr) >= 0;
        break;
    case AG_BPDISABLE:
        attributes = (attributes & ~AG_ATR_BREAK) | AG_ATR_BPDIS;
        if (g_run_active.load()) target_ok = remove_breakpoint(address->Adr);
        break;
    case AG_BPKILL:
        attributes &= ~(AG_ATR_BREAK | AG_ATR_BPDIS);
        if (g_run_active.load()) target_ok = remove_breakpoint(address->Adr);
        break;
    default:
        break;
    }
    if (!target_ok) attributes = previous;
    if (nCode == AG_BPSET || nCode == AG_BPENABLE || nCode == AG_BPDISABLE ||
        nCode == AG_BPKILL)
        trace("AG_BpInfo notification event=%llu code=0x%02X address=0x%08lX attr=0x%08lX running=%u target_ok=%u",
              static_cast<unsigned long long>(next_break_event()), nCode,
              static_cast<unsigned long>(address->Adr),
              static_cast<unsigned long>(attributes), g_run_active.load() ? 1u : 0u,
              target_ok ? 1u : 0u);
    return attributes & (AG_ATR_BREAK | AG_ATR_BPDIS);
}

extern "C" __declspec(dllexport) AG_BP *__cdecl AG_BreakFunc(U16 nCode, U16 n1, GADR *pA, AG_BP *pB)
{
    trace("AG_BreakFunc code=0x%02X n1=%u address=0x%08lX bp=%p enabled=%u type=%u",
          nCode, static_cast<unsigned>(n1),
          static_cast<unsigned long>(pA ? pA->Adr : (pB ? pB->Adr : 0)), pB,
          pB ? static_cast<unsigned>(pB->enabled) : 0u,
          pB ? static_cast<unsigned>(pB->type) : 0u);

    // Attribute-cache notifications are no-ops in native Cortex AGDI drivers.
    // In particular AG_BF_CLEARATTR with null parameters must not erase the
    // driver's breakpoint model.
    if (nCode == AG_BF_CLEARATTR || nCode == AG_BF_SETATTR ||
        nCode == AG_BF_QUERY || nCode == AG_BF_GETHEAD)
        return pB;

    if (pA && pB && nCode != AG_BF_ACCEPT) {
        std::lock_guard<std::mutex> lock(g_break_mutex);
        U32 &attributes = g_memory_attributes[pA->Adr];
        bool enable = false;
        bool change_target = false;
        if (nCode == AG_BF_UNLINK) {
            attributes &= ~(AG_ATR_BREAK | AG_ATR_BPDIS);
            change_target = true;
        } else if (nCode == AG_BF_LINK || nCode == AG_BF_CHANGE ||
                   nCode == AG_BF_TARGET) {
            if (pB->enabled)
                attributes = (attributes & ~AG_ATR_BPDIS) | AG_ATR_BREAK;
            else
                attributes = (attributes & ~AG_ATR_BREAK) | AG_ATR_BPDIS;
            enable = pB->enabled != 0;
            change_target = true;
        }
        if (change_target && g_run_active.load() && pB->type == 0) {
            const bool ok = enable ? allocate_breakpoint_slot(pA->Adr) >= 0
                                   : remove_breakpoint(pA->Adr);
            trace("AG_BreakFunc target-sync event=%llu code=0x%02X address=0x%08lX enable=%u running=1 ok=%u",
                  static_cast<unsigned long long>(next_break_event()), nCode,
                  static_cast<unsigned long>(pA->Adr), enable ? 1u : 0u, ok ? 1u : 0u);
        }
    }
    // Accept address and conditional code breakpoints. Data watchpoints are
    // not part of the current FPB-only transport.
    if (nCode == AG_BF_ACCEPT && pB && pB->type == 2) return nullptr;
    return pB;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_Serial(U16, U32, U32, void *) { return kSuccess; }
extern "C" __declspec(dllexport) U32 __cdecl AG_HistFunc(U32, I32, I32, void *) { return kFailure; }

// Modern Cortex AGDI drivers expose these optional extension entry points.
BOOL WINAPI DllMain(HINSTANCE, DWORD reason, LPVOID)
{
    if (reason == DLL_PROCESS_DETACH) {
        g_transport.close();
        g_flash_transport.close();
    }
    return TRUE;
}
