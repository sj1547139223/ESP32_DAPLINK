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

clang-cl --target=i686-pc-windows-msvc /nologo /std:c++17 /EHsc /LD ^
  /Iinclude src\debug_rpc_transport.cpp src\agdi_driver.cpp ^
  /link /DEF:src\EspDapAgdi.def /OUT:dist\EspDapAgdi.dll /MACHINE:X86 ws2_32.lib
if errorlevel 1 exit /b 1
echo Built: %CD%\dist\EspDapAgdi.dll
