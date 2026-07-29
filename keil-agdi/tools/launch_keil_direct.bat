@echo off
setlocal
set "KEIL_ROOT=F:\Keil_v5"
set "ESP_IP=192.168.137.59"
set "PROJECT=%~1"
if not defined PROJECT set "PROJECT=G:\turangchuanganqi\tr_prj\MDK\tr_prj.uvprojx"

python "%~dp0prepare_flm_manifest.py" "%PROJECT%" --keil "%KEIL_ROOT%"
if errorlevel 1 (
  echo FLM manifest generation failed.
  pause
  exit /b 1
)

set "ESP_DAP_DEBUG_HOST=%ESP_IP%"
set "ESP_DAP_DEBUG_PORT=3244"
set "ESP_DAP_FLASH_HOST=%ESP_IP%"
set "ESP_DAP_FLASH_PORT=3245"
start "" "%KEIL_ROOT%\UV4\UV4.exe" "%PROJECT%"
endlocal