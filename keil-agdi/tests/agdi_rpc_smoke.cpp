#include "agdi_compat.h"

#include <algorithm>
#include <cstdio>
#include <vector>
#include <windows.h>

namespace {
using AgInitFn = U32 (__cdecl *)(U16, void *);
using AgMemAccFn = U32 (__cdecl *)(U16, UC8 *, GADR *, UL32);
using AgAllRegFn = U32 (__cdecl *)(U16, void *);
using AgGoStepFn = U32 (__cdecl *)(U16, U32, GADR *);
using AgBpInfoFn = U32 (__cdecl *)(U16, void *);

int fail(const char *stage) { std::fprintf(stderr, "FAIL: %s\n", stage); return 1; }
template <typename T> T load(HMODULE dll, const char *name)
{ return reinterpret_cast<T>(GetProcAddress(dll, name)); }
} // namespace

int main(int argc, char **argv)
{
    const char *path = argc > 1 ? argv[1] : "dist\\EspDapAgdi.dll";
    HMODULE dll = LoadLibraryA(path);
    if (!dll) return fail("load AGDI DLL");

    auto init = load<AgInitFn>(dll, "AG_Init");
    auto memory = load<AgMemAccFn>(dll, "AG_MemAcc");
    auto all_registers = load<AgAllRegFn>(dll, "AG_AllReg");
    auto go_step = load<AgGoStepFn>(dll, "AG_GoStep");
    auto breakpoint = load<AgBpInfoFn>(dll, "AG_BpInfo");
    if (!init || !memory || !all_registers || !go_step || !breakpoint)
        return fail("resolve classic AGDI exports");

    SUPP support{};
    if (init(AG_INITFEATURES, &support) != 0) return fail("connect through AG_Init");
    if (!support.MemAccR || !support.RegAccR || !support.ResetR)
        return fail("AGDI feature declaration");

    std::vector<UC8> expected(1500);
    for (size_t i = 0; i < expected.size(); ++i) expected[i] = static_cast<UC8>((i * 29) & 0xFF);
    GADR address{0x20000000, 0, static_cast<UL32>(expected.size()), 0};
    if (memory(AG_WRITE, expected.data(), &address, expected.size()) != 0)
        return fail("AG_MemAcc write");
    std::vector<UC8> actual(expected.size());
    if (memory(AG_READ, actual.data(), &address, actual.size()) != 0)
        return fail("AG_MemAcc read");
    if (actual != expected) {
        const auto mismatch = std::mismatch(actual.begin(), actual.end(), expected.begin());
        const size_t offset = static_cast<size_t>(mismatch.first - actual.begin());
        std::fprintf(stderr, "memory mismatch offset=%zu actual=0x%02X expected=0x%02X\n",
                     offset, actual[offset], expected[offset]);
        return fail("AG_MemAcc read/compare");
    }

    RgARM regs{};
    regs.cur[0] = 0xA5A5A5A5;
    regs.cur[13] = 0x20010000;
    regs.cur[15] = 0x08000100;
    regs.cpsr = 0x01000000;
    if (all_registers(AG_WRITE, &regs) != 0) return fail("AG_AllReg bulk write");
    if (go_step(AG_NSTEP, 1, nullptr) != 0) return fail("AG_GoStep single step");
    std::fill(std::begin(regs.cur), std::end(regs.cur), 0);
    regs.cpsr = 0;
    if (all_registers(AG_READ, &regs) != 0) return fail("AG_AllReg bulk read");
    if (regs.cur[0] != 0xA5A5A5A5 || regs.cur[15] != 0x08000102)
        return fail("register values after step");

    // uVision hands AG_BpInfo a GADR for address-specific notifications.
    GADR bp_address{0x08000110, 0, 0, 0};
    if (breakpoint(AG_BPSET, &bp_address) != 0) return fail("AG_BpInfo set");
    if (go_step(AG_GOFORBRK, 0, nullptr) != 0) return fail("AG_GoStep run to breakpoint");
    if (all_registers(AG_READ, &regs) != 0 || regs.cur[15] != 0x08000110)
        return fail("breakpoint PC");
    if (breakpoint(AG_BPKILL, &bp_address) != 0) return fail("AG_BpInfo clear");

    if (init(AG_EXECITEM | AG_RESET, nullptr) != 0) return fail("AGDI reset");
    if (init(AG_EXECITEM | AG_UNINIT, nullptr) != 0) return fail("AGDI disconnect");
    FreeLibrary(dll);
    std::puts("PASS: AGDI DLL -> TCP -> mock probe workflow");
    return 0;
}
