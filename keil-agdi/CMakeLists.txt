cmake_minimum_required(VERSION 3.20)
project(EspDapAgdi LANGUAGES CXX RC)

if(NOT WIN32)
  message(FATAL_ERROR "The Keil AGDI driver is a Windows DLL")
endif()

add_library(EspDapAgdi SHARED
  src/debug_rpc_transport.cpp
  src/flash_rpc_transport.cpp
  src/embedded_relay.cpp
  src/keil_project_flash.cpp
  src/driver_settings.cpp
  src/driver_settings.rc
  src/agdi_driver.cpp
  src/EspDapAgdi.def
)
target_include_directories(EspDapAgdi PRIVATE include)
target_compile_features(EspDapAgdi PRIVATE cxx_std_17)
target_compile_definitions(EspDapAgdi PRIVATE WIN32_LEAN_AND_MEAN NOMINMAX)
target_link_libraries(EspDapAgdi PRIVATE ws2_32 advapi32 comdlg32 comctl32 user32 gdi32)
set_target_properties(EspDapAgdi PROPERTIES OUTPUT_NAME "EspDapAgdi")

