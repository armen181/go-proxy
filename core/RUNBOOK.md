# GoProxy core — RUNBOOK

The Go core of GoProxy: a loopback proxy that manages multiple OpenCode Go
subscriptions and routes traffic between them transparently.

## Build

Go 1.24.5 is required (not on PATH by default on this machine):

```bash
export PATH=/home/armen/.local/opt/go/bin:$PATH
cd /home/armen/IdeaProjects/go-proxy/core
go build ./...
go vet ./...
go test ./...
```

Build the daemon binary:

```bash
go build -o goproxyd ./cmd/goproxyd
```

## Run standalone (headless)

```bash
# 1. Create a config (plaintext dev mode — no password). First run creates a
#    default config with zero accounts.
./goproxyd --config ~/.config/goproxy/config.json \
           --data-dir ~/.config/goproxy \
           --admin-token my-session-token
```

Then add an account through the admin API (see below), or edit the config
file and restart.

### Encrypted config mode

Pass `--password <passphrase>`; the config file is then stored encrypted
(Argon2id → AES-256-GCM). The password is never persisted. If you forget the
password you must recreate the file (accounts are lost) — keys only live in
the encrypted file.

### Flags

| Flag | Default | Meaning |
|---|---|---|
| `--config` | `~/.config/goproxy/config.json` | config file path |
| `--password` | *(empty)* | decryption password; empty = plaintext dev mode |
| `--data-dir` | config dir | directory for `state.json` + `requests.log` |
| `--admin-token` | *(stdin)* | admin API session token; if omitted the first line of stdin is read (Flutter sidecar handoff) |
| `--upstream` | `https://opencode.ai/zen/go` | upstream OpenCode Go Zen base URL |
| `--commandcode-upstream` | `https://api.commandcode.ai` | Command Code gateway base URL |

### Graceful shutdown

`SIGINT`/`SIGTERM` → both HTTP servers shut down, state snapshot is saved.

## Admin API (127.0.0.1:4881)

All endpoints require `Authorization: Bearer <admin-token>` (or
`?token=<admin-token>`). Keys are masked (`sk_…abcd`) unless `?showKeys=1`.

| Method & path | Purpose |
|---|---|
| `GET /api/state` | full snapshot: settings, routing, accounts(+quota/state/cooldowns), recent requests |
| `GET /api/events` | SSE stream: `quota.updated`, `account.state`, `request.done`, `route.changed`, `config.changed` (+ initial `state` snapshot) |
| `GET/POST/PUT/DELETE /api/accounts` | CRUD (create validates the key via the account provider's usage probe; `provider: "opencode"\|"commandcode"`) |
| `POST /api/accounts/{id}/test` | live probe: usage + catalog fetch for the account's provider |
| `PUT /api/accounts/order` | reorder priority |
| `GET/PUT /api/routing` | pinning rules + preferred account |
| `GET/PUT /api/settings` | ports, switch threshold (0.50–1.00, clamped), poll interval, autostart |
| `GET /api/requests` | last N proxied requests (model, account, status, latency, tokens) |
| `POST /api/actions/recheck` | force quota poll of all accounts now |
| `POST /api/actions/pause` / `resume` | routing kill-switch |

Quick example:

```bash
TOKEN=my-session-token
curl -s http://127.0.0.1:4881/api/state -H "Authorization: Bearer $TOKEN" | jq .
curl -s http://127.0.0.1:4881/api/events -H "Authorization: Bearer $TOKEN" -N
```

## opencode setup (one-time)

Point opencode at the proxy (the proxy accepts any key by default, so the
existing `/connect` key keeps working):

```jsonc
{
  "provider": {
    "opencode-go": {
      "options": { "baseURL": "http://127.0.0.1:4880" }
    }
  }
}
```

Optional: set `proxyToken` in settings; opencode must then send it as the API
key, anything else gets 401.

## Live smoke test (manual, with a real key)

The real key is read from `~/.local/share/opencode/auth.json`
(`.["opencode-go"].key`). **Never print the key.**

```bash
export PATH=/home/armen/.local/opt/go/bin:$PATH
cd /home/armen/IdeaProjects/go-proxy/core

# prepare a config with the real account (plaintext dev mode)
KEY=$(python3 -c "import json;print(json.load(open('$HOME/.local/share/opencode/auth.json'))['opencode-go']['key'])")
mkdir -p /tmp/goproxy-live
cat > /tmp/goproxy-live/config.json <<EOF
{
  "version": 1,
  "accounts": [
    {"id": "acct-live", "name": "Live", "key": "$KEY", "enabled": true}
  ],
  "routing": [],
  "settings": {"proxyPort": 4880, "adminPort": 4881, "switchThreshold": 0.98, "pollIntervalSec": 60, "autostart": false}
}
EOF

./goproxyd --config /tmp/goproxy-live/config.json \
           --data-dir /tmp/goproxy-live \
           --admin-token live-test-token \
           --password "" &
PID=$!
sleep 1

# 1. Model catalog through the proxy → expect 200
curl -s -o /tmp/goproxy-live/models.json -w "models: HTTP %{http_code}\n" http://127.0.0.1:4880/v1/models

# 2. Chat through the proxy → expect 429 GoUsageLimitError passed through
#    with retry-after preserved (the real account is monthly rate-limited)
curl -s -D /tmp/goproxy-live/chat-headers.txt -o /tmp/goproxy-live/chat-body.json \
     -w "chat: HTTP %{http_code}\n" \
     -X POST http://127.0.0.1:4880/v1/chat/completions \
     -H "Content-Type: application/json" \
     -d '{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}'

grep -i '^retry-after' /tmp/goproxy-live/chat-headers.txt
cat /tmp/goproxy-live/chat-body.json

kill $PID
```

Expected results:
- `models: HTTP 200`
- `chat: HTTP 429` with `retry-after: <seconds>` header and a
  `GoUsageLimitError` JSON body (passed through unchanged), because the real
  subscription is currently monthly rate-limited (resets 2026-08-25).

## Test fixtures

`testdata/` contains live-recorded upstream responses:
- `models.json` — public model catalog (26 models, fetched 2026-08-16)
- `usage.json` — real `/v1/usage` response (workspace/key scrubbed; none
  present in this payload)
- `golimit.json` + `golimit.headers.txt` — real `GoUsageLimitError` response
  (workspace scrubbed)
