#!/usr/bin/env bash
# goproxy.sh — manage the GoProxy daemon (goproxyd).
#
# The daemon already embeds the web UI (core/internal/web) and serves it at
# http://127.0.0.1:4881/. This script builds goproxyd if needed and manages
# its lifecycle in the background.
#
# Commands:
#   ./goproxy.sh build           build goproxyd (the only command that compiles)
#   ./goproxy.sh run             run in foreground (systemd ExecStart); never rebuilds
#   ./goproxy.sh install         copy the built goproxyd to ~/.local/bin (for the unit)
#   ./goproxy.sh start           start (or restart if already running)
#   ./goproxy.sh stop            stop gracefully (SIGTERM → SIGKILL)
#   ./goproxy.sh restart         stop then start
#   ./goproxy.sh status          running/stopped + PID + uptime
#   ./goproxy.sh logs [N|follow] tail N log lines (default 100), `follow` for -f
#   ./goproxy.sh tray start      start the tray program (standalone, not the daemon)
#   ./goproxy.sh tray stop       stop the tray program
#   ./goproxy.sh tray autostart on|off|status   start the tray at login
#   ./goproxy.sh help            this help
#
# Respects: GOPROXY_CONFIG, GOPROXY_DATA_DIR, GOPROXY_SKIP_VET, GOPROXY_ADMIN_TOKEN.
# User data under ~/.config/goproxy/ is never deleted by this script.

set -euo pipefail

# ----- paths / defaults ------------------------------------------------------
# The real folder of this script, also when it is called through a link such as
# /usr/bin/goproxy from the .deb.
ROOT_DIR="$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
CORE_DIR="$ROOT_DIR/core"
BIN_PATH="$CORE_DIR/goproxyd"
# A release archive or the .deb/AppImage has no source tree: goproxyd (and the
# tray) sit next to this script. Then `build` is refused, and the binaries
# found here are used.
ARCHIVE_MODE=0
if [[ ! -d "$CORE_DIR" && -f "$ROOT_DIR/goproxyd" ]]; then
  ARCHIVE_MODE=1
  BIN_PATH="$ROOT_DIR/goproxyd"
fi
GO_BIN_DEFAULT="$HOME/.local/opt/go/bin" # a Go that is not on PATH
if [[ -d "$GO_BIN_DEFAULT" && ":$PATH:" != *":$GO_BIN_DEFAULT:"* ]]; then
  export PATH="$GO_BIN_DEFAULT:$PATH"
fi

DEF_CONFIG="${GOPROXY_CONFIG:-$HOME/.config/goproxy/config.json}"
DEF_DATA_DIR="${GOPROXY_DATA_DIR:-$HOME/.config/goproxy}"
PID_FILE="$DEF_DATA_DIR/goproxyd.pid"
LOG_FILE="$DEF_DATA_DIR/goproxyd.log"
TOKEN_FILE="$DEF_DATA_DIR/admin-token"
CONFIG_PASSWORD_FILE="$DEF_DATA_DIR/config-password"
# Optional Open Design control-plane key written by scripts/open-design-login.sh.
OD_CONTROL_KEY_FILE="$DEF_DATA_DIR/open-design-control-key"
# The tray is its own program. It talks to any GoProxy over HTTP and reads a
# device token (mode 0600) for desktop notifications, if the file exists.
TRAY_BIN="$CORE_DIR/goproxy-tray"
if [[ "$ARCHIVE_MODE" == 1 ]]; then TRAY_BIN="$ROOT_DIR/goproxy-tray"; fi
TRAY_PID_FILE="$DEF_DATA_DIR/goproxy-tray.pid"
TRAY_LOG_FILE="$DEF_DATA_DIR/goproxy-tray.log"
TRAY_URL="${GOPROXY_TRAY_URL:-http://localhost:4881}"
TRAY_TOKEN_FILE="${GOPROXY_TRAY_TOKEN_FILE:-$DEF_DATA_DIR/tray-token}"
TRAY_AUTOSTART_FILE="$HOME/.config/autostart/goproxy-tray.desktop"

WEB_URL="http://127.0.0.1:4881/"
HEALTH_URL="http://127.0.0.1:4881/healthz"

# ----- helpers ---------------------------------------------------------------
die() { printf '%s\n' "$*" >&2; exit 1; }

