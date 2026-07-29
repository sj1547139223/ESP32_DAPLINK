@echo off
setlocal
cd /d "%~dp0"
if not exist build mkdir build
if not exist dist mkdir dist

where clang-cl >nul 2>nul
if errorlevel 1 (
  echo clang-cl was not found. Run this script from a Visual Studio x86 developer prompt.
  exit /b 1
)

set "RC_TOOL=rc"
where rc >nul 2>nul
if errorlevel 1 set "RC_TOOL=llvm-rc"
where %RC_TOOL% >nul 2>nul
if errorlevel 1 (
  echo rc.exe or llvm-rc.exe was not found.
  exit /b 1
)
%RC_TOOL% /fo build\driver_settings.res src\driver_settings.rc
if errorlevel 1 exit /b 1

clang-cl --target=i686-pc-windows-msvc /nologo /std:c++17 /EHsc /LD ^
  /Iinclude src\debug_rpc_transport.cpp src\flash_rpc_transport.cpp src\embedded_relay.cpp src\keil_project_flash.cpp src\driver_settings.cpp src\agdi_driver.cpp build\driver_settings.res ^
  /link /DEF:src\EspDapAgdi.def /OUT:dist\EspDapAgdi.dll /IMPLIB:build\EspDapAgdi.lib /MACHINE:X86 ws2_32.lib advapi32.lib comdlg32.lib comctl32.lib user32.lib gdi32.lib
if errorlevel 1 exit /b 1

clang-cl --target=i686-pc-windows-msvc /nologo /std:c++17 /EHsc ^
  tests\abi_smoke.cpp /Fe:build\agdi_abi_smoke.exe ^
  /link /MACHINE:X86
if errorlevel 1 exit /b 1

clang-cl --target=i686-pc-windows-msvc /nologo /std:c++17 /EHsc /Iinclude ^
  tests\agdi_rpc_smoke.cpp /Fe:build\agdi_rpc_smoke.exe ^
  /link /MACHINE:X86
if errorlevel 1 exit /b 1

clang-cl --target=i686-pc-windows-msvc /nologo /std:c++17 /EHsc /Iinclude ^
  src\flash_rpc_transport.cpp tests\flash_rpc_smoke.cpp /Fe:build\flash_rpc_smoke.exe ^
  /link /MACHINE:X86 ws2_32.lib advapi32.lib
if errorlevel 1 exit /b 1

clang-cl --target=i686-pc-windows-msvc /nologo /std:c++17 /EHsc /Iinclude ^
  src\flash_rpc_transport.cpp tests\flash_progress_smoke.cpp /Fe:build\flash_progress_smoke.exe ^
  /link /MACHINE:X86 ws2_32.lib advapi32.lib
if errorlevel 1 exit /b 1
build\flash_progress_smoke.exe
if errorlevel 1 exit /b 1

build\agdi_abi_smoke.exe dist\EspDapAgdi.dll
if errorlevel 1 exit /b 1
echo Built and verified: %CD%\dist\EspDapAgdi.dll
