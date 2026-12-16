#!/usr/bin/env bash
#
# build-deb.sh — build a GoProxy .deb package for Linux (amd64).
#
# Per ARCHITECTURE.md §10 (Linux: `.deb` + AppImage, autostart via
# `~/.config/autostart/goproxy.desktop`):
#   * builds the Go core (stripped) with `go build -trimpath -ldflags '-s -w'`
#   * the daemon already embeds the web UI (core/internal/web via go:embed)
#   * packs the daemon + .desktop entry + icon + management script into a .deb
#
# No root is required: everything is staged under the repo and `dpkg-deb`
# only creates an archive. Install with `sudo dpkg -i packaging/out/goproxy_*.deb`.
#
# Requires: go, dpkg-deb (or ar+tar fallback). Run from the repo root
# (or any directory; paths are resolved relative to this script).

set -euo pipefail

# Resolve repo root from the script location.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
CORE_DIR="$REPO_ROOT/core"
OUT_DIR="$SCRIPT_DIR/out"
STAGE_DIR="$SCRIPT_DIR/stage"

PKG_NAME="goproxy"
ARCH="amd64"
# Package version: the VERSION file. The binaries get the scripts/version.sh
# string (1.0.0 on the tag, 1.0.0-dev+<commit> elsewhere).
VERSION="$(tr -d '[:space:]' < "$REPO_ROOT/VERSION")"
BIN_VERSION="$("$REPO_ROOT/scripts/version.sh")"
# Install layout: /usr/lib/goproxy/goproxyd + /usr/bin/goproxy + .desktop/icon.
PKG_ROOT="usr/lib/goproxy"

log() { printf '\033[1;34m[goproxy:deb]\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m[goproxy:deb]\033[0m %s\n' "$*" >&2; exit 1; }

# --- guards ---------------------------------------------------------------
command -v go >/dev/null 2>&1 || die "required tool not found: go (add its bin dir to PATH)"

# dpkg-deb is preferred but not present on Arch-based distros (CachyOS etc.).
# Fall back to building the .deb with ar+tar, which needs no root.
if ! command -v dpkg-deb >/dev/null 2>&1; then
  for tool in ar tar gzip; do
    command -v "$tool" >/dev/null 2>&1 || die "neither dpkg-deb nor $tool found; install dpkg-deb"
  done
  log "dpkg-deb not found — using ar+tar fallback to assemble the .deb"
fi

if [[ "$(go env GOOS 2>/dev/null || echo unknown)" != "linux" ]]; then
  die "build-deb.sh must run on Linux (got GOOS=$(go env GOOS 2>/dev/null || echo unknown))"
fi

# --- 1. build the Go core -------------------------------------------------
log "building core (goproxyd, web UI embedded)..."
rm -rf "$STAGE_DIR"
mkdir -p "$STAGE_DIR/_build"
( cd "$CORE_DIR" && go build -trimpath -ldflags "-s -w -X main.Version=$BIN_VERSION" -o "$STAGE_DIR/_build/goproxyd" ./cmd/goproxyd )

# The tray is a separate program (cgo). It is optional: without gtk+-3.0 and an
# appindicator the package still installs the daemon.
HAVE_TRAY=0
TRAY_SHIM="$CORE_DIR/cmd/goproxy-tray/shim"
if command -v pkg-config >/dev/null 2>&1 && pkg-config --exists gtk+-3.0; then
  tray_env=()
  if ! pkg-config --exists ayatana-appindicator3-0.1; then
    tray_env=(PKG_CONFIG_PATH="$TRAY_SHIM/pkgconfig" CGO_CFLAGS="-I$TRAY_SHIM/include")
  fi
  if ( cd "$CORE_DIR" && env "${tray_env[@]}" go build -trimpath -ldflags "-s -w -X main.Version=$BIN_VERSION" -o "$STAGE_DIR/_build/goproxy-tray" ./cmd/goproxy-tray ); then
    HAVE_TRAY=1
  else
    log "tray build skipped (no tray deps); the package has the daemon only"
  fi
fi

# --- 2. stage the daemon + script -----------------------------------------
log "staging daemon..."
mkdir -p "$STAGE_DIR/$PKG_ROOT" "$STAGE_DIR/usr/bin"
install -m 0755 "$STAGE_DIR/_build/goproxyd" "$STAGE_DIR/$PKG_ROOT/goproxyd"
if [[ "$HAVE_TRAY" == 1 ]]; then
  install -m 0755 "$STAGE_DIR/_build/goproxy-tray" "$STAGE_DIR/$PKG_ROOT/goproxy-tray"
  ln -s "../lib/goproxy/goproxy-tray" "$STAGE_DIR/usr/bin/goproxy-tray"