# The systray C code includes <libayatana-appindicator/...>, but this host
# ships classic libappindicator only. The forwarding header is tracked in
# core/cmd/goproxy-tray/shim/include (pointed at by cmd/goproxy-tray/shim/pkgconfig and
# CGO_CFLAGS), so nothing lives in /tmp. Recreate it only if it is missing.
TRAY_INCLUDE_DIR="$CORE_DIR/cmd/goproxy-tray/shim/include"
TRAY_CGO_CFLAGS="-I$TRAY_INCLUDE_DIR"
TRAY_PKG_CONFIG_PATH="$CORE_DIR/cmd/goproxy-tray/shim/pkgconfig"
ensure_ayatana_shim() {
  local shim="$TRAY_INCLUDE_DIR/libayatana-appindicator/app-indicator.h"
  if [[ -f "$shim" ]]; then
    return 0
  fi
  mkdir -p "$(dirname "$shim")"
  printf '#pragma once\n#include <libappindicator/app-indicator.h>\n' > "$shim"
}

is_running() {
  local pid=""
  if [[ -f "$PID_FILE" ]]; then
    pid="$(tr -d ' \t\r\n' < "$PID_FILE" 2>/dev/null || true)"
  fi
  if [[ -n "${pid:-}" ]] && kill -0 "$pid" 2>/dev/null && _is_goproxyd "$pid"; then
    printf '%s' "$pid"
    return 0
  fi
  # The pid file is missing or stale. Adopt a live daemon found by name so
  # start/restart never launches a second instance (which would fail to bind
  # while the health check happily reports the old one).
  local alt
  alt="$(pgrep -x goproxyd 2>/dev/null | head -1 || true)"
  if [[ -n "${alt:-}" ]] && _is_goproxyd "$alt"; then
    printf '%s' "$alt"
    return 0
  fi
  return 1
}

_is_goproxyd() {
  local pid="$1"
  local exe="" cmdline=""
  if [[ -L "/proc/$pid/exe" ]]; then
    exe="$(readlink "/proc/$pid/exe" 2>/dev/null || true)"
    [[ "$exe" == *"goproxyd"* ]] && return 0
  fi
  if [[ -f "/proc/$pid/cmdline" ]]; then
    cmdline="$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null || true)"
    echo "$cmdline" | grep -q "goproxyd" && return 0
  fi
  # Fallback: pgrep
  pgrep -x goproxyd >/dev/null 2>&1 || return 1
  local pg=""
  pg="$(pgrep -x goproxyd 2>/dev/null | head -1 || true)"
  [[ "$pg" == "$pid" ]]
}

# random_secret prints a fresh 32-byte base64 secret. It fails instead of
# falling back to a weak source (the old /dev/zero branch was predictable).
random_secret() {
  local t=""
  if command -v openssl >/dev/null 2>&1; then
    t="$(openssl rand -base64 32 2>/dev/null || true)"
  fi
  if [[ -z "$t" ]] && [[ -r /dev/urandom ]]; then
    t="$(head -c 32 /dev/urandom 2>/dev/null | base64 2>/dev/null || true)"
  fi
  t="$(printf '%s' "$t" | tr -d ' \t\r\n')"
  [[ -n "$t" ]] || die "failed to generate a secret (need openssl or /dev/urandom)"
  printf '%s' "$t"
}

# tighten_secret_file makes a secret file owner-only. The daemon refuses to
# read a secret file that group or others can access, so a loose file is fixed
# here instead of crash-looping the service.
tighten_secret_file() {
  local f="$1"
  if [[ -n "$(find "$f" -perm /077 -print -quit 2>/dev/null)" ]]; then
    chmod 600 "$f"
  fi
}

# ensure_admin_token_file makes sure the admin token exists in TOKEN_FILE
# (created 0600 under umask 077). GOPROXY_ADMIN_TOKEN, when set, wins and the
# daemon reads it from its environment, so no file is needed.
ensure_admin_token_file() {
  if [[ -n "${GOPROXY_ADMIN_TOKEN:-}" ]]; then
    return 0
  fi
  if [[ -f "$TOKEN_FILE" ]]; then
    local t
    t="$(tr -d ' \t\r\n' < "$TOKEN_FILE" 2>/dev/null || true)"
    if [[ -n "$t" ]]; then
      tighten_secret_file "$TOKEN_FILE"
      return 0
    fi
  fi
  local t
  t="$(random_secret)"
  mkdir -p "$(dirname "$TOKEN_FILE")"
  local tmp="$TOKEN_FILE.tmp.$$"
  ( umask 077; printf '%s\n' "$t" > "$tmp" )
  mv -f "$tmp" "$TOKEN_FILE"
  chmod 600 "$TOKEN_FILE"
}

