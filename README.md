# GoProxy — OpenCode Go + Command Code Proxy

Multi-account manager + smart routing proxy for **OpenCode Go** subscriptions
**and Command Code** accounts, with a system-tray desktop app (clock icon)
showing live quotas and configuration. Configure opencode **once** → the proxy
swaps/rotates your subscriptions behind it.

- **Core:** Go daemon (`goproxyd`) — loopback proxy, quota poller, admin
  REST/SSE API, encrypted config. See [ARCHITECTURE.md](ARCHITECTURE.md) and
  [core/RUNBOOK.md](core/RUNBOOK.md).
- **App:** Flutter desktop app (Windows/macOS/Linux) — tray icon, quota
  dashboard, accounts/routing/settings. Spawns the core as a sidecar.
- **Providers:** each account selects **OpenCode Go** (`opencode.ai/zen/go`,
  Bearer / x-api-key endpoints) or **Command Code** (`api.commandcode.ai`,
  gateway wire format converted to OpenAI chat.completions). Routing,
  failover, cooldowns and quota polling work identically for both.
- **Security:** binds loopback only; keys encrypted at rest
  (Argon2id → AES-256-GCM); per-launch admin token handed to the app via
  stdin; prompts never logged. See §8 of ARCHITECTURE.md.

## Repo layout

```
go-proxy/
├── ARCHITECTURE.md        # full design doc (features, API, security, milestones)
├── core/                  # Go proxy core (module github.com/goproxy/goproxy-core)
│   ├── cmd/goproxyd/      # daemon entry (proxy + admin API)
│   ├── internal/          # config, accounts, quota, router, proxy, upstream, admin, store
│   └── RUNBOOK.md         # build, run headless, admin API reference, live smoke test
├── app/                   # Flutter desktop app (goproxy_app)
│   └── lib/               # api_client (REST+SSE), sidecar manager, tray, features
├── packaging/             # .deb/AppImage (linux), .app/DMG (macos), NSIS (windows)
├── .github/workflows/     # CI matrix (windows/macos/ubuntu) — build, test, artifacts
└── Makefile               # convenience targets (core, app, linux-deb, clean)
```

## Quickstart

Requirements: Go ≥ 1.22, Flutter ≥ 3.24 (desktop).

### 1. Build the core

```bash
cd core
go build -o goproxyd ./cmd/goproxyd
go test ./... && go vet ./...
```

### 2. Run the daemon (headless)

```bash
cd core
./goproxyd --config ~/.config/goproxy/config.json \
           --data-dir ~/.config/goproxy \
           --admin-token my-session-token
```

First run creates a default config with zero accounts; add accounts via the
admin API or the desktop app. Pass `--password <passphrase>` to store the
config encrypted (see core/RUNBOOK.md). The daemon binds `127.0.0.1:4880`
(proxy) and `127.0.0.1:4881` (admin API).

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

Add a **Command Code** account in the app's Accounts tab (or via the admin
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

### 4. Desktop app

```bash
cd app
flutter pub get
flutter run -d linux    # or -d macos / -d windows
```

The app spawns the core as a **sidecar**: it resolves `goproxyd` from
`GOPROXY_CORE_BIN` (env override), next to the app executable (release
bundles), or `../core/` (dev layout), passes a fresh admin token on stdin,
health-checks `/healthz` + `/api/state`, and restarts it with backoff on
crash. See `app/lib/core/sidecar_manager.dart`.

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

Keys are masked (`sk_…abcd`) unless `?showKeys=1`. The proxy port itself
(`/v1/models`, `/v1/responses`, `/v1/chat/completions`, `/v1/messages`,
`/healthz`) is the opencode-facing surface.

## Security notes

- Proxy and admin API bind **127.0.0.1 only**; no LAN exposure.
- Config encrypted at rest: Argon2id(password) → AES-256-GCM; password never
  persisted; keys held in memory only. Forgetting the password means
  recreating the file (accounts lost).
- Admin API requires a per-launch session token (handoff via stdin), so other
  local processes can't steer your keys.
- Keys and prompt bodies are never logged; request log stores
  model/latency/status only.
- TLS to upstream only (system trust store).

## Testing

- **Core:** unit tests on recorded upstream fixtures (`core/testdata/`) via
  `httptest` — picker eligibility/threshold/cooldowns, auth rewrite per
  endpoint, retry state machine, SSE fan-out, config encrypt/decrypt.
  `cd core && go test ./... && go vet ./...`
- **App:** widget tests for quota bars/countdowns/settings.
  `cd app && flutter analyze && flutter test`
- **CI:** `.github/workflows/ci.yml` runs the above on
  windows-latest/macos-latest/ubuntu-latest, builds release bundles with the
  core sidecar embedded, and produces the Linux `.deb`.

## Milestones

| # | Deliverable | Status |
|---|---|---|
| M1 | Core skeleton: config, accounts, `/v1/models` + chat pass-through, Bearer rewrite | done |
| M2 | Quota poller + all 3 endpoint formats + auth rewrite incl. `x-api-key` | done |
| M3 | Router: threshold, pins+chains, transparent retry, cooldowns | done |
| M4 | Admin API + SSE + encrypted config | done |
| M5 | Flutter app: tray + popup + dashboard + accounts CRUD | done |
| M6 | Routing & settings tabs, request log, notifications | done |
| M7 | Packaging (Win/mac/Linux), autostart, CI, docs | done |
| M8 | Command Code provider: gateway conversion, credits-based usage, provider picker in the app | done |

## Packaging

See `packaging/` for platform installers:

- **Linux:** `packaging/linux/build-deb.sh` → `.deb` (also builds the
  AppImage via `build-appimage.sh`, best-effort). Autostart:
  `~/.config/autostart/goproxy.desktop` (the app writes this from Settings).
- **macOS:** `packaging/macos/build-macos.sh` → ad-hoc-signed `.app` in a
  DMG (must run on macOS).
- **Windows:** `packaging/windows/build-windows.ps1` → release bundle +
  optional NSIS installer (must run on Windows).

The core binary is embedded next to the app executable in every bundle, so
the sidecar resolves without extra configuration.
