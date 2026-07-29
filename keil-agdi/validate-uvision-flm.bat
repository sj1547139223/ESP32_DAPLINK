@echo off
setlocal
cd /d "%~dp0"
call build-x86.bat
if errorlevel 1 exit /b 1
if "%~1"=="" (
  python "%~dp0tools\validate_uvision_flm.py"
) else (
  python "%~dp0tools\validate_uvision_flm.py" --project "%~1"
)
exit /b %errorlevel%