# daemon_secret_args fills the global array SECRET_ARGS with the secret-related
# goproxyd arguments. Secret values never appear on the command line: the
# daemon reads them from files, or from its environment (inherited unchanged).
daemon_secret_args() {
  SECRET_ARGS=()
  if [[ -z "${GOPROXY_ADMIN_TOKEN:-}" ]]; then
    SECRET_ARGS+=(--admin-token-file "$TOKEN_FILE")
  fi
  if [[ -z "${OD_CONTROL_TOKEN:-}" && -f "$OD_CONTROL_KEY_FILE" ]]; then
    tighten_secret_file "$OD_CONTROL_KEY_FILE"
    SECRET_ARGS+=(--open-design-control-api-key-file "$OD_CONTROL_KEY_FILE")
  fi
  if [[ -z "${GOPROXY_PASSWORD:-}" && -f "$CONFIG_PASSWORD_FILE" ]]; then
    tighten_secret_file "$CONFIG_PASSWORD_FILE"
    SECRET_ARGS+=(--password-file "$CONFIG_PASSWORD_FILE")
  fi
}

# cmd_encrypt creates the config encryption password file (0600). The daemon
# migrates the plaintext config on the next start/restart, keeping a backup.
cmd_encrypt() {
  mkdir -p "$DEF_DATA_DIR"
  if [[ -f "$CONFIG_PASSWORD_FILE" ]]; then
    echo "[goproxy] config password already exists at $CONFIG_PASSWORD_FILE"
  else
    umask 077
    local pw
    pw="$(od -An -N32 -tx1 /dev/urandom 2>/dev/null | tr -d ' \n')"
    [[ ${#pw} -ge 32 ]] || die "[goproxy] could not generate a config password"
    printf '%s\n' "$pw" > "$CONFIG_PASSWORD_FILE"
    chmod 600 "$CONFIG_PASSWORD_FILE"
    echo "[goproxy] wrote $CONFIG_PASSWORD_FILE (mode 0600)"
  fi
  echo "[goproxy] restart the daemon (./goproxy.sh restart) to encrypt config.json; the plaintext backup is kept as config.json.bak"
}

# True when a usable systemd user instance exists AND the goproxy unit is
# installed+enabled. In that case systemd is the single supervisor: start/stop
# delegate to systemctl instead of spawning an unsupervised nohup process
# (that race is how a daemon death used to go unnoticed).
_systemd_owns() {
  command -v systemctl >/dev/null 2>&1 || return 1
  systemctl --user show-environment >/dev/null 2>&1 || return 1
  [[ -f "$HOME/.config/systemd/user/goproxy.service" ]] || return 1
  systemctl --user is-enabled goproxy.service >/dev/null 2>&1
}

_wait_health() {
  local i
  for i in $(seq 1 20); do
    if curl -fsS -o /dev/null "$HEALTH_URL" 2>/dev/null; then
      return 0
    fi
    sleep 0.5
  done
  return 1
}

needs_rebuild() {
  [[ -x "$BIN_PATH" ]] || return 0
  # Watch Go sources AND the embedded web assets (internal/web/web/*) — a
  # change under web/ only takes effect after a rebuild because the SPA is
  # embedded into the binary.
  if find "$CORE_DIR" \( -name '*.go' -o -path '*/internal/web/web/*' \) -newer "$BIN_PATH" -print -quit 2>/dev/null | grep -q .; then
    return 0
  fi
  return 1
}

cmd_build() {
  if [[ "$ARCHIVE_MODE" == 1 ]]; then
    die "[goproxy] this is a release archive (no source tree at $CORE_DIR): build needs the source. Clone the repository and run ./goproxy.sh build there."
  fi
  ensure_ayatana_shim
  # The version comes from the VERSION file (scripts/version.sh), the same for
  # every build path.
  local ver ldflags
  ver="$("$ROOT_DIR/scripts/version.sh")"
  ldflags="-s -w -X main.Version=$ver"
  echo "[goproxy] building goproxyd $ver..."
  if [[ "${GOPROXY_SKIP_VET:-0}" != "1" ]]; then
    ( cd "$CORE_DIR" && PKG_CONFIG_PATH="$TRAY_PKG_CONFIG_PATH${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}" \
      CGO_CFLAGS="$TRAY_CGO_CFLAGS" go vet ./... )
  fi
  ( cd "$CORE_DIR" && go build -trimpath -ldflags "$ldflags" -o "$CORE_DIR/goproxyd" ./cmd/goproxyd )
  echo "[goproxy] built $CORE_DIR/goproxyd"
  if command -v pkg-config >/dev/null 2>&1 && pkg-config --exists gtk+-3.0; then
    echo "[goproxy] building tray program (goproxy-tray)..."
    if ( cd "$CORE_DIR" && PKG_CONFIG_PATH="$TRAY_PKG_CONFIG_PATH${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}" \
         CGO_CFLAGS="$TRAY_CGO_CFLAGS" go build -trimpath -ldflags "$ldflags" -o "$TRAY_BIN" ./cmd/goproxy-tray ) 2>&1; then
      echo "[goproxy] built $TRAY_BIN"
    else
      echo "[goproxy] tray build skipped (no tray deps; the daemon does not need it)"
    fi
  fi
}

# rotate_log_if_needed keeps the daemon log bounded without changing the
# inode: systemd holds the append descriptor, so copy then truncate.
LOG_MAX_BYTES="${GOPROXY_LOG_MAX_BYTES:-10485760}"
rotate_log_if_needed() {
  [[ -f "$LOG_FILE" ]] || return 0
  local size
  size=$(wc -c < "$LOG_FILE" 2>/dev/null | tr -d ' ')
  [[ "$size" =~ ^[0-9]+$ ]] || return 0
  (( size >= LOG_MAX_BYTES )) || return 0
  local i
  for i in 4 3 2 1; do
    [[ -f "$LOG_FILE.$i" ]] && mv -f "$LOG_FILE.$i" "$LOG_FILE.$((i+1))"
  done
  cp -p "$LOG_FILE" "$LOG_FILE.1"
  : > "$LOG_FILE"
}

# cmd_run never compiles: systemd restarts it on failure, and a rebuild from a
# dirty tree there turns a compile error into a crash loop. Build explicitly.
cmd_run() {
  [[ -x "$BIN_PATH" ]] || die "[goproxy] goproxyd not found at $BIN_PATH (run ./goproxy.sh build)"
  mkdir -p "$DEF_DATA_DIR"
  rotate_log_if_needed
  ensure_admin_token_file
  daemon_secret_args
  exec "$BIN_PATH" \
    --config "$DEF_CONFIG" \
    --data-dir "$DEF_DATA_DIR" \
    "${SECRET_ARGS[@]}"
}

# install copies the built binary to ~/.local/bin/goproxyd (the path the
# reference unit in packaging/systemd/goproxy.service ExecStart uses).
cmd_install() {
  [[ -x "$BIN_PATH" ]] || die "[goproxy] goproxyd not found at $BIN_PATH (run ./goproxy.sh build)"
  local dest="$HOME/.local/bin/goproxyd"
  mkdir -p "$(dirname "$dest")"
  if [[ -f "$dest" ]]; then
    # Keep the last five installed binaries so a bad upgrade is a rename away.
    rm -f "$dest.5"
    local i
    for i in 4 3 2 1; do
      [[ -f "$dest.$i" ]] && mv -f "$dest.$i" "$dest.$((i+1))"
    done
    cp -p "$dest" "$dest.1"
  fi
  install -m 0755 "$BIN_PATH" "$dest"
  echo "[goproxy] installed $dest"
}

cmd_start() {
  local existing
  if existing="$(is_running 2>/dev/null)"; then
    echo "[goproxy] already running (PID $existing), restarting..."
    cmd_stop
  fi
  if needs_rebuild; then
    cmd_build
  fi
  [[ -x "$BIN_PATH" ]] || die "[goproxy] goproxyd not found at $BIN_PATH (run ./goproxy.sh build)"
  if _systemd_owns; then
    # systemd supervises (Restart=always): route through it so the daemon is
    # tracked and auto-restarted if it dies.
    echo "[goproxy] starting via systemd (goproxy.service)..."
    systemctl --user restart goproxy.service 2>/dev/null || systemctl --user start goproxy.service
    echo "[goproxy] waiting for $HEALTH_URL ..."
    if ! _wait_health; then
      echo "[goproxy] systemd state:" >&2
      systemctl --user status goproxy.service --no-pager -n 15 >&2 || true
      tail -n 20 "$LOG_FILE" >&2 || true
      die "[goproxy] daemon did not become healthy (check $LOG_FILE)"
    fi
    local sys_pid
    sys_pid="$(systemctl --user show -p MainPID --value goproxy.service 2>/dev/null || true)"
    echo "[goproxy] up (PID ${sys_pid:-?}, systemd) → $WEB_URL"
    return 0
  fi
  mkdir -p "$DEF_DATA_DIR"
  rotate_log_if_needed
  ensure_admin_token_file
  daemon_secret_args
  echo "[goproxy] starting goproxyd..."
  echo "[goproxy]   web UI:     $WEB_URL"
  echo "[goproxy]   token file: $TOKEN_FILE"
  echo "[goproxy]   data dir:   $DEF_DATA_DIR"
  echo "[goproxy]   log:        $LOG_FILE"
  if [[ " ${SECRET_ARGS[*]} " == *" --open-design-control-api-key-file "* ]]; then
    echo "[goproxy]   open-design control key: $OD_CONTROL_KEY_FILE"
  fi
  nohup "$BIN_PATH" \
    --config "$DEF_CONFIG" \
    --data-dir "$DEF_DATA_DIR" \
    "${SECRET_ARGS[@]}" \
    >>"$LOG_FILE" 2>&1 &
  local pid="$!"
  printf '%s' "$pid" > "$PID_FILE"
  # Wait for /healthz (up to ~10 s).
  echo "[goproxy] waiting for $HEALTH_URL ..."
  local i
  for i in $(seq 1 20); do
    if curl -fsS -o /dev/null "$HEALTH_URL" 2>/dev/null; then
      if ! kill -0 "$pid" 2>/dev/null; then
        echo "[goproxy] daemon exited during startup (PID $pid); last 20 log lines:" >&2
        tail -n 20 "$LOG_FILE" >&2 || true
        rm -f "$PID_FILE"
        die "[goproxy] startup failed (check $LOG_FILE)"
      fi
      echo "[goproxy] up (PID $pid) → $WEB_URL"
      return 0
    fi
    sleep 0.5
  done
  if ! kill -0 "$pid" 2>/dev/null; then
    rm -f "$PID_FILE"
  fi
  echo "[goproxy] health check failed after 10s; last 20 log lines:" >&2
  tail -n 20 "$LOG_FILE" >&2 || true
  die "[goproxy] daemon did not become healthy (check $LOG_FILE)"
}

cmd_stop() {
  if _systemd_owns; then
    echo "[goproxy] stopping goproxy.service (systemd)..."
    systemctl --user stop goproxy.service 2>/dev/null || true
  fi
  local pid=""
  if [[ -f "$PID_FILE" ]]; then
    pid="$(tr -d ' \t\r\n' < "$PID_FILE" 2>/dev/null || true)"
  fi
  if [[ -z "${pid:-}" ]]; then
    # Fallback: any goproxyd process for this user with this binary path or name.
    pid="$(pgrep -x goproxyd 2>/dev/null | head -1 || true)"
    if [[ -z "${pid:-}" ]]; then
      rm -f "$PID_FILE"
      if _systemd_owns; then
        echo "[goproxy] stopped"
      else
        echo "[goproxy] not running"
      fi
      return 0
    fi
  fi
  if ! kill -0 "$pid" 2>/dev/null || ! _is_goproxyd "$pid" 2>/dev/null; then
    # Check direct pgrep match — another goproxyd may still be running beyond the stale pid.
    local alt
    alt="$(pgrep -x goproxyd 2>/dev/null | head -1 || true)"
    if [[ -n "${alt:-}" ]]; then
      pid="$alt"
    else
      echo "[goproxy] not running (stale pid $pid)"
      rm -f "$PID_FILE"
      return 0
    fi
  fi
  echo "[goproxy] stopping (PID $pid)..."
  kill -TERM "$pid" 2>/dev/null || true
  # The daemon lets open requests finish for 10 s and then stops its VPN
  # containers, so it gets 30 s before it is killed.
  local i
  for i in $(seq 1 60); do
    if ! kill -0 "$pid" 2>/dev/null; then
      break
    fi
    sleep 0.5
  done
  if kill -0 "$pid" 2>/dev/null; then
    echo "[goproxy] force-killing (PID $pid)..."
    kill -KILL "$pid" 2>/dev/null || true
    sleep 0.5
  fi
  # Sweep any orphan goproxyd (same name) left behind.
  local leftover
  leftover="$(pgrep -x goproxyd 2>/dev/null || true)"
  if [[ -n "${leftover:-}" ]]; then
    echo "[goproxy] stopping remaining goproxyd PIDs: $leftover"
    # shellcheck disable=SC2086
    kill -TERM $leftover 2>/dev/null || true
    sleep 0.5
    # shellcheck disable=SC2086
    kill -KILL $leftover 2>/dev/null || true
  fi
  rm -f "$PID_FILE"
  echo "[goproxy] stopped"
}

cmd_restart() {
  cmd_stop || true
  cmd_start
}

cmd_status() {
  local pid
  if pid="$(is_running 2>/dev/null)"; then
    local up="unknown"
    if [[ -f "/proc/$pid/stat" ]]; then
      # Uptime via /proc uptime and process start time (jiffies) is more involved;
      # a simple wall-clock approximation: etime via ps.
      up="$(ps -o etime= -p "$pid" 2>/dev/null | tr -d ' ' || echo "unknown")"
    else
      up="$(ps -o etime= -p "$pid" 2>/dev/null | tr -d ' ' || echo "unknown")"
    fi
    echo "[goproxy] running (PID $pid, up $up)"
    echo "[goproxy]   web UI: $WEB_URL"
    echo "[goproxy]   proxy:  http://127.0.0.1:4880/"
    if _systemd_owns && systemctl --user is-active goproxy.service >/dev/null 2>&1; then
      echo "[goproxy]   systemd: goproxy.service active (Restart=always)"
    fi
    return 0
  fi
  # Also report a pgrep hit without a matching pid file (e.g. manual launch).
  local orphan
  orphan="$(pgrep -x goproxyd 2>/dev/null | head -1 || true)"
  if [[ -n "${orphan:-}" ]]; then
    echo "[goproxy] running without pid file (PID $orphan, started manually?) — consider ./goproxy.sh stop"
    return 0
  fi
  echo "[goproxy] not running"
  if _systemd_owns; then
    echo "[goproxy] systemd: $(systemctl --user is-active goproxy.service 2>/dev/null || echo unknown) (goproxy.service)"
  fi
  return 3
}

cmd_logs() {
  local arg="${1:-}"
  local n="${2:-}"
  if [[ "$arg" == "follow" || "$arg" == "-f" ]]; then
    if [[ -f "$LOG_FILE" ]]; then
      tail -n 100 -f "$LOG_FILE"
    else
      die "[goproxy] log not found at $LOG_FILE"
    fi
    return 0
  fi
  if [[ -n "$arg" ]] && [[ "$arg" =~ ^[0-9]+$ ]]; then
    n="$arg"
  fi
  n="${n:-100}"
  if [[ -f "$LOG_FILE" ]]; then
    tail -n "$n" "$LOG_FILE"
  else
    die "[goproxy] log not found at $LOG_FILE"
  fi
}

cmd_autostart() {
  local action="${1:-status}"
  case "$action" in
    on|enable)
      echo "[goproxy] enabling autostart..."
      _autostart_enable
      echo "[goproxy] autostart is now ON (systemd user service + XDG autostart)."
      echo "[goproxy]   The daemon will start automatically on next login."
      ;;
    off|disable)
      echo "[goproxy] disabling autostart..."
      _autostart_disable
      echo "[goproxy] autostart is now OFF."
      ;;
    status)
      _autostart_status
      ;;
    *)
      die "usage: goproxy.sh autostart [on|off|status]  (default: status)"
      ;;
  esac
}

