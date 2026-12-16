#!/usr/bin/env bash
# open-design-login.sh — obtain an Open Design *control* key (vela_ctrl_…)
# through the same device-authorization flow the Vela CLI (`vela login`) uses,
# then optionally apply it to a running GoProxy account.
#
# The control key is NOT shown in the Open Design web console. It is issued by
# device authorization and is the only credential that can read the Coding Plan
# allowance on https://amr-api.open-design.ai. The runtime key (sk-amr-…) is
# issued in the same response; it belongs to the model plane and cannot read
# quota.
#
# Usage:
#   scripts/open-design-login.sh                  # apply to the only open-design account
#   scripts/open-design-login.sh --account NAME   # apply to a named account
#   scripts/open-design-login.sh --no-apply       # just store the key
#   scripts/open-design-login.sh --resume FILE    # poll an existing start response
#
# Env:
#   OPEN_DESIGN_CONTROL_URL       control plane (default https://amr-api.open-design.ai)
#   OPEN_DESIGN_CONTROL_KEY_FILE  where the key is stored (default ~/.config/goproxy/open-design-control-key)
#   GOPROXY_ADMIN_URL             admin API (default http://127.0.0.1:4881)
#   GOPROXY_ADMIN_TOKEN_FILE      admin token file (default ~/.config/goproxy/admin-token)
set -euo pipefail

CONTROL="${OPEN_DESIGN_CONTROL_URL:-https://amr-api.open-design.ai}"
CLI_VERSION="${OPEN_DESIGN_CLI_VERSION:-0.1.4}"
ADMIN="${GOPROXY_ADMIN_URL:-http://127.0.0.1:4881}"
TOKEN_FILE="${GOPROXY_ADMIN_TOKEN_FILE:-$HOME/.config/goproxy/admin-token}"
KEY_FILE="${OPEN_DESIGN_CONTROL_KEY_FILE:-$HOME/.config/goproxy/open-design-control-key}"

APPLY=1
ACCOUNT=""
RESUME=""

die() { printf '%s\n' "$*" >&2; exit 1; }
warn() { printf 'warning: %s\n' "$*" >&2; }

usage() {
  sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --account) ACCOUNT="${2:-}"; [[ -n "$ACCOUNT" ]] || die "--account needs a value"; shift 2 ;;
    --no-apply) APPLY=0; shift ;;
    --resume) RESUME="${2:-}"; [[ -n "$RESUME" ]] || die "--resume needs a file"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown argument: $1 (try --help)" ;;
  esac
done

command -v curl >/dev/null 2>&1 || die "curl is required"
command -v python3 >/dev/null 2>&1 || die "python3 is required"
command -v hostname >/dev/null 2>&1 || die "hostname is required"

# json_get key [key …] — read a nested string/number from stdin JSON.
json_get() {
  python3 -c '
import json, sys
try:
    v = json.load(sys.stdin)
except Exception:
    sys.exit(1)
for k in sys.argv[1:]:
    if not isinstance(v, dict):
        sys.exit(1)
    v = v.get(k)
    if v is None:
        sys.exit(1)
if isinstance(v, (dict, list)):
    print(json.dumps(v))
else:
    print(v)
' "$@"
}

# json_body — build a JSON object from key=value lines on stdin. Values are
# never placed in argv (visible to every local user via /proc/*/cmdline).
json_body() {
  python3 -c '
import json, sys
out = {}
for line in sys.stdin.read().splitlines():
    k, _, v = line.partition("=")
    if k:
        out[k] = v
print(json.dumps(out))
'
}

# auth_header — curl header file carrying the admin bearer token. Use as
# -H @<(auth_header "$TOKEN") so the token never appears in curl's argv.
auth_header() {
  printf 'Authorization: Bearer %s\n' "$1"
}

HOST_NAME="$(hostname)"
START_BODY="$(printf 'cliVersion=%s\nhost=%s\nprofile=prod\n' "$CLI_VERSION" "$HOST_NAME" | json_body)"

if [[ -n "$RESUME" ]]; then
  [[ -r "$RESUME" ]] || die "cannot read --resume file: $RESUME"
  START_JSON="$(cat "$RESUME")"
  echo "[open-design] resuming device authorization from $RESUME"
else
  echo "[open-design] requesting a device authorization from $CONTROL ..."
  START_JSON="$(printf '%s' "$START_BODY" | curl -fsS -X POST "$CONTROL/api/v1/cli/device-authorizations" \
    -H 'content-type: application/json' --data-binary @-)" || die "device-authorization request failed"
fi

DEVICE_ID="$(printf '%s' "$START_JSON" | json_get deviceId)" || die "response has no deviceId"
DEVICE_SECRET="$(printf '%s' "$START_JSON" | json_get deviceSecret)" || die "response has no deviceSecret"
USER_CODE="$(printf '%s' "$START_JSON" | json_get userCode 2>/dev/null || true)"
ACTIVATION_URL="$(printf '%s' "$START_JSON" | json_get activationUrl 2>/dev/null || true)"
INTERVAL="$(printf '%s' "$START_JSON" | json_get pollIntervalSeconds 2>/dev/null || true)"
EXPIRES_AT="$(printf '%s' "$START_JSON" | json_get expiresAt 2>/dev/null || true)"

[[ "$INTERVAL" =~ ^[0-9]+$ ]] && (( INTERVAL > 0 )) || INTERVAL=2

echo
if [[ -n "$ACTIVATION_URL" ]]; then
  echo "[open-design] open this page and approve the CLI sign-in:"
  echo "              $ACTIVATION_URL"
