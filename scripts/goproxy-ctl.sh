#!/usr/bin/env bash
# GoProxy control: start/stop the daemon by delegating to goproxy.sh, which
# owns the admin token (read from a 0600 file, never argv) and prefers
# systemd --user when goproxy.service is installed.
# Usage: scripts/goproxy-ctl.sh {start|stop}
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
LAUNCHER="$ROOT/goproxy.sh"

case "${1:-}" in
  start) exec "$LAUNCHER" start ;;
  stop)  exec "$LAUNCHER" stop ;;
  *)     echo "usage: $0 {start|stop}"; exit 1 ;;
esac