_autostart_enable() {
  _autostart_write_systemd
  if systemctl --user show-environment >/dev/null 2>&1; then
    systemctl --user daemon-reload 2>/dev/null || true
    systemctl --user enable goproxy.service 2>/dev/null || true
    # systemd supervises and restarts the daemon (Restart=always). An XDG
    # autostart entry would race it with an unsupervised nohup instance, so
    # drop it — two supervisors is how the daemon silently disappeared before.
    rm -f "$HOME/.config/autostart/goproxy.desktop"
    return 0
  fi
  _autostart_write_desktop
}

_autostart_disable() {
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --user disable goproxy.service 2>/dev/null || true
  fi
  rm -f "$HOME/.config/systemd/user/goproxy.service"
  rm -f "$HOME/.config/autostart/goproxy.desktop"
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --user daemon-reload 2>/dev/null || true
  fi
}

_autostart_status() {
  local on=0
  if [[ -f "$HOME/.config/systemd/user/goproxy.service" ]]; then
    echo "[goproxy] systemd user service: installed ($HOME/.config/systemd/user/goproxy.service)"
    if command -v systemctl >/dev/null 2>&1; then
      if systemctl --user is-enabled goproxy.service >/dev/null 2>&1; then
        echo "[goproxy] systemd user service: enabled"
        on=1
      else
        echo "[goproxy] systemd user service: disabled (file present but not enabled)"
      fi
      if systemctl --user is-active goproxy.service >/dev/null 2>&1; then
        echo "[goproxy] systemd user service: active"
      fi
    fi
  else
    echo "[goproxy] systemd user service: not installed"
  fi
  if [[ -f "$HOME/.config/autostart/goproxy.desktop" ]]; then
    echo "[goproxy] XDG autostart: installed ($HOME/.config/autostart/goproxy.desktop)"
    on=1
  else
    echo "[goproxy] XDG autostart: not installed (systemd supervises; none needed)"
  fi
  if [[ "$on" -eq 1 ]]; then
    echo "[goproxy] autostart: ON (daemon will start on next login)"
  else
    echo "[goproxy] autostart: OFF"
  fi
}

