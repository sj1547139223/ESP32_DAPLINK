#include <array>
#include <cstdio>
#include <windows.h>

namespace {

using DllUv3CapFn = int (__cdecl *)(unsigned long, void *);
using EnumUvARM7Fn = int (__cdecl *)(void *, unsigned long);

int fail(const char *message)
{
    std::fprintf(stderr, "FAIL: %s (win32=%lu)\n", message,
                 static_cast<unsigned long>(GetLastError()));
    return 1;
}

} // namespace

int main(int argc, char **argv)
{
    const char *path = argc > 1 ? argv[1] : "dist\\EspDapAgdi.dll";
    HMODULE dll = LoadLibraryA(path);
    if (!dll) return fail("LoadLibrary");

    constexpr std::array<const char *, 12> exports = {
        "AG_AllReg", "AG_BpInfo", "AG_BreakFunc", "AG_GoStep",
        "AG_HistFunc", "AG_Init", "AG_MemAcc", "AG_MemAtt",
        "AG_RegAcc", "AG_Serial", "DllUv3Cap", "EnumUvARM7",
    };
    for (const char *name : exports) {
        if (!GetProcAddress(dll, name)) {
            std::fprintf(stderr, "FAIL: missing export %s\n", name);
            FreeLibrary(dll);
            return 2;
        }
    }

    auto capability = reinterpret_cast<DllUv3CapFn>(GetProcAddress(dll, "DllUv3Cap"));
    auto enumerate = reinterpret_cast<EnumUvARM7Fn>(GetProcAddress(dll, "EnumUvARM7"));
    if (capability(2, nullptr) != 7 || capability(1, nullptr) != 1 ||
        capability(3, nullptr) != 0) {
        FreeLibrary(dll);
        return fail("DllUv3Cap handshake");
    }
    if (enumerate(nullptr, 2) != 7 || enumerate(nullptr, 1) != 0) {
        FreeLibrary(dll);
        return fail("EnumUvARM7 handshake");
    }

    FreeLibrary(dll);
    std::puts("PASS: x86 AGDI DLL exports and Cortex handshake");
    return 0;
}