fi
# Convenience wrapper so `goproxy` resolves.
ln -s "../lib/goproxy/goproxyd" "$STAGE_DIR/usr/bin/goproxy"
# Management script (if present in repo root).
if [[ -f "$REPO_ROOT/goproxy.sh" ]]; then
  install -m 0755 "$REPO_ROOT/goproxy.sh" "$STAGE_DIR/$PKG_ROOT/goproxy.sh"
  ln -s "../lib/goproxy/goproxy.sh" "$STAGE_DIR/usr/bin/goproxy.sh"
fi
rm -rf "$STAGE_DIR/_build"

# .desktop entry + icon.
mkdir -p "$STAGE_DIR/usr/share/applications" "$STAGE_DIR/usr/share/icons/hicolor/256x256/apps"
install -m 0644 "$SCRIPT_DIR/goproxy.desktop" \
  "$STAGE_DIR/usr/share/applications/goproxy.desktop"
if [[ -f "$SCRIPT_DIR/icon.png" ]]; then
  install -m 0644 "$SCRIPT_DIR/icon.png" \
    "$STAGE_DIR/usr/share/icons/hicolor/256x256/apps/goproxy.png"
fi
if [[ "$HAVE_TRAY" == 1 ]]; then
  # Tray menu entry, and the same entry as XDG autostart for the tray alone.
  install -m 0644 "$SCRIPT_DIR/goproxy-tray.desktop" \
    "$STAGE_DIR/usr/share/applications/goproxy-tray.desktop"
  mkdir -p "$STAGE_DIR/etc/xdg/autostart"
  sed 's/^X-GNOME-Autostart-enabled=false/X-GNOME-Autostart-enabled=true/' "$SCRIPT_DIR/goproxy-tray.desktop" \
    > "$STAGE_DIR/etc/xdg/autostart/goproxy-tray.desktop"
  chmod 0644 "$STAGE_DIR/etc/xdg/autostart/goproxy-tray.desktop"
fi

# --- 3. dpkg-deb ----------------------------------------------------------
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
Maintainer: GoProxy <noreply@example.invalid>
Description: OpenCode Go subscription proxy (web UI at http://127.0.0.1:4881)
 Go daemon (goproxyd) proxies opencode traffic to opencode.ai/zen/go with
 automatic account failover on quota exhaustion. The embedded web UI
 (http://127.0.0.1:4881/) shows live quotas and configuration — no desktop
 app is required.
EOF

rm -rf "$OUT_DIR"
mkdir -p "$OUT_DIR"
DEB="$OUT_DIR/goproxy_${VERSION}_${ARCH}.deb"

if command -v dpkg-deb >/dev/null 2>&1; then
  dpkg-deb --build --root-owner-group "$STAGE_DIR" "$DEB"
else
  # Manual .deb assembly: the format is an `ar` archive with three members.
  # Build the tarballs in a scratch dir OUTSIDE the staged tree so tar does
  # not try to archive its own output. --root-owner-group equivalent:
  # ownership is normalized to root inside the data tarball.
  scratch="$OUT_DIR/_scratch"
  mkdir -p "$scratch"
  printf '2.0\n' > "$scratch/debian-binary"
  tar -czf "$scratch/control.tar.gz" --owner=0 --group=0 -C "$STAGE_DIR" DEBIAN/control
  tar -czf "$scratch/data.tar.gz" --owner=0 --group=0 -C "$STAGE_DIR" --exclude=DEBIAN .
  ar rcs "$DEB" "$scratch/debian-binary" "$scratch/control.tar.gz" "$scratch/data.tar.gz"
  rm -rf "$scratch"
  log "assembled .deb with ar+tar (no dpkg-deb)"
fi

log "done → $DEB"
log "install with: sudo dpkg -i $OUT_DIR/goproxy_${VERSION}_${ARCH}.deb"
log "install paths: /usr/lib/goproxy/goproxyd, /usr/bin/goproxy, /usr/share/applications/goproxy.desktop"
if [[ "$HAVE_TRAY" == 1 ]]; then
  log "tray: /usr/bin/goproxy-tray (autostart: /etc/xdg/autostart/goproxy-tray.desktop)"
fi
log "web UI: http://127.0.0.1:4881/ (after starting goproxyd; see goproxy.sh)"
