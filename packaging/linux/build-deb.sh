#!/usr/bin/env bash
#
# build-deb.sh — build a GoProxy .deb package for Linux (amd64).
#
# Per ARCHITECTURE.md §10 (Linux: `.deb` + AppImage, autostart via
# `~/.config/autostart/goproxy.desktop`):
#   * builds the Go core (static-ish, stripped) with `go build -trimpath
#     -ldflags '-s -w'`
#   * builds the Flutter app with `flutter build linux --release`
#   * stages `goproxyd` next to the app executable in the release bundle
#     (the Flutter sidecar_manager.dart resolves the core binary next to the
#     executable first)
#   * packs the bundle + .desktop entry + icons into a .deb with `dpkg-deb`
#
# No root is required: everything is staged under the repo and `dpkg-deb`
# only creates an archive. Install with `sudo dpkg -i packaging/out/goproxy_*.deb`.
#
# Requires: go, flutter, cmake, ninja, dpkg-deb. Run from the repo root
# (or any directory; paths are resolved relative to this script).

set -euo pipefail

# Resolve repo root from the script location.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
CORE_DIR="$REPO_ROOT/core"
APP_DIR="$REPO_ROOT/app"
OUT_DIR="$SCRIPT_DIR/out"
STAGE_DIR="$SCRIPT_DIR/stage"

APP_NAME="goproxy_app"
PKG_NAME="goproxy"
ARCH="amd64"
VERSION="${GOPROXY_VERSION:-0.1.0}"
# Relocatable staging prefix for dpkg-deb (all paths under STAGE_DIR/$PKG_ROOT).
# Per the task: install to /usr/lib/goproxy/{goproxy_app,goproxyd} + the
# .desktop entry under /usr/share/applications.
PKG_ROOT="usr/lib/goproxy"
BUNDLE_SRC="$APP_DIR/build/linux/x64/release/bundle"

log() { printf '\033[1;34m[goproxy:deb]\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m[goproxy:deb]\033[0m %s\n' "$*" >&2; exit 1; }

# --- guards ---------------------------------------------------------------
for tool in go flutter cmake ninja dpkg-deb; do
  command -v "$tool" >/dev/null 2>&1 || die "required tool not found: $tool (add its bin dir to PATH)"
done

if [[ "$(go env GOOS 2>/dev/null || echo unknown)" != "linux" ]]; then
  die "build-deb.sh must run on Linux (got GOOS=$(go env GOOS 2>/dev/null || echo unknown))"
fi

# --- 1. build the Go core -------------------------------------------------
log "building core (goproxyd)..."
( cd "$CORE_DIR" && go build -trimpath -ldflags '-s -w' -o "$STAGE_DIR/goproxyd" ./cmd/goproxyd )

# --- 2. build the Flutter app (release) -----------------------------------
log "building Flutter app (linux release)..."
( cd "$APP_DIR" && flutter build linux --release )

# --- 3. stage the bundle + sidecar ---------------------------------------
log "staging bundle..."
rm -rf "$STAGE_DIR/$PKG_ROOT"
mkdir -p "$STAGE_DIR/$PKG_ROOT"
cp -a "$BUNDLE_SRC/." "$STAGE_DIR/$PKG_ROOT/"
# Sidecar next to the app executable (sidecar_manager.dart resolution #2).
install -m 0755 "$STAGE_DIR/goproxyd" "$STAGE_DIR/$PKG_ROOT/goproxyd"

# .desktop entry + icon.
mkdir -p "$STAGE_DIR/usr/share/applications" "$STAGE_DIR/usr/share/icons/hicolor/256x256/apps"
install -m 0644 "$SCRIPT_DIR/goproxy.desktop" \
  "$STAGE_DIR/usr/share/applications/goproxy.desktop"
if [[ -f "$SCRIPT_DIR/icon.png" ]]; then
  install -m 0644 "$SCRIPT_DIR/icon.png" \
    "$STAGE_DIR/usr/share/icons/hicolor/256x256/apps/goproxy.png"
fi

# --- 4. dpkg-deb ----------------------------------------------------------
log "building .deb..."
SIZE="$(du -sk "$STAGE_DIR" | awk '{print $1}')"
mkdir -p "$STAGE_DIR/DEBIAN"
cat > "$STAGE_DIR/DEBIAN/control" <<EOF
Package: $PKG_NAME
Version: $VERSION
Section: utils
Priority: optional
Architecture: $ARCH
Installed-Size: $SIZE
Depends: libgtk-3-0
Recommends: libayatana-appindicator3-1
Maintainer: GoProxy <noreply@example.invalid>
Description: OpenCode Go subscription proxy with system-tray desktop app
 Multi-account manager + smart routing proxy for OpenCode Go subscriptions.
 A Go daemon (goproxyd) proxies opencode traffic to opencode.ai/zen/go with
 automatic account failover on quota exhaustion; a Flutter tray app shows
 live quotas and configuration.
EOF

rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR"
dpkg-deb --build --root-owner-group "$STAGE_DIR" "$OUT_DIR/goproxy_${VERSION}_${ARCH}.deb"

log "done → $OUT_DIR/goproxy_${VERSION}_${ARCH}.deb"
log "install with: sudo dpkg -i $OUT_DIR/goproxy_${VERSION}_${ARCH}.deb"
log "install paths: /usr/lib/goproxy/goproxy_app, /usr/lib/goproxy/goproxyd, /usr/share/applications/goproxy.desktop"