else
  echo "[open-design] open the Open Design CLI authorization page and approve it."
fi
[[ -n "$USER_CODE" ]] && echo "[open-design] code: $USER_CODE"
echo "[open-design] waiting for approval (this window can stay open) ..."

if [[ -n "$ACTIVATION_URL" ]] && command -v xdg-open >/dev/null 2>&1; then
  xdg-open "$ACTIVATION_URL" >/dev/null 2>&1 &
fi

# expiresAt is informational; a hard 10-minute cap keeps a forgotten flow from
# polling forever even when the field is missing or malformed.
DEADLINE=$((SECONDS + 600))
CONTROL_KEY=""
RUNTIME_KEY=""
while (( SECONDS < DEADLINE )); do
  sleep "$INTERVAL"
  TOKEN_JSON="$(printf 'deviceSecret=%s\n' "$DEVICE_SECRET" | json_body | \
    curl -sS -X POST "$CONTROL/api/v1/cli/device-authorizations/$DEVICE_ID/token" \
    -H 'content-type: application/json' --data-binary @- 2>/dev/null || true)"
  [[ -n "$TOKEN_JSON" ]] || continue

  CONTROL_KEY="$(printf '%s' "$TOKEN_JSON" | json_get controlKey 2>/dev/null || true)"
  if [[ -z "$CONTROL_KEY" ]]; then
    CONTROL_KEY="$(printf '%s' "$TOKEN_JSON" | json_get user controlKey 2>/dev/null || true)"
  fi
  if [[ -n "$CONTROL_KEY" ]]; then
    RUNTIME_KEY="$(printf '%s' "$TOKEN_JSON" | json_get runtimeKey 2>/dev/null || true)"
    [[ -z "$RUNTIME_KEY" ]] && RUNTIME_KEY="$(printf '%s' "$TOKEN_JSON" | json_get user runtimeKey 2>/dev/null || true)"
    break
  fi

  STATUS="$(printf '%s' "$TOKEN_JSON" | json_get status 2>/dev/null || true)"
  case "${STATUS,,}" in
    expired|canceled|cancelled|denied|rejected)
      die "authorization $STATUS — run the script again" ;;
  esac
done

[[ -n "$CONTROL_KEY" ]] || die "timed out waiting for approval — run the script again"
[[ "$CONTROL_KEY" == vela_ctrl_* ]] || warn "the issued key does not start with vela_ctrl_"

umask 077
mkdir -p "$(dirname "$KEY_FILE")"
printf '%s\n' "$CONTROL_KEY" > "$KEY_FILE"
chmod 600 "$KEY_FILE"
MASKED="${CONTROL_KEY:0:12}…${CONTROL_KEY: -4}"
echo "[open-design] control key received: $MASKED"
echo "[open-design] stored at $KEY_FILE (0600)"
if [[ -n "$RUNTIME_KEY" ]]; then
  echo "[open-design] runtime key (sk-amr-…) was issued too; it is not stored (only the model plane uses it)."
fi

APPLIED=""
if (( APPLY )); then
  if [[ ! -r "$TOKEN_FILE" ]]; then
    warn "no admin token at $TOKEN_FILE; not applying (use --no-apply or set GOPROXY_ADMIN_TOKEN_FILE)"
  else
    TOKEN="$(tr -d ' \t\r\n' < "$TOKEN_FILE")"
    STATE_JSON="$(curl -fsS -H @<(auth_header "$TOKEN") "$ADMIN/api/state" 2>/dev/null || true)"
    if [[ -z "$STATE_JSON" ]]; then
      warn "could not read $ADMIN/api/state; not applying"
    else
      ACCOUNT_ID="$(printf '%s' "$STATE_JSON" | python3 -c '
import json, sys
wanted = sys.argv[1]
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
rows = [a for a in d.get("accounts", []) if a.get("provider") == "open-design"]
if wanted:
    rows = [a for a in rows if a.get("id") == wanted or a.get("name") == wanted]
elif len(rows) != 1:
    sys.exit(2)
if len(rows) != 1:
    sys.exit(1)
print(rows[0].get("id", ""))
' "$ACCOUNT" 2>/dev/null || true)"
      if [[ -z "$ACCOUNT_ID" ]]; then
        warn "no matching open-design account (pass --account NAME if several exist); not applying"
      else
        PAYLOAD_FILE="$(mktemp)"
        trap 'rm -f "$PAYLOAD_FILE"' EXIT
        # The control key travels on stdin, not argv.
        printf '%s' "$CONTROL_KEY" | python3 -c '
import json, sys
print(json.dumps({"id": sys.argv[1], "controlKey": sys.stdin.read()}))
' "$ACCOUNT_ID" > "$PAYLOAD_FILE"
        if curl -fsS -X PUT -H @<(auth_header "$TOKEN") -H 'content-type: application/json' \
             --data-binary @"$PAYLOAD_FILE" "$ADMIN/api/accounts" >/dev/null 2>&1; then
          APPLIED="$ACCOUNT_ID"
          echo "[open-design] applied to GoProxy account $ACCOUNT_ID"
        else
          warn "admin API rejected the update; the key is stored at $KEY_FILE"
        fi
      fi
    fi
  fi
fi

if [[ -z "$APPLIED" ]]; then
  echo "[open-design] paste it in the GoProxy UI: Open-Design account → Edit → Control key"
  echo "              (or: cat $KEY_FILE)"
fi
