#!/usr/bin/env bash
# GoProxy control: start/stop the daemon (the tray auto-spawns when
# settings.trayEnabled is true). Usage: scripts/goproxy-ctl.sh {start|stop}
set -euo pipefail

TOKEN='ZC1oY8QM+rsP4DdCtBwDDw6xwLq7tVWa/TvtbydSPRw='
CONF='/home/armen/.config/goproxy/config.json'
DATA='/home/armen/.config/goproxy'
BINDIR="$(cd "$(dirname "$0")/../core" && pwd)"
PIDFILE="$BINDIR/goproxyd.pid"
LOGFILE="$BINDIR/goproxyd.log"

start() {
  if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
    echo "already running (pid $(cat "$PIDFILE"))"
    return 0
  fi
  rm -f "$PIDFILE"
  nohup "$BINDIR/goproxyd" --config "$CONF" --data-dir "$DATA" --admin-token "$TOKEN" \
    >> "$LOGFILE" 2>&1 &
  printf '%s\n' "$!" > "$PIDFILE"
  sleep 1
  if kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
    echo "started pid $(cat "$PIDFILE")  log: $LOGFILE"
  else
    echo "FAILED to start — check $LOGFILE"
    rm -f "$PIDFILE"
    return 1
  fi
}

stop() {
  if [ ! -f "$PIDFILE" ]; then echo "not running (no pidfile)"; return 0; fi
  PID=$(cat "$PIDFILE")
  echo "stopping pid $PID ..."
  kill "$PID" 2>/dev/null || true
  for i in $(seq 1 20); do
    kill -0 "$PID" 2>/dev/null || { echo "stopped"; rm -f "$PIDFILE"; return 0; }
    sleep 0.5
  done
  echo "force kill"
  kill -9 "$PID" 2>/dev/null || true
  rm -f "$PIDFILE"
}

case "${1:-}" in
  start) start ;;
  stop)  stop ;;
  *)     echo "usage: $0 {start|stop}"; exit 1 ;;
esac
