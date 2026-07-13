#include "agdi_compat.h"
#include "debug_rpc_transport.h"

#include <array>
#include <atomic>
#include <cstring>
#include <mutex>
#include <unordered_map>
#include <windows.h>

namespace {

esp_dap::DebugRpcTransport g_transport;
pCBF g_callback = nullptr;
std::atomic<bool> g_stop_requested{false};
std::mutex g_break_mutex;
std::array<uint32_t, 6> g_breakpoints{}; // FPB slot zero is reserved for run-to-address.

constexpr U32 kSuccess = 0;
constexpr U32 kFailure = 1;
constexpr uint32_t kDhcsrHalted = 1u << 17;

bool ensure_connected()
{
    if (!g_transport.is_open() && !g_transport.open()) return false;
    uint32_t dpidr = 0;
    return g_transport.attach(dpidr);
}

bool wait_until_halted()
{
    while (!g_stop_requested.load()) {
        uint32_t state = 0;
        if (!g_transport.state(state)) return false;
        if (state & kDhcsrHalted) return true;
        Sleep(5);
    }
    return g_transport.halt(1000);
}

int find_breakpoint_slot(uint32_t address)
{
    for (size_t i = 0; i < g_breakpoints.size(); ++i)
        if (g_breakpoints[i] == address) return static_cast<int>(i + 1);
    return -1;
}

int allocate_breakpoint_slot(uint32_t address)
{
    int existing = find_breakpoint_slot(address);
    if (existing >= 0) return existing;
    for (size_t i = 0; i < g_breakpoints.size(); ++i) {
        if (!g_breakpoints[i]) {
            if (!g_transport.set_breakpoint(static_cast<uint8_t>(i + 1), address)) return -1;
            g_breakpoints[i] = address;
            return static_cast<int>(i + 1);
        }
    }
    return -1;
}

bool remove_breakpoint(uint32_t address)
{
    int slot = find_breakpoint_slot(address);
    if (slot < 0) return true;
    if (!g_transport.clear_breakpoint(static_cast<uint8_t>(slot))) return false;
    g_breakpoints[slot - 1] = 0;
    return true;
}

} // namespace

extern "C" __declspec(dllexport) int __cdecl DllUv3Cap(void *, unsigned long)
{
    return 1;
}

