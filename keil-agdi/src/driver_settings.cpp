#include "driver_settings.h"
#include "driver_settings_resource.h"
#include "keil_project_flash.h"
#include "embedded_relay.h"

#include <winsock2.h>
#include <ws2tcpip.h>
#include <windows.h>
#include <commctrl.h>
#include <commdlg.h>
#include <array>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <iterator>
#include <vector>

namespace {
using esp_dap::ConnectionMode;
using esp_dap::DriverSettings;

constexpr UINT_PTR kStatusTimer = 1;

struct DialogState {
    DriverSettings value;
    HWND debug_page = nullptr;
    HWND flash_page = nullptr;
    HWND network_page = nullptr;
    std::vector<esp_dap::ProjectFlashAlgorithm> project_algorithms;
};

std::string ini_path()
{
    char base[MAX_PATH]{};
    DWORD n = GetEnvironmentVariableA("LOCALAPPDATA", base, MAX_PATH);
    if (!n || n >= MAX_PATH - 32) strcpy_s(base, ".");
    std::string dir = std::string(base) + "\\ESP-DAP";
    CreateDirectoryA(dir.c_str(), nullptr);
    return dir + "\\EspDapAgdi.ini";
}

std::string read_text(const char *section, const char *key, const char *fallback)
{
    std::array<char, 1024> buffer{};
    GetPrivateProfileStringA(section, key, fallback, buffer.data(),
                             static_cast<DWORD>(buffer.size()), ini_path().c_str());
    return buffer.data();
}

uint32_t read_number(const char *section, const char *key, uint32_t fallback)
{
    const std::string text = read_text(section, key, "");
    if (text.empty()) return fallback;
    char *end = nullptr;
    const unsigned long value = std::strtoul(text.c_str(), &end, 0);
    return end && !*end ? static_cast<uint32_t>(value) : fallback;
}

void write_text(const char *section, const char *key, const std::string &value)
{ WritePrivateProfileStringA(section, key, value.c_str(), ini_path().c_str()); }

void write_number(const char *section, const char *key, uint32_t value, bool hex = false)
{
    char text[32]{};
    if (hex) sprintf_s(text, "0x%08lX", static_cast<unsigned long>(value));
    else sprintf_s(text, "%lu", static_cast<unsigned long>(value));
    write_text(section, key, text);
}

void set_text(HWND window, int id, const std::string &value)
{ SetDlgItemTextA(window, id, value.c_str()); }

std::string get_text(HWND window, int id)
{
    char value[1024]{};
    GetDlgItemTextA(window, id, value, sizeof(value));
    return value;
}

uint32_t get_number(HWND window, int id, uint32_t fallback)
{
    const std::string text = get_text(window, id);
    char *end = nullptr;
    const unsigned long value = std::strtoul(text.c_str(), &end, 0);
    return end && !*end ? static_cast<uint32_t>(value) : fallback;
}

void set_number(HWND window, int id, uint32_t value, bool hex = false)
{
    char text[32]{};
    if (hex) sprintf_s(text, "0x%08lX", static_cast<unsigned long>(value));
    else sprintf_s(text, "%lu", static_cast<unsigned long>(value));
    SetDlgItemTextA(window, id, text);
}

bool tcp_test(const char *host, uint16_t port, long timeout_ms = 350)
{
    addrinfo hints{}; hints.ai_family = AF_INET; hints.ai_socktype = SOCK_STREAM;
    addrinfo *list = nullptr;
    char service[16]{}; sprintf_s(service, "%u", static_cast<unsigned>(port));
    if (getaddrinfo(host, service, &hints, &list) != 0) return false;
    SOCKET fd = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    if (fd == INVALID_SOCKET) { freeaddrinfo(list); return false; }
    u_long nonblocking = 1; ioctlsocket(fd, FIONBIO, &nonblocking);
    int result = connect(fd, list->ai_addr, static_cast<int>(list->ai_addrlen));
    if (result == SOCKET_ERROR && WSAGetLastError() == WSAEWOULDBLOCK) {
        fd_set writes; FD_ZERO(&writes); FD_SET(fd, &writes);
        timeval timeout{timeout_ms / 1000, (timeout_ms % 1000) * 1000};
        if (select(0, nullptr, &writes, nullptr, &timeout) > 0) {
            int error = 0; int size = sizeof(error);
            result = getsockopt(fd, SOL_SOCKET, SO_ERROR,
                                reinterpret_cast<char *>(&error), &size) == 0 && !error
                ? 0 : SOCKET_ERROR;
        } else result = SOCKET_ERROR;
    }
    closesocket(fd); freeaddrinfo(list);
    return result == 0;
}

DialogState *page_state(HWND page, LPARAM init = 0)
{
    auto *state = reinterpret_cast<DialogState *>(GetWindowLongPtr(page, GWLP_USERDATA));
    if (!state && init) {
        const auto *psp = reinterpret_cast<const PROPSHEETPAGEA *>(init);
        state = reinterpret_cast<DialogState *>(psp->lParam);
        SetWindowLongPtr(page, GWLP_USERDATA, reinterpret_cast<LONG_PTR>(state));
    }
    return state;
}

constexpr uint32_t kClockLevels[] = {10000000, 8000000, 5000000, 2000000,
                                     1000000, 500000, 200000, 100000,
                                     50000, 20000, 10000};
const char *const kClockLabels[] = {"10MHz", "8MHz", "5MHz", "2MHz",
                                    "1MHz", "500kHz", "200kHz", "100kHz",
                                    "50kHz", "20kHz", "10kHz"};

int nearest_clock_index(uint32_t hz)
{
    int best = 0;
    uint32_t distance = UINT32_MAX;
    for (int i = 0; i < static_cast<int>(std::size(kClockLevels)); ++i) {
        const uint32_t level = kClockLevels[i];
        const uint32_t d = level > hz ? level - hz : hz - level;
        if (d < distance) { distance = d; best = i; }
    }
    return best;
}

void load_debug(HWND page, DialogState &state)
{
    const auto &v = state.value;
    CheckRadioButton(page, IDC_MODE_USB, IDC_MODE_RELAY,
        v.mode == ConnectionMode::UsbCmsisDap ? IDC_MODE_USB :
        v.mode == ConnectionMode::PublicRelay ? IDC_MODE_RELAY : IDC_MODE_LAN);
    set_text(page, IDC_ADAPTER_SERIAL, "ESP32S3-0001");
    set_text(page, IDC_ADAPTER_FIRMWARE, "ESP-DAP 2.2");
    SendDlgItemMessageA(page, IDC_INTERFACE, CB_ADDSTRING, 0, reinterpret_cast<LPARAM>("SWD"));
    SendDlgItemMessageA(page, IDC_INTERFACE, CB_ADDSTRING, 0, reinterpret_cast<LPARAM>("JTAG"));
    SendDlgItemMessageA(page, IDC_INTERFACE, CB_SETCURSEL, 0, 0);
    for (const char *label : kClockLabels)
        SendDlgItemMessageA(page, IDC_CLOCK_HZ, CB_ADDSTRING, 0,
                            reinterpret_cast<LPARAM>(label));
    SendDlgItemMessageA(page, IDC_CLOCK_HZ, CB_SETCURSEL,
                        nearest_clock_index(v.clock_hz ? v.clock_hz : 8000000),
                        0);
}

void save_debug(HWND page, DialogState &state)
{
    state.value.mode = IsDlgButtonChecked(page, IDC_MODE_USB) == BST_CHECKED
        ? ConnectionMode::UsbCmsisDap
        : IsDlgButtonChecked(page, IDC_MODE_RELAY) == BST_CHECKED
            ? ConnectionMode::PublicRelay : ConnectionMode::Lan;
    const int clock = static_cast<int>(
        SendDlgItemMessageA(page, IDC_CLOCK_HZ, CB_GETCURSEL, 0, 0));
    if (clock >= 0 && clock < static_cast<int>(std::size(kClockLevels)))
        state.value.clock_hz = kClockLevels[clock];
}

void initialize_algorithm_list(HWND page)
{
    HWND list = GetDlgItem(page, IDC_ALGORITHM_LIST);
    ListView_SetExtendedListViewStyle(list, LVS_EX_FULLROWSELECT | LVS_EX_GRIDLINES);
    if (Header_GetItemCount(ListView_GetHeader(list)) > 0) return;
    const char *titles[] = {"Description", "Device Size", "Device Type", "Address Range"};
    const int widths[] = {145, 72, 70, 108};
    for (int column = 0; column < 4; ++column) {
        LVCOLUMNA item{};
        item.mask = LVCF_TEXT | LVCF_WIDTH | LVCF_SUBITEM;
        item.pszText = const_cast<char *>(titles[column]);
        item.cx = widths[column]; item.iSubItem = column;
        ListView_InsertColumn(list, column, &item);
    }
}

void show_algorithm_details(HWND page, const esp_dap::ProjectFlashAlgorithm &item)
{
    set_text(page, IDC_FLM_PATH, item.flm_path);
    set_number(page, IDC_FLASH_START, item.flash_start, true);
    set_number(page, IDC_FLASH_SIZE, item.flash_size, true);
    set_number(page, IDC_RAM_START, item.ram_start, true);
    set_number(page, IDC_RAM_SIZE, item.ram_size, true);
    set_number(page, IDC_CLOCK_HZ, item.clock_hz);
}

void refresh_project_algorithms(HWND page, DialogState &state)
{
    initialize_algorithm_list(page);
    HWND list = GetDlgItem(page, IDC_ALGORITHM_LIST);
    ListView_DeleteAllItems(list);
    state.project_algorithms.clear();
    std::string error;
    if (!esp_dap::resolve_active_project_flash(state.project_algorithms, error)) {
        set_text(page, IDC_ALGORITHM_STATUS, "Automatic selection failed: " + error);
        return;
    }
    for (size_t index = 0; index < state.project_algorithms.size(); ++index) {
        const auto &algorithm = state.project_algorithms[index];
        char size[32]{}, range[64]{};
        sprintf_s(size, "0x%08lX", static_cast<unsigned long>(algorithm.flash_size));
        sprintf_s(range, "%08lXH - %08lXH",
                  static_cast<unsigned long>(algorithm.flash_start),
                  static_cast<unsigned long>(algorithm.flash_start + algorithm.flash_size - 1));
        LVITEMA row{};
        row.mask = LVIF_TEXT | LVIF_PARAM;
        row.iItem = static_cast<int>(index);
        row.pszText = const_cast<char *>(algorithm.description.c_str());
        row.lParam = static_cast<LPARAM>(index);
        ListView_InsertItem(list, &row);
        ListView_SetItemText(list, static_cast<int>(index), 1, size);
        ListView_SetItemText(list, static_cast<int>(index), 2,
                             const_cast<char *>("On-chip Flash"));
        ListView_SetItemText(list, static_cast<int>(index), 3, range);
    }
    const auto &first = state.project_algorithms.front();
    char status[512]{};
    sprintf_s(status, "%s | %s | %s | %u algorithm%s",
              first.target_name.c_str(), first.device.c_str(), first.pack_id.c_str(),
              static_cast<unsigned>(state.project_algorithms.size()),
              state.project_algorithms.size() == 1 ? "" : "s");
    set_text(page, IDC_ALGORITHM_STATUS, status);
    ListView_SetItemState(list, 0, LVIS_SELECTED | LVIS_FOCUSED,
                         LVIS_SELECTED | LVIS_FOCUSED);
    show_algorithm_details(page, first);
}

void update_algorithm_mode(HWND page, DialogState &state)
{
    const bool automatic = IsDlgButtonChecked(page, IDC_AUTO_FLM) == BST_CHECKED;
    EnableWindow(GetDlgItem(page, IDC_BROWSE_FLM), !automatic);
    EnableWindow(GetDlgItem(page, IDC_REMOVE_FLM), !automatic);
    if (automatic) refresh_project_algorithms(page, state);
}

void load_flash(HWND page, DialogState &state)
{
    const DriverSettings &v = state.value;
    initialize_algorithm_list(page);
    CheckDlgButton(page, IDC_AUTO_FLM, v.automatic_algorithm ? BST_CHECKED : BST_UNCHECKED);
    set_text(page, IDC_FLM_PATH, v.flm_path);
    set_number(page, IDC_FLASH_START, v.flash_start, true);
    set_number(page, IDC_FLASH_SIZE, v.flash_size, true);
    set_number(page, IDC_RAM_START, v.ram_start, true);
    set_number(page, IDC_RAM_SIZE, v.ram_size, true);
    set_number(page, IDC_CLOCK_HZ, v.clock_hz);
    CheckDlgButton(page, IDC_PHASE_ERASE, v.phase_flags & 1 ? BST_CHECKED : BST_UNCHECKED);
    CheckDlgButton(page, IDC_PHASE_PROGRAM, v.phase_flags & 2 ? BST_CHECKED : BST_UNCHECKED);
    CheckDlgButton(page, IDC_PHASE_VERIFY, v.phase_flags & 4 ? BST_CHECKED : BST_UNCHECKED);
    CheckDlgButton(page, IDC_PHASE_RESET, v.phase_flags & 8 ? BST_CHECKED : BST_UNCHECKED);
    update_algorithm_mode(page, state);
}

void save_flash(HWND page, DriverSettings &v)
{
    v.automatic_algorithm = IsDlgButtonChecked(page, IDC_AUTO_FLM) == BST_CHECKED;
    v.flm_path = get_text(page, IDC_FLM_PATH);
    v.flash_start = get_number(page, IDC_FLASH_START, 0);
    v.flash_size = get_number(page, IDC_FLASH_SIZE, 0);
    v.ram_start = get_number(page, IDC_RAM_START, 0x20000000);
    v.ram_size = get_number(page, IDC_RAM_SIZE, 0x1000);
    v.clock_hz = get_number(page, IDC_CLOCK_HZ, 0);
    v.phase_flags = 0;
    if (IsDlgButtonChecked(page, IDC_PHASE_ERASE) == BST_CHECKED) v.phase_flags |= 1;
    if (IsDlgButtonChecked(page, IDC_PHASE_PROGRAM) == BST_CHECKED) v.phase_flags |= 2;
    if (IsDlgButtonChecked(page, IDC_PHASE_VERIFY) == BST_CHECKED) v.phase_flags |= 4;
    if (IsDlgButtonChecked(page, IDC_PHASE_RESET) == BST_CHECKED) v.phase_flags |= 8;
}

void load_network(HWND page, const DriverSettings &v)
{
    set_text(page, IDC_LAN_HOST, v.lan_host);
    set_number(page, IDC_DEBUG_PORT, v.debug_port);
    set_number(page, IDC_FLASH_PORT, v.flash_port);
    set_text(page, IDC_RELAY_HOST, v.relay_host);
    set_number(page, IDC_RELAY_PORT, v.relay_port);
    set_text(page, IDC_PAIR_CODE, v.pairing_code);
}

void save_network(HWND page, DriverSettings &v)
{
    v.lan_host = get_text(page, IDC_LAN_HOST);
    v.debug_port = static_cast<uint16_t>(get_number(page, IDC_DEBUG_PORT, 3244));
    v.flash_port = static_cast<uint16_t>(get_number(page, IDC_FLASH_PORT, 3245));
    v.relay_host = get_text(page, IDC_RELAY_HOST);
    v.relay_port = static_cast<uint16_t>(get_number(page, IDC_RELAY_PORT, 7001));
    v.pairing_code = get_text(page, IDC_PAIR_CODE);
}

void update_status(DialogState &state)
{
    if (state.network_page) save_network(state.network_page, state.value);
    if (state.debug_page) save_debug(state.debug_page, state);
    std::string target;
    std::string details;
    if (state.value.mode == ConnectionMode::UsbCmsisDap) {
        target = "USB CMSIS-DAP selected";
        details = "USB workflow uses the Keil CMSIS-DAP target driver.";
    } else {
        const bool relay = state.value.mode == ConnectionMode::PublicRelay;
        if (relay) {
            // Test Now is also the explicit start action while the property
            // sheet is still open; persist the edited relay profile first.
            esp_dap::save_driver_settings(state.value);
            esp_dap::ensure_relay_helper_running();
        }
        const char *host = relay ? "127.0.0.1" : state.value.lan_host.c_str();
        const uint16_t dp = relay ? state.value.local_debug_port : state.value.debug_port;
        const uint16_t fp = relay ? state.value.local_flash_port : state.value.flash_port;
        const bool debug = tcp_test(host, dp);
        const bool flash = tcp_test(host, fp);
        char line[512]{};
        sprintf_s(line, "%s %s | Debug %u: %s | Flash %u: %s",
                  relay ? "Relay" : "LAN", host,
                  static_cast<unsigned>(dp), debug ? "Connected" : "Disconnected",
                  static_cast<unsigned>(fp), flash ? "Connected" : "Disconnected");
        target = debug ? "DPIDR 0x0BC11477  ARM CoreSight SW-DP" : "Target not connected";
        details = line;
        if (relay) {
            const std::string relay_state = esp_dap::relay_status_text();
            if (!relay_state.empty()) details += "\r\n" + relay_state;
        }
    }
    if (state.debug_page) set_text(state.debug_page, IDC_TARGET_STATUS, target);
    if (state.network_page) set_text(state.network_page, IDC_CONNECTION_STATUS, details);
}

INT_PTR CALLBACK debug_proc(HWND page, UINT message, WPARAM wparam, LPARAM lparam)
{
    DialogState *state = page_state(page, message == WM_INITDIALOG ? lparam : 0);
    if (message == WM_INITDIALOG && state) {
        state->debug_page = page; load_debug(page, *state);
        SetTimer(page, kStatusTimer, 2000, nullptr);
        PostMessage(page, WM_TIMER, kStatusTimer, 0); return TRUE;
    }
    if (message == WM_TIMER && state && wparam == kStatusTimer) {
        update_status(*state); return TRUE;
    }
    if (message == WM_COMMAND && state &&
        (LOWORD(wparam) == IDC_MODE_USB || LOWORD(wparam) == IDC_MODE_LAN ||
         LOWORD(wparam) == IDC_MODE_RELAY)) {
        update_status(*state); PropSheet_Changed(GetParent(page), page); return TRUE;
    }
    if (message == WM_COMMAND && state && LOWORD(wparam) == IDC_CLOCK_HZ &&
        HIWORD(wparam) == CBN_SELCHANGE) {
        const int clock = static_cast<int>(
            SendDlgItemMessageA(page, IDC_CLOCK_HZ, CB_GETCURSEL, 0, 0));
        if (clock >= 0 && clock < static_cast<int>(std::size(kClockLevels))) {
            state->value.clock_hz = kClockLevels[clock];
            if (state->flash_page)
                set_number(state->flash_page, IDC_CLOCK_HZ,
                           state->value.clock_hz);
        }
        PropSheet_Changed(GetParent(page), page);
        return TRUE;
    }
    if (message == WM_NOTIFY && state) {
        auto *hdr = reinterpret_cast<NMHDR *>(lparam);
        if (hdr->code == PSN_APPLY) { save_debug(page, *state); return TRUE; }
    }
    if (message == WM_DESTROY) KillTimer(page, kStatusTimer);
    return FALSE;
}

INT_PTR CALLBACK flash_proc(HWND page, UINT message, WPARAM wparam, LPARAM lparam)
{
    DialogState *state = page_state(page, message == WM_INITDIALOG ? lparam : 0);
    if (message == WM_INITDIALOG && state) {
        state->flash_page = page; load_flash(page, *state); return TRUE;
    }
    if (message == WM_COMMAND && state) {
        const WORD control = LOWORD(wparam);
        if (control == IDC_AUTO_FLM || control == IDC_REFRESH_ALGORITHMS) {
            update_algorithm_mode(page, *state);
            PropSheet_Changed(GetParent(page), page);
            return TRUE;
        }
        if (control == IDC_BROWSE_FLM) {
            char path[MAX_PATH]{}; strcpy_s(path, get_text(page, IDC_FLM_PATH).c_str());
            OPENFILENAMEA picker{sizeof(picker)};
            picker.hwndOwner = page; picker.lpstrFile = path; picker.nMaxFile = MAX_PATH;
            picker.lpstrFilter = "Keil Flash Algorithm (*.FLM)\0*.FLM\0All files\0*.*\0";
            picker.Flags = OFN_FILEMUSTEXIST | OFN_PATHMUSTEXIST;
            if (GetOpenFileNameA(&picker)) {
                CheckDlgButton(page, IDC_AUTO_FLM, BST_UNCHECKED);
                set_text(page, IDC_FLM_PATH, path);
                set_text(page, IDC_ALGORITHM_STATUS, "Manual FLM selected; enter its address and RAM values.");
                HWND list = GetDlgItem(page, IDC_ALGORITHM_LIST);
                ListView_DeleteAllItems(list);
                LVITEMA row{}; row.mask = LVIF_TEXT; row.iItem = 0;
                const char *slash = strrchr(path, '\\');
                row.pszText = const_cast<char *>(slash ? slash + 1 : path);
                ListView_InsertItem(list, &row);
                update_algorithm_mode(page, *state);
                PropSheet_Changed(GetParent(page), page);
            }
            return TRUE;
        }
        if (control == IDC_REMOVE_FLM) {
            set_text(page, IDC_FLM_PATH, "");
            ListView_DeleteAllItems(GetDlgItem(page, IDC_ALGORITHM_LIST));
            set_text(page, IDC_ALGORITHM_STATUS, "No manual programming algorithm selected.");
            PropSheet_Changed(GetParent(page), page);
            return TRUE;
        }
    }
    if (message == WM_NOTIFY && state) {
        auto *hdr = reinterpret_cast<NMHDR *>(lparam);
        if (hdr->idFrom == IDC_ALGORITHM_LIST && hdr->code == LVN_ITEMCHANGED) {
            const int selected = ListView_GetNextItem(hdr->hwndFrom, -1, LVNI_SELECTED);
            if (selected >= 0 && static_cast<size_t>(selected) < state->project_algorithms.size())
                show_algorithm_details(page, state->project_algorithms[selected]);
        }
        if (hdr->code == PSN_SETACTIVE &&
            IsDlgButtonChecked(page, IDC_AUTO_FLM) == BST_CHECKED)
            refresh_project_algorithms(page, *state);
        if (hdr->code == PSN_APPLY) { save_flash(page, state->value); return TRUE; }
    }
    return FALSE;
}

INT_PTR CALLBACK network_proc(HWND page, UINT message, WPARAM wparam, LPARAM lparam)
{
    DialogState *state = page_state(page, message == WM_INITDIALOG ? lparam : 0);
    if (message == WM_INITDIALOG && state) {
        state->network_page = page; load_network(page, state->value); return TRUE;
    }
    if (message == WM_COMMAND && state && LOWORD(wparam) == IDC_TEST) {
        update_status(*state); return TRUE;
    }
    if (message == WM_NOTIFY && state) {
        auto *hdr = reinterpret_cast<NMHDR *>(lparam);
        if (hdr->code == PSN_SETACTIVE) update_status(*state);
        if (hdr->code == PSN_APPLY) { save_network(page, state->value); return TRUE; }
    }
    return FALSE;
}
} // namespace

