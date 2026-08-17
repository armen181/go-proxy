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
# Requires: go, flutter, cmake, ninja, curl. Run from the repo root.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
CORE_DIR="$REPO_ROOT/core"
APP_DIR="$REPO_ROOT/app"
CACHE_DIR="$SCRIPT_DIR/.cache"
OUTPUT_DIR="${GOPROXY_OUT_DIR:-$SCRIPT_DIR/out}"
APP_NAME="goproxy_app"
APPIMAGE_NAME="GoProxy-x86_64.AppImage"
APPIMAGE_TOOL_VERSION="${APPIMAGE_TOOL_VERSION:-continuous}"
# Runtime: the continuous AppImage runtime is gtk2; x86_64 glibc-2.31+ needs
# the gtk3 one from the stable releases (see AppImage docs).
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
  # The downloaded file is appimagetool-x86_64.AppImage; expose it as
  # `appimagetool` on PATH (symlink so command -v resolves it).
  local link="$CACHE_DIR/appimagetool"
  [[ -e "$link" ]] || ln -s "$(basename "$tool")" "$link"
  export PATH="$CACHE_DIR:$PATH"
}

# --- build -----------------------------------------------------------------
for tool in go flutter cmake ninja curl; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    warn "required tool not found: $tool — skipping AppImage build."
    exit 0
  fi
done

find_appimagetool

log "building core (goproxyd)..."
( cd "$CORE_DIR" && go build -trimpath -ldflags '-s -w' -o "$CACHE_DIR/goproxyd" ./cmd/goproxyd )

log "building Flutter app (linux release)..."
( cd "$APP_DIR" && flutter build linux --release )

# --- assemble the AppDir ----------------------------------------------------
APPDIR="$CACHE_DIR/AppDir"
rm -rf "$APPDIR"
mkdir -p "$APPDIR/usr/bin" "$APPDIR/usr/lib"
BUNDLE="$APP_DIR/build/linux/x64/release/bundle"
cp -a "$BUNDLE/." "$APPDIR/usr/lib/$APP_NAME/"

# Sidecar next to the app executable (inside the AppDir the executable is at
# usr/lib/goproxy_app/goproxy_app, so the sidecar goes right next to it).
install -m 0755 "$CACHE_DIR/goproxyd" "$APPDIR/usr/lib/$APP_NAME/goproxyd"

# Symlink the app into usr/bin (classic AppDir layout).
ln -s "../lib/$APP_NAME/goproxy_app" "$APPDIR/usr/bin/goproxy_app"

# Desktop entry + icon.
install -m 0644 "$SCRIPT_DIR/goproxy.desktop" "$APPDIR/goproxy.desktop"
if [[ -f "$SCRIPT_DIR/icon.png" ]]; then
  install -m 0644 "$SCRIPT_DIR/icon.png" "$APPDIR/goproxy.png"
else
  # Minimal placeholder so appimagetool can stamp the AppImage.
  warn "no icon.png found — AppImage will have no icon"
fi

# appimagetool expects the desktop entry to reference an icon it can find.
sed -i 's|^Exec=.*|Exec=usr/bin/goproxy_app|; s|^Icon=.*|Icon=goproxy|' "$APPDIR/goproxy.desktop"

mkdir -p "$OUTPUT_DIR"
log "building AppImage..."
if ! ( cd "$APPDIR" && appimagetool --appimage-extract-and-run "$APPDIR" "$OUTPUT_DIR/$APPIMAGE_NAME" ); then
  warn "appimagetool failed — skipping AppImage build (run build-deb.sh for the .deb)."
  exit 0
fi

log "done → $OUTPUT_DIR/$APPIMAGE_NAME"
log "run: chmod +x $OUTPUT_DIR/$APPIMAGE_NAME && $OUTPUT_DIR/$APPIMAGE_NAME"
