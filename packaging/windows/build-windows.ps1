# build-windows.ps1 — build a GoProxy Windows installer (NSIS) or at minimum
# the Flutter release bundle with the core sidecar next to the exe.
#
# Per ARCHITECTURE.md §10, Windows ships an MSIX or NSIS installer with a
# Win32 tray (tray_manager) and autostart via
# HKCU\Software\Microsoft\Windows\CurrentVersion\Run (launch_at_startup).
#
# What this script does:
#   1. `go build` the core -> goproxyd.exe
#   2. `flutter build windows --release` -> build/windows/x64/runner/Release/
#   3. Copies goproxyd.exe next to goproxy_app.exe (the Flutter
#      sidecar_manager.dart resolves the core next to the executable).
#   4. If `makensis` (NSIS) is on PATH, builds a simple installer with a
#      start-menu entry + optional HKCU Run autostart key. Otherwise it just
#      produces the runnable release folder and documents the NSIS step.
#
# ⚠️  This script is guarded: it refuses to run on non-Windows hosts. Run it
# on a Windows runner (`windows-latest` in .github/workflows/ci.yml) or a
# Windows dev machine.

$ErrorActionPreference = "Stop"

if ($env:OS -notmatch "Windows") {
    Write-Host "build-windows.ps1 must run on Windows (this host: $env:OS)." -ForegroundColor Red
    Write-Host "Run it on a Windows runner (windows-latest) or a Windows machine:" -ForegroundColor Red
    Write-Host "  .\packaging\windows\build-windows.ps1"
    exit 1
}

$ScriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$RepoRoot = Resolve-Path (Join-Path $ScriptDir "..\..")
$CoreDir = Join-Path $RepoRoot "core"
$AppDir = Join-Path $RepoRoot "app"
$OutDir = Join-Path $ScriptDir "out"
$ReleaseDir = Join-Path $AppDir "build\windows\x64\runner\Release"
# Package version: the VERSION file (the binary gets scripts/version.sh's string).
$Version = (Get-Content (Join-Path $RepoRoot "VERSION")).Trim()

function Log([string]$msg) { Write-Host "[goproxy:windows] $msg" }

# --- 1. core ---------------------------------------------------------------
Log "building core (goproxyd.exe)..."
Push-Location $CoreDir
try {
    $BinVersion = (& bash (Join-Path $RepoRoot "scripts/version.sh")).Trim()
    go build -trimpath -ldflags "-s -w -X main.Version=$BinVersion" -o (Join-Path $OutDir "goproxyd.exe") .\cmd\goproxyd
} finally { Pop-Location }

# --- 2. Flutter app --------------------------------------------------------
Log "building Flutter app (windows release)..."
Push-Location $AppDir
try {
    flutter build windows --release
} finally { Pop-Location }

# --- 3. embed sidecar ------------------------------------------------------
Log "embedding goproxyd.exe next to the app exe..."
New-Item -ItemType Directory -Force -Path $ReleaseDir | Out-Null
Copy-Item (Join-Path $OutDir "goproxyd.exe") (Join-Path $ReleaseDir "goproxyd.exe") -Force

# --- 4. NSIS installer (optional) ------------------------------------------
$MakeNsis = Get-Command makensis -ErrorAction SilentlyContinue
if ($MakeNsis) {
    Log "makensis found — building NSIS installer..."
    $NsisScript = Join-Path $ScriptDir "installer.nsi"
    if (Test-Path $NsisScript) {
        & $MakeNsis.Source "/DRELEASEDIR=$ReleaseDir" "/DAPP_VERSION=$Version" $NsisScript
    } else {
        Log "installer.nsi not found — skipping NSIS step."
    }
} else {
    Log "makensis not found — skipping installer."
    Log "To produce an installer: install NSIS (https://nsis.sourceforge.io) or"
    Log "use MSIX packaging (see ARCHITECTURE.md §10); the release folder at"
    Log "$ReleaseDir is already runnable."
}

Log "done → $ReleaseDir"