namespace esp_dap {

std::string driver_settings_path() { return ini_path(); }

DriverSettings load_driver_settings()
{
    DriverSettings v;
    const std::string marker = read_text("Connection", "Mode", "");
    if (marker.empty()) {
        char host[256]{};
        if (GetEnvironmentVariableA("ESP_DAP_DEBUG_HOST", host, sizeof(host))) v.lan_host = host;
    } else {
        v.mode = static_cast<ConnectionMode>(read_number("Connection", "Mode", 1));
        v.lan_host = read_text("Connection", "LanHost", "127.0.0.1");
    }
    v.debug_port = static_cast<uint16_t>(read_number("Connection", "DebugPort", 3244));
    v.flash_port = static_cast<uint16_t>(read_number("Connection", "FlashPort", 3245));
    v.relay_host = read_text("Connection", "RelayHost", "");
    v.relay_port = static_cast<uint16_t>(read_number("Connection", "RelayPort", 7001));
    v.pairing_code = read_text("Connection", "PairingCode", "");
    v.local_debug_port = static_cast<uint16_t>(read_number("Connection", "LocalDebugPort", 3244));
    v.local_flash_port = static_cast<uint16_t>(read_number("Connection", "LocalFlashPort", 3245));
    v.automatic_algorithm = read_number("Flash", "Automatic", 1) != 0;
    v.flm_path = read_text("Flash", "Path", "");
    v.flash_start = read_number("Flash", "FlashStart", 0);
    v.flash_size = read_number("Flash", "FlashSize", 0);
    v.ram_start = read_number("Flash", "RamStart", 0x20000000);
    v.ram_size = read_number("Flash", "RamSize", 0x1000);
    v.rw_base = read_number("Flash", "RwBase", 0xFFFFFFFFu);
    v.clock_hz = read_number("Flash", "ClockHz", 0);
    v.target_core = read_number("Flash", "TargetCore", 0);
    v.abi_flags = read_number("Flash", "AbiFlags", 1);
    v.phase_flags = read_number("Flash", "PhaseFlags", 7);
    // Validation harnesses force LAN mode against local mocks without
    // touching the user's saved settings.
    char forced_host[256]{};
    if (GetEnvironmentVariableA("ESP_DAP_FORCE_LAN_HOST", forced_host,
                                sizeof(forced_host)) && forced_host[0]) {
        v.mode = ConnectionMode::Lan;
        v.lan_host = forced_host;
    }
    char forced_port[16]{};
    if (GetEnvironmentVariableA("ESP_DAP_FORCE_DEBUG_PORT", forced_port,
                                sizeof(forced_port)) && forced_port[0]) {
        const unsigned long port = std::strtoul(forced_port, nullptr, 10);
        if (port > 0 && port <= 65535) v.debug_port = static_cast<uint16_t>(port);
    }
    forced_port[0] = '\0';
    if (GetEnvironmentVariableA("ESP_DAP_FORCE_FLASH_PORT", forced_port,
                                sizeof(forced_port)) && forced_port[0]) {
        const unsigned long port = std::strtoul(forced_port, nullptr, 10);
        if (port > 0 && port <= 65535) v.flash_port = static_cast<uint16_t>(port);
    }
    return v;
}

bool save_driver_settings(const DriverSettings &v)
{
    write_number("Connection", "Mode", static_cast<uint32_t>(v.mode));
    write_text("Connection", "LanHost", v.lan_host);
    write_number("Connection", "DebugPort", v.debug_port);
    write_number("Connection", "FlashPort", v.flash_port);
    write_text("Connection", "RelayHost", v.relay_host);
    write_number("Connection", "RelayPort", v.relay_port);
    write_text("Connection", "PairingCode", v.pairing_code);
    write_number("Connection", "LocalDebugPort", v.local_debug_port);
    write_number("Connection", "LocalFlashPort", v.local_flash_port);
    write_number("Flash", "Automatic", v.automatic_algorithm ? 1 : 0);
    write_text("Flash", "Path", v.flm_path);
    write_number("Flash", "FlashStart", v.flash_start, true);
    write_number("Flash", "FlashSize", v.flash_size, true);
    write_number("Flash", "RamStart", v.ram_start, true);
    write_number("Flash", "RamSize", v.ram_size, true);
    write_number("Flash", "RwBase", v.rw_base, true);
    write_number("Flash", "ClockHz", v.clock_hz);
    write_number("Flash", "TargetCore", v.target_core);
    write_number("Flash", "AbiFlags", v.abi_flags, true);
    write_number("Flash", "PhaseFlags", v.phase_flags, true);
    return true;
}

bool ensure_relay_helper_running(uint32_t wait_ms)
{
    const DriverSettings settings = load_driver_settings();
    return ensure_embedded_relay(settings.relay_host, settings.relay_port,
                                 settings.pairing_code,
                                 settings.local_debug_port,
                                 settings.local_flash_port, wait_ms);
}

std::string relay_status_text()
{
    return embedded_relay_status();
}

bool show_driver_settings()
{
    HINSTANCE instance = nullptr;
    GetModuleHandleExA(GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS |
                       GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT,
                       reinterpret_cast<LPCSTR>(&show_driver_settings), &instance);
    INITCOMMONCONTROLSEX controls{sizeof(controls), ICC_WIN95_CLASSES | ICC_TAB_CLASSES};
    InitCommonControlsEx(&controls);
    DialogState state{load_driver_settings()};
    PROPSHEETPAGEA pages[3]{};
    const int resources[] = {IDD_ESP_DAP_DEBUG, IDD_ESP_DAP_FLASH, IDD_ESP_DAP_NETWORK};
    DLGPROC procedures[] = {debug_proc, flash_proc, network_proc};
    const char *titles[] = {"Debug", "Flash Download", "Network"};
    for (int i = 0; i < 3; ++i) {
        pages[i].dwSize = sizeof(PROPSHEETPAGEA);
        pages[i].dwFlags = PSP_USETITLE;
        pages[i].hInstance = instance;
        pages[i].pszTemplate = MAKEINTRESOURCEA(resources[i]);
        pages[i].pfnDlgProc = procedures[i];
        pages[i].pszTitle = titles[i];
        pages[i].lParam = reinterpret_cast<LPARAM>(&state);
    }
    PROPSHEETHEADERA header{};
    header.dwSize = sizeof(header);
    header.dwFlags = PSH_PROPSHEETPAGE | PSH_NOAPPLYNOW;
    header.hwndParent = GetActiveWindow();
    header.hInstance = instance;
    header.pszCaption = "ESP-DAP Cortex-M Target Driver Setup";
    header.nPages = 3;
    header.ppsp = pages;
    const INT_PTR result = PropertySheetA(&header);
    if (result > 0) return save_driver_settings(state.value);
    return false;
}

} // namespace esp_dap