_autostart_write_systemd() {
  mkdir -p "$HOME/.config/systemd/user"
  cat > "$HOME/.config/systemd/user/goproxy.service" <<SYSEOF
[Unit]
Description=GoProxy daemon (proxy + web UI at http://127.0.0.1:4881/)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=$ROOT_DIR/goproxy.sh run
Restart=always
RestartSec=5s
# Open requests may finish and everything is saved. Some systems give a service
# only 10 s for that.
TimeoutStopSec=45s
# GoProxy reports to systemd while it works. When it hangs, systemd restarts it.
WatchdogSec=180s
NotifyAccess=main
UMask=0077
# Keep the daemon log where ./goproxy.sh logs expects it (journald would
# otherwise capture it and leave the log file stale).
StandardOutput=append:$LOG_FILE
StandardError=append:$LOG_FILE

[Install]
WantedBy=default.target
SYSEOF
}

_autostart_write_desktop() {
  mkdir -p "$HOME/.config/autostart"
  cat > "$HOME/.config/autostart/goproxy.desktop" <<DESKEOF
[Desktop Entry]
Type=Application
Name=GoProxy
Comment=OpenCode Go subscription proxy (web UI at http://127.0.0.1:4881)
Exec=$ROOT_DIR/goproxy.sh start
Terminal=false
X-GNOME-Autostart-enabled=true
DESKEOF
}

# The tray is a separate program: the daemon never starts it. `tray start`
# launches it detached and returns, so the autostart entry can call it too.
_tray_pid() {
  local pid=""
  [[ -f "$TRAY_PID_FILE" ]] || return 1
  pid="$(tr -d ' \t\r\n' < "$TRAY_PID_FILE" 2>/dev/null || true)"
  [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null || return 1
  # Guard against a reused pid: only a goproxy-tray process counts.
  tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q "goproxy-tray" || return 1
  printf '%s' "$pid"
}

cmd_tray() {
  local action="${1:-}"
  case "$action" in
    start)
      local existing
      if existing="$(_tray_pid)"; then
        echo "[goproxy] tray already running (PID $existing)"
        return 0
      fi
      [[ -x "$TRAY_BIN" ]] || die "[goproxy] tray not built at $TRAY_BIN (needs gtk+-3.0 and an appindicator; run ./goproxy.sh build)"
      mkdir -p "$DEF_DATA_DIR"
      local args=(--url "$TRAY_URL")
      if [[ -f "$TRAY_TOKEN_FILE" ]]; then
        args+=(--token-file "$TRAY_TOKEN_FILE")
      else
        echo "[goproxy] no token file at $TRAY_TOKEN_FILE: the tray runs without desktop notifications"
      fi
      nohup "$TRAY_BIN" "${args[@]}" >>"$TRAY_LOG_FILE" 2>&1 &
      printf '%s' "$!" > "$TRAY_PID_FILE"
      echo "[goproxy] tray started (PID $!) → $TRAY_URL"
      ;;
    stop)
      local pid
      if ! pid="$(_tray_pid)"; then
        rm -f "$TRAY_PID_FILE"
        echo "[goproxy] tray is not running"
        return 0
      fi
      kill "$pid" 2>/dev/null || true
      local i
      for i in 1 2 3 4 5 6; do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.5
      done
      kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null || true
      rm -f "$TRAY_PID_FILE"
      echo "[goproxy] tray stopped"
      ;;
    autostart)
      local sub="${2:-status}"
      case "$sub" in
        on|enable)
          mkdir -p "$(dirname "$TRAY_AUTOSTART_FILE")"
          cat > "$TRAY_AUTOSTART_FILE" <<DESKEOF
