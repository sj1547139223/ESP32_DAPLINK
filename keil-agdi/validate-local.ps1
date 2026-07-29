param([string]$Python = "python")

$ErrorActionPreference = "Stop"
$RepoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $PSScriptRoot
try {
    & cmd /c build-x86.bat
    if ($LASTEXITCODE -ne 0) { throw "AGDI build/ABI check failed" }

    & $Python (Join-Path $PSScriptRoot "tools\validate_local.py")
    if ($LASTEXITCODE -ne 0) { throw "Local AGDI workflow failed" }
} finally {
    Pop-Location
}