extern "C" __declspec(dllexport) int __cdecl EnumUvARM7(void *, unsigned long)
{
    return 1;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_Init(U16 nCode, void *vp)
{
    const U16 group = nCode & 0xFF00;
    const U16 item = nCode & 0x00FF;
    if (group == AG_INITFEATURES) {
        if (vp) {
            auto *support = static_cast<SUPP *>(vp);
            std::memset(support, 0, sizeof(*support));
            support->MemAccR = 1;
            support->RegAccR = 1;
            support->ResetR = 1;
            support->ExtBrk = 1;
        }
        return ensure_connected() ? kSuccess : kFailure;
    }
    if (group == AG_GETFEATURE) {
        switch (item) {
        case AG_F_MEMACCR: case AG_F_REGACCR: case AG_F_RESETR: return 1;
        case AG_F_TRACE: case AG_F_COVERAGE: case AG_F_PALYZE: case AG_F_MEMMAP: return 0;
        default: return 0;
        }
    }
    if (group == AG_INITITEM && item == AG_INITCALLBACK) {
        g_callback = reinterpret_cast<pCBF>(vp);
        return kSuccess;
    }
    if (group == AG_EXECITEM) {
        if (item == AG_RESET) return g_transport.reset(true) ? kSuccess : kFailure;
        if (item == AG_UNINIT) {
            g_transport.detach();
            g_transport.close();
            return kSuccess;
        }
    }
    return kSuccess;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_MemAcc(U16 nCode, UC8 *pB, GADR *pA, UL32 nMany)
{
    if (!pA || (!pB && nMany)) return kFailure;
    bool ok = false;
    switch (nCode) {
    case AG_READ: case AG_RDOPC:
        ok = g_transport.read_memory(pA->Adr, pB, nMany); break;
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
    return ok ? kSuccess : kFailure;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_MemAtt(U16 nCode, UL32 nAttr, GADR *)
{
    if (nCode == AG_GETMEMATT) return AG_ATR_READ | AG_ATR_WRITE | AG_ATR_EXEC | AG_ATR_THUMB;
    if (nCode == AG_MEMMAP || nCode == AG_SETMEMATT) return kSuccess;
    return nAttr;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_RegAcc(U16 nCode, U32 nReg, GVAL *pV)
{
    if (!pV || nReg > 20) return kFailure;
    if (nCode == AG_WRITE) return g_transport.write_register(nReg, pV->u32) ? kSuccess : kFailure;
    std::unordered_map<unsigned, uint32_t> values;
    if (!g_transport.read_registers(1u << nReg, values)) return kFailure;
    pV->u32 = values[nReg];
    return kSuccess;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_AllReg(U16 nCode, void *pR)
{
    if (!pR) return kFailure;
    auto *regs = static_cast<RgARM *>(pR);
    if (nCode == AG_WRITE) {
        for (unsigned reg = 0; reg < 16; ++reg)
            if (!g_transport.write_register(reg, regs->cur[reg])) return kFailure;
        return g_transport.write_register(16, regs->cpsr) ? kSuccess : kFailure;
    }
    std::unordered_map<unsigned, uint32_t> values;
    if (!g_transport.read_registers(0x1FFFF, values)) return kFailure;
    for (unsigned reg = 0; reg < 16; ++reg) regs->cur[reg] = values[reg];
    regs->cpsr = values[16];
    return kSuccess;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_GoStep(U16 nCode, U32 nSteps, GADR *pA)
{
    if (nCode == AG_STOPRUN) {
        g_stop_requested.store(true);
        return g_transport.halt(1000) ? kSuccess : kFailure;
    }
    g_stop_requested.store(false);
    if (nCode == AG_NSTEP) {
        for (U32 i = 0; i < nSteps; ++i) if (!g_transport.step(1000)) return kFailure;
        return kSuccess;
    }
    if (nCode == AG_GOTILADR) {
        if (!pA || !g_transport.set_breakpoint(0, pA->Adr)) return kFailure;
        const bool ok = g_transport.run() && wait_until_halted();
        g_transport.clear_breakpoint(0);
        return ok ? kSuccess : kFailure;
    }
    if (nCode == AG_GOFORBRK) {
        return (g_transport.run() && wait_until_halted()) ? kSuccess : kFailure;
    }
    return kFailure;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_BpInfo(U16 nCode, void *vp)
{
    auto *bp = static_cast<AG_BP *>(vp);
    if (!bp) return nCode == AG_BPQUERY ? 6 : kFailure;
    std::lock_guard<std::mutex> lock(g_break_mutex);
    if (nCode == AG_BPSET || nCode == AG_BPENABLE)
        return allocate_breakpoint_slot(bp->Adr) >= 0 ? kSuccess : kFailure;
    if (nCode == AG_BPDISABLE || nCode == AG_BPKILL)
        return remove_breakpoint(bp->Adr) ? kSuccess : kFailure;
    if (nCode == AG_BPQUERY) return 6;
    return kSuccess;
}

extern "C" __declspec(dllexport) AG_BP *__cdecl AG_BreakFunc(U16 nCode, U16, GADR *pA, AG_BP *pB)
{
    if (pA && pB) {
        pB->Adr = pA->Adr;
        AG_BpInfo(nCode, pB);
    }
    return pB;
}

extern "C" __declspec(dllexport) U32 __cdecl AG_Serial(U16, U32, U32, void *) { return kSuccess; }
extern "C" __declspec(dllexport) U32 __cdecl AG_HistFunc(U32, I32, I32, void *) { return kFailure; }

BOOL WINAPI DllMain(HINSTANCE, DWORD reason, LPVOID)
{
    if (reason == DLL_PROCESS_DETACH) g_transport.close();
    return TRUE;
}
