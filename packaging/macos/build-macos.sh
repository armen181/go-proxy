#!/usr/bin/env bash
#
# build-macos.sh — build a GoProxy macOS .app + DMG.
#
# Per ARCHITECTURE.md §10, macOS ships a `.app` in a DMG, ad-hoc signed
# (notarization optional later), with a tray via NSStatusItem and autostart
# via Login Items.
#
# ⚠️  This script CANNOT run on Linux — it documents the macOS build steps
# and is a guard so the build fails with a clear message when invoked from
# a non-macOS host. Run it in CI on `macos-latest` or on a Mac.
#
# Steps performed (macOS only):
#   1. `go build` the core → `goproxyd` (darwin/arm64 or amd64 per host).
#   2. `flutter build macos --release` → `build/macos/Build/Products/Release/goproxy_app.app`.
#   3. Copy `goproxyd` next to the app executable inside the bundle
#      (`Contents/MacOS/goproxy_app.app/Contents/MacOS/goproxyd`) — the
#      Flutter sidecar_manager.dart resolves the core next to the executable.
#   4. Ad-hoc codesign: `codesign --force --deep -s - <app>`.
#   5. `hdiutil create` a DMG (optional compression + hide background).
#
# Requirements (macOS): Xcode command line tools, Flutter ≥3.24, Go ≥1.22,
# hdiutil, codesign.

set -euo pipefail

if [[ "$(uname -s)" != "Darwin" ]]; then
  cat >&2 <<'EOF'
[goproxy:macos] build-macos.sh must run on macOS (Darwin).
This machine cannot produce .app/DMG artifacts. Run this script in GitHub
Actions on `macos-latest` (see .github/workflows/ci.yml) or on a Mac:

    flutter build macos --release        # in app/
    go build -o goproxyd ./cmd/goproxyd  # in core/
    # then follow the steps below for codesign + DMG.
EOF
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
CORE_DIR="$REPO_ROOT/core"
APP_DIR="$REPO_ROOT/app"
OUT_DIR="$SCRIPT_DIR/out"
APP_NAME="goproxy_app"
APP_BUNDLE="$APP_DIR/build/macos/Build/Products/Release/$APP_NAME.app"
DMG_NAME="GoProxy.dmg"

log() { printf '[goproxy:macos] %s\n' "$*"; }
die() { printf '[goproxy:macos] %s\n' "$*" >&2; exit 1; }

for tool in go flutter codesign hdiutil; do
  command -v "$tool" >/dev/null 2>&1 || die "required tool not found: $tool"
done

log "building core (goproxyd)..."
BIN_VERSION="$("$REPO_ROOT/scripts/version.sh")"
( cd "$CORE_DIR" && go build -trimpath -ldflags "-s -w -X main.Version=$BIN_VERSION" -o "$OUT_DIR/goproxyd" ./cmd/goproxyd )

log "building Flutter app (macos release)..."
( cd "$APP_DIR" && flutter build macos --release )

log "embedding sidecar in the app bundle..."
mkdir -p "$APP_BUNDLE/Contents/MacOS"
install -m 0755 "$OUT_DIR/goproxyd" "$APP_BUNDLE/Contents/MacOS/goproxyd"

log "ad-hoc codesigning the app bundle..."
codesign --force --deep -s - "$APP_BUNDLE"

log "creating DMG..."
mkdir -p "$OUT_DIR"
hdiutil create -volname GoProxy -srcfolder "$APP_BUNDLE" \
  -ov -format UDZO "$OUT_DIR/$DMG_NAME"

log "done → $OUT_DIR/$DMG_NAME"
log "note: ad-hoc signed (not notarized); gatekeeper will warn on first launch."
log "      For distribution, replace '-s -' with your Developer ID cert and"
log "      run notarytool submit (see Apple docs)."
