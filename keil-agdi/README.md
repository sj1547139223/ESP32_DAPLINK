# ESP-DAP Keil AGDI driver

This DLL maps Keil AGDI operations to the high-level RPC endpoint exposed by
`DAPLinkTool` on `127.0.0.1:3244`. Memory blocks, complete register sets and
run-control operations cross the WAN as single high-level requests.

## Build

Use an x86 Visual Studio developer prompt because current µVision is a 32-bit
process and loads 32-bit target driver DLLs.

```bat
cmake -S . -B build -A Win32
cmake --build build --config Release
```

This repository also provides `build-x86.bat`, which uses `clang-cl` and writes
the ready-to-install DLL to `dist\EspDapAgdi.dll`.

The result is `build\Release\EspDapAgdi.dll`.

## Install in µVision

1. Copy the DLL to `<Keil>\ARM\ESP-DAP\EspDapAgdi.dll`.
2. Add the next unused `TDRVn` entry under `[ARM]` in `<Keil>\TOOLS.INI`:

   ```ini
   TDRV9=ESP-DAP\EspDapAgdi.dll (ESP-DAP Network Debugger)
   ```

3. Start DAPLinkTool, connect/pair the ESP32 and verify that the log contains
   `Debug RPC ready: 127.0.0.1:3244`.
4. Select **ESP-DAP Network Debugger** in µVision's target Debug settings.

The driver implements memory, core registers, reset, halt, run, instruction
step and FPB execution breakpoints. Flash download should use the existing
DAPLinkTool after-build remote-flash command so the FLM runs beside the SWD
link rather than as many AGDI memory writes.

The ABI declarations in `agdi_compat.h` follow Keil Application Note 173. If a
particular MDK build ships a newer AGDI header, compare its packed structures
before deployment and replace this compatibility header if required.
