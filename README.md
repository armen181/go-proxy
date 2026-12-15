# GoProxy — OpenCode Go + Command Code Proxy

Multi-account manager + smart routing proxy for **OpenCode Go** subscriptions
**and Command Code** accounts, with a web UI showing live quotas and
configuration. Configure opencode **once** → the proxy swaps/rotates your
subscriptions behind it.

- **Core:** Go daemon (`goproxyd`) — loopback proxy, quota poller, admin
  REST/SSE API, encrypted config, **embedded web UI** (http://127.0.0.1:4881/).
  See [ARCHITECTURE.md](ARCHITECTURE.md) and [core/RUNBOOK.md](core/RUNBOOK.md).
- **Web UI:** vanilla-JS SPA embedded in the daemon (`core/internal/web`) —
  dashboard, accounts, routing, settings, models, request log. No desktop app
  or browser extension required; open `http://127.0.0.1:4881/` in any browser.
- **Providers:** each account selects **OpenCode Go** (`opencode.ai/zen/go`,
  Bearer / x-api-key endpoints) or **Command Code** (`api.commandcode.ai`,
  gateway wire format converted to OpenAI chat.completions). Routing,
  failover, cooldowns and quota polling work identically for both.
- **Security:** binds loopback only; keys encrypted at rest
  (Argon2id → AES-256-GCM); loopback-admin token + web UI username/password;
  prompts never logged. See §8 of ARCHITECTURE.md.

## Repo layout

```
go-proxy/
├── ARCHITECTURE.md        # full design doc (features, API, security, milestones)
├── core/                  # Go proxy core (module github.com/goproxy/goproxy-core)
│   ├── cmd/goproxyd/      # daemon entry (proxy + admin API + embedded web UI)
│   ├── internal/          # config, accounts, quota, router, proxy, upstream, admin, web, store
│   └── RUNBOOK.md         # build, run headless, admin API reference, live smoke test
├── goproxy.sh             # service script — start/stop/restart/status/logs/build
├── packaging/             # .deb/AppImage (linux)
├── .github/workflows/     # CI matrix (windows/macos/ubuntu) — core build/test/artifacts
└── Makefile               # convenience targets (core, core-test, linux-deb, clean)
```

## Quickstart

Requirements: Go ≥ 1.22.

### 1. Build

```bash
export PATH=/home/armen/.local/opt/go/bin:$PATH   # if go is not on PATH
# Or with the helper script which builds if needed:
./goproxy.sh build
# Direct:
cd core && go build -trimpath -ldflags '-s -w' -o goproxyd ./cmd/goproxyd
go test ./... && go vet ./...
```

### 2. Run the daemon (web UI at http://127.0.0.1:4881/)

```bash
./goproxy.sh start        # build-if-needed, start in background, wait for /healthz
# open http://127.0.0.1:4881/ in a browser

./goproxy.sh status       # is it running? PID + uptime
./goproxy.sh logs         # tail the daemon log
./goproxy.sh stop         # graceful SIGTERM (SIGKILL fallback)
./goproxy.sh restart      # stop + start

# Direct run (no script, tokens passed explicitly):
cd core
./goproxyd --config ~/.config/goproxy/config.json \
           --data-dir ~/.config/goproxy \
           --admin-token my-session-token
```

First run creates a default config with zero accounts; add accounts in the
web UI (Accounts tab) or via the admin API. Pass `--password <passphrase>` to
store the config encrypted (see core/RUNBOOK.md). The daemon binds
`127.0.0.1:4880` (proxy) and `127.0.0.1:4881` (web UI + admin API). If the
service is already running, `./goproxy.sh start` restarts it cleanly
(stop-before-start).

### 3. Point opencode at the proxy

Add this to `~/.config/opencode/opencode.json` (the only change, forever):

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "opencode-go": {
      "options": {
        "baseURL": "http://127.0.0.1:4880"
      }
    }
  }
}
```

The proxy accepts the key opencode already stores via `/connect`, swaps
subscriptions behind it as quotas exhaust, and returns transparent failover.
See core/RUNBOOK.md for the live smoke test with a real key.

> **Validated 2026-08-17 (opencode 1.18.18):** the built-in `opencode-go`
> provider honors this `baseURL` override — `opencode run -m opencode-go/…`
> routes through the proxy (verified in the proxy request log), and the
> proxy's synthesized `GoUsageLimitError` surfaces as a clean
> `AI_APICallError` in opencode. See ARCHITECTURE.md §9.

### Using Command Code accounts

Add a **Command Code** account in the web UI's Accounts tab (or via the admin
API with `"provider": "commandcode"`). The key is your Command Code API key
(`~/.commandcode/auth.json` → `apiKey`). The proxy:

- validates it against `GET /alpha/billing/credits` on add/test;
- polls usage every `pollIntervalSec` (5-hour + weekly dollar windows, plus a
  credits-exhaustion flag) and routes/fails over like any other account;
- converts opencode's OpenAI `chat.completions` requests to the gateway
  `/alpha/generate` wire format and the gateway NDJSON response back to
  OpenAI SSE (with usage + `cached_tokens`), so you can use the Command Code
  models in opencode — no separate proxy/plugin needed.

Model ids are `commandcode/<gateway-slug>` (e.g.
`commandcode/deepseek/deepseek-v4-flash`). Command Code models are probed at
account-add time; only the models your plan can actually use are registered.

## Admin API (127.0.0.1:4881)

Authenticated with `Authorization: Bearer <admin-token>` (or `?token=`).

| Method & path | Purpose |
|---|---|
| `GET /api/state` | full snapshot: settings, routing, accounts(+quota/state/cooldowns), recent requests |
| `GET /api/events` | SSE stream: `quota.updated`, `account.state`, `request.done`, `route.changed`, `config.changed` |
| `GET/POST/PUT/DELETE /api/accounts` | CRUD (create validates key via the account provider's usage probe; body field `provider: "opencode"\|"commandcode"`) |
| `POST /api/accounts/{id}/test` | live probe: usage + catalog fetch for the account's provider |
| `PUT /api/accounts/order` | reorder priority |
| `GET/PUT /api/routing` | pinning rules + preferred account |
| `GET/PUT /api/settings` | ports, switch threshold (0.50–1.00), poll interval, autostart |
| `GET /api/requests` | last N proxied requests (model, account, status, latency, tokens) |
| `POST /api/actions/recheck` | force quota poll of all accounts now |
| `POST /api/actions/pause` / `resume` | routing kill-switch |

Keys are masked (`sk_…abcd`) unless `?showKeys=1`. The web UI itself lives at
`GET /` (SPA) and `GET /healthz`. The proxy port (`/v1/models`,
`/v1/responses`, `/v1/chat/completions`, `/v1/messages`, `/healthz`) is the
opencode-facing surface.

## Security notes

- Proxy and admin API bind **127.0.0.1 only**; no LAN exposure.
- Config encrypted at rest: Argon2id(password) → AES-256-GCM; password never
  persisted; keys held in memory only. Forgetting the password means
  recreating the file (accounts lost).
- Admin API requires a per-launch token; the web UI has its own
  username/password (`~/.config/goproxy/admin-credentials.json`).
- Keys are never logged. Request bodies (prompts) are stored only when
  *Capture request bodies* is enabled; stored bodies are always redacted and
  kept for `bodiesRetentionHours` (default 24). Turning capture off deletes
  the stored bodies. The request log stores model/latency/status only.
- TLS to upstream only (system trust store).

## Testing

- **Core:** unit tests on recorded upstream fixtures (`core/testdata/`) via
  `httptest` — picker eligibility/threshold/cooldowns, auth rewrite per
  endpoint, retry state machine, SSE fan-out, config encrypt/decrypt.
  `cd core && go test ./... && go vet ./...` (or `make core-test`).
- **CI:** `.github/workflows/ci.yml` runs the above on
  windows-latest/macos-latest/ubuntu-latest, uploads the daemon binary, and
  produces the Linux `.deb`.

## Milestones

| # | Deliverable | Status |
|---|---|---|
| M1 | Core skeleton: config, accounts, `/v1/models` + chat pass-through, Bearer rewrite | done |
| M2 | Quota poller + all 3 endpoint formats + auth rewrite incl. `x-api-key` | done |
| M3 | Router: threshold, pins+chains, transparent retry, cooldowns | done |
| M4 | Admin API + SSE + encrypted config | done |
| M5 | Tray + popup + dashboard + accounts CRUD (→ web UI) | done |
| M6 | Routing & settings tabs, request log, notifications | done |
| M7 | Packaging (Win/mac/Linux), autostart, CI, docs | done |
| M8 | Command Code provider: gateway conversion, credits-based usage, provider picker | done |

## Packaging

See `packaging/` for platform installers:

- **Linux:** `packaging/linux/build-deb.sh` → `.deb` (also builds the
  AppImage via `build-appimage.sh`, best-effort). Autostart:
  `~/.config/autostart/goproxy.desktop` (desktop entry for the daemon).

## Agent skills API

Any coding agent can discover GoProxy and configure itself with no human instructions:

- `GET http://127.0.0.1:4880/skills` — machine-readable skill index (JSON)
- `GET http://127.0.0.1:4880/skill.md` — the full Agent Skill document (markdown): base URL, auth,
  model-id rules, discovery, endpoint map, retry semantics
- `GET http://127.0.0.1:4880/llms.txt` — `llms.txt` pointer file

Model catalogs (with `context_length`, `max_output_tokens`, `vision`, and Command Code `pricing`):

- `GET http://127.0.0.1:4880/v1/models` — merged OpenCode + Command Code (scoped ids)
- `GET http://127.0.0.1:4880/opencode-go/v1/models` — OpenCode Go only (bare ids)
- `GET http://127.0.0.1:4880/commandcode/v1/models` — Command Code only (bare slugs)

The provider-scoped base URLs (`…/opencode-go/v1`, `…/commandcode/v1`) also serve the three
inference paths and pin routing to that provider, so each provider can get its own `baseURL` in a
client config. A no-`/v1` alias (`…/opencode-go/models`, `…/commandcode/models`, `/models`) is
served for legacy configs.

The documents are generated from live settings (ports, proxy-token state, model catalogs), so they
cannot go stale. They are intentionally fetchable without a proxy token — an agent needs to read
them to learn how to authenticate.