[Desktop Entry]
Type=Application
Name=GoProxy tray
Comment=Tray icon and desktop notifications for GoProxy (standalone; not the daemon)
Exec="$ROOT_DIR/goproxy.sh" tray start
Terminal=false
X-GNOME-Autostart-enabled=true
DESKEOF
          echo "[goproxy] tray autostart is ON ($TRAY_AUTOSTART_FILE)"
          ;;
        off|disable)
          rm -f "$TRAY_AUTOSTART_FILE"
          echo "[goproxy] tray autostart is OFF"
          ;;
        status)
          if [[ -f "$TRAY_AUTOSTART_FILE" ]]; then
            echo "[goproxy] tray autostart: ON ($TRAY_AUTOSTART_FILE)"
          else
            echo "[goproxy] tray autostart: OFF"
          fi
          ;;
        *) die "usage: goproxy.sh tray autostart [on|off|status]  (default: status)" ;;
      esac
      ;;
    *)
      die "usage: goproxy.sh tray [start|stop|autostart [on|off|status]]"
      ;;
  esac
}

usage() {
  cat <<'EOF'
Usage: goproxy.sh <command> [args]

Commands:
  build             Build goproxyd (go vet + go build)
  run               Run in foreground (for systemd ExecStart); never builds, run `build` first
  install           Copy the built goproxyd to ~/.local/bin/goproxyd
  encrypt           Create the config encryption password file (next start encrypts config.json)
  start             Start the daemon (restarts if already running); waits for /healthz
  stop              Stop the daemon (SIGTERM → SIGKILL fallback)
  restart           Stop then start
  status            Show running/stopped, PID and uptime
  logs [N|follow]   Tail the daemon log (default 100 lines; `follow` for -f)
  autostart on|off  Enable/disable auto-start (systemd user service; Restart=always)
  autostart status  Show whether autostart is enabled (default)
  tray start        Start the tray program (separate from the daemon; --url GOPROXY_TRAY_URL)
  tray stop         Stop the tray program
  tray autostart on|off|status  Start the tray at login (its own XDG autostart entry)
  help              Show this help

Env:
  GOPROXY_CONFIG       Config path  (default: ~/.config/goproxy/config.json)
  GOPROXY_DATA_DIR     Data dir     (default: ~/.config/goproxy)
  GOPROXY_ADMIN_TOKEN  Admin token  (default: ~/.config/goproxy/admin-token, auto-created)
  OD_CONTROL_TOKEN     Open-Design control key (vela_ctrl_…) passed to the daemon
  GOPROXY_SKIP_VET=1   Skip `go vet` during build
  GOPROXY_TRAY_URL     GoProxy URL the tray connects to (default: http://localhost:4881)
  GOPROXY_TRAY_TOKEN_FILE  Device token file for tray notifications (default: ~/.config/goproxy/tray-token)
EOF
}

case "${1:-help}" in
  build)    cmd_build ;;
  run)      cmd_run ;;
  install)  cmd_install ;;
  encrypt)  cmd_encrypt ;;
  start)    cmd_start ;;
  stop)     cmd_stop ;;
  restart)  cmd_restart ;;
  status)   cmd_status ;;
  logs)     shift; cmd_logs "$@" ;;
  autostart) shift; cmd_autostart "$@" ;;
  tray)     shift; cmd_tray "$@" ;;
  help|--help|-h) usage ;;
  *) die "unknown command: $1 (try ./goproxy.sh help)" ;;
esac
