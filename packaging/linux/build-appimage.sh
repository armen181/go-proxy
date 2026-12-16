#!/usr/bin/env bash
#
# build-appimage.sh — best-effort AppImage build for GoProxy on Linux.
#
# Per ARCHITECTURE.md §10, Linux ships a `.deb` + an AppImage. This script
# produces the AppImage using `appimagetool`, downloaded to a local cache
# dir on first use. It is intentionally best-effort:
#   * if `appimagetool` is already on PATH it is used directly;
#   * otherwise it is downloaded from GitHub releases into
#     `packaging/.cache/` (requires network + curl);
#   * if the download fails the script exits 0 with a message pointing at
#     the docs instead of failing the whole packaging flow.
#
# The daemon already embeds the web UI (core/internal/web) — no Flutter build.
# Requires: go, curl. Run from the repo root.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
CORE_DIR="$REPO_ROOT/core"
CACHE_DIR="$SCRIPT_DIR/.cache"
OUTPUT_DIR="${GOPROXY_OUT_DIR:-$SCRIPT_DIR/out}"
VERSION="$(tr -d '[:space:]' < "$REPO_ROOT/VERSION")"
BIN_VERSION="$("$REPO_ROOT/scripts/version.sh")"
APPIMAGE_NAME="GoProxy-${VERSION}-x86_64.AppImage"
APPIMAGE_TOOL_VERSION="${APPIMAGE_TOOL_VERSION:-continuous}"
APPIMAGE_TOOL_URL="${APPIMAGE_TOOL_URL:-https://github.com/AppImage/appimagetool/releases/download/continuous/appimagetool-x86_64.AppImage}"

log() { printf '\033[1;34m[goproxy:appimage]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[goproxy:appimage]\033[0m %s\n' "$*" >&2; }

# --- locate appimagetool --------------------------------------------------
find_appimagetool() {
  if command -v appimagetool >/dev/null 2>&1; then
    log "using appimagetool from PATH"
    return
  fi
  mkdir -p "$CACHE_DIR"
  local tool="$CACHE_DIR/appimagetool-x86_64.AppImage"
  if [[ ! -x "$tool" ]]; then
    warn "appimagetool not found; downloading to $CACHE_DIR ..."
    if ! curl -fL --retry 2 -o "$tool" "$APPIMAGE_TOOL_URL"; then
      warn "download failed — skipping AppImage build (run build-deb.sh for the .deb)."
      exit 0
    fi
    chmod +x "$tool"
  fi
  local link="$CACHE_DIR/appimagetool"
  [[ -e "$link" ]] || ln -s "$(basename "$tool")" "$link"
  export PATH="$CACHE_DIR:$PATH"
}

# --- build -----------------------------------------------------------------
for tool in go curl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    warn "required tool not found: $tool — skipping AppImage build."
    exit 0
  fi
done

find_appimagetool

log "building core (goproxyd, web UI embedded)..."
( cd "$CORE_DIR" && go build -trimpath -ldflags "-s -w -X main.Version=$BIN_VERSION" -o "$CACHE_DIR/goproxyd" ./cmd/goproxyd )

# Optional tray program (cgo). Without gtk+-3.0 and an appindicator the AppImage
# still ships the daemon.
HAVE_TRAY=0
TRAY_SHIM="$CORE_DIR/cmd/goproxy-tray/shim"
if command -v pkg-config >/dev/null 2>&1 && pkg-config --exists gtk+-3.0; then
  tray_env=()
  if ! pkg-config --exists ayatana-appindicator3-0.1; then
    tray_env=(PKG_CONFIG_PATH="$TRAY_SHIM/pkgconfig" CGO_CFLAGS="-I$TRAY_SHIM/include")
  fi
  if ( cd "$CORE_DIR" && env "${tray_env[@]}" go build -trimpath -ldflags "-s -w -X main.Version=$BIN_VERSION" -o "$CACHE_DIR/goproxy-tray" ./cmd/goproxy-tray ); then
    HAVE_TRAY=1
  else
    warn "tray build skipped (no tray deps); the AppImage has the daemon only"
  fi
fi

# --- assemble the AppDir ----------------------------------------------------
APPDIR="$CACHE_DIR/AppDir"
rm -rf "$APPDIR"
mkdir -p "$APPDIR/usr/bin" "$APPDIR/usr/lib/goproxy"

install -m 0755 "$CACHE_DIR/goproxyd" "$APPDIR/usr/lib/goproxy/goproxyd"
ln -s "../lib/goproxy/goproxyd" "$APPDIR/usr/bin/goproxy"
if [[ "$HAVE_TRAY" == 1 ]]; then
  install -m 0755 "$CACHE_DIR/goproxy-tray" "$APPDIR/usr/lib/goproxy/goproxy-tray"
  ln -s "../lib/goproxy/goproxy-tray" "$APPDIR/usr/bin/goproxy-tray"
  # Tray menu entry. The autostart template is not installed: the AppImage path
  # changes per download, so copy it to ~/.config/autostart once (edit Exec).
  mkdir -p "$APPDIR/usr/share/applications" "$APPDIR/usr/share/goproxy"
  install -m 0644 "$SCRIPT_DIR/goproxy-tray.desktop" "$APPDIR/usr/share/applications/goproxy-tray.desktop"
  sed -i 's|^Exec=/usr/lib/goproxy/goproxy-tray|Exec=goproxy-tray|' "$APPDIR/usr/share/applications/goproxy-tray.desktop"
  install -m 0644 "$SCRIPT_DIR/goproxy-tray.desktop" "$APPDIR/usr/share/goproxy/goproxy-tray-autostart.desktop"
fi
# Also ship the management script when present.
if [[ -f "$REPO_ROOT/goproxy.sh" ]]; then
  install -m 0755 "$REPO_ROOT/goproxy.sh" "$APPDIR/usr/lib/goproxy/goproxy.sh"
  ln -s "../lib/goproxy/goproxy.sh" "$APPDIR/usr/bin/goproxy.sh"
fi

# Desktop entry + icon.
install -m 0644 "$SCRIPT_DIR/goproxy.desktop" "$APPDIR/goproxy.desktop"
if [[ -f "$SCRIPT_DIR/icon.png" ]]; then
  install -m 0644 "$SCRIPT_DIR/icon.png" "$APPDIR/goproxy.png"
else
  warn "no icon.png found — AppImage will have no icon"
fi

sed -i 's|^Exec=.*|Exec=usr/bin/goproxy|; s|^Icon=.*|Icon=goproxy|' "$APPDIR/goproxy.desktop"

mkdir -p "$OUTPUT_DIR"
log "building AppImage..."
if ! ( cd "$APPDIR" && appimagetool --appimage-extract-and-run "$APPDIR" "$OUTPUT_DIR/$APPIMAGE_NAME" ); then
  warn "appimagetool failed — skipping AppImage build (run build-deb.sh for the .deb)."
  exit 0
fi

log "done → $OUTPUT_DIR/$APPIMAGE_NAME"
log "run: chmod +x $OUTPUT_DIR/$APPIMAGE_NAME && $OUTPUT_DIR/$APPIMAGE_NAME"
