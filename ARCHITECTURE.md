# GoProxy — OpenCode Go Subscription Proxy

> Multi-account manager + smart routing proxy for **OpenCode Go** subscriptions,
> with a system-tray desktop app (clock icon) showing live quotas and configuration.
> Configure opencode **once** → the proxy swaps/rotates your subscriptions behind it.

- **Status:** Design (v1)
- **Date:** 2026-08-16
- **Folder:** `go-proxy/`
- **Target platforms:** Windows, macOS, Linux

---

## 1. Goals & Non-Goals

### Goals
1. **One-time opencode setup.** opencode points at `http://127.0.0.1:<port>` once; everything else is managed by GoProxy.
2. **Multiple OpenCode Go subscriptions (accounts/API keys)** managed in one app.
3. **Live quota visibility:** per account show used %, remaining %, and reset time for the **5-hour (rolling)**, **weekly**, and **monthly** windows — in a popup opened from a tray (clock) icon.
4. **Automatic switching:** when an account reaches a configurable threshold (default **98%** in any window) or the upstream rejects with `GoUsageLimitError`, traffic moves to the next healthy account **transparently** (request retried on the next account).
5. **Per-model routing:** pin specific models to specific accounts with an ordered fallback chain; un-pinned models use the global ordered account list.
6. **Cross-platform single-user desktop app** (Windows/macOS/Linux) + single Go binary proxy core.
7. **Zero data collection.** Everything local. Keys stored in an AES-GCM encrypted JSON file.

### Non-Goals (v1)
- Other providers beyond OpenCode Go and Command Code (Zen credits-only,
  Anthropic/OpenAI direct keys, Copilot…) — the provider abstraction supports
  more later, but v1 handles OpenCode Go + Command Code accounts only.
- Multi-user / team use, remote access (the proxy binds to loopback only).
- Billing/cost reports beyond quota windows (nice-to-have later: per-model token accounting).

---

## 2. Investigation Findings (verified 2026-08-16 against the live API)

All facts below were empirically verified with a real subscription key.

### 2.1 OpenCode Go model & endpoints
| Concern | Fact |
|---|---|
| Base URL | `https://opencode.ai/zen/go` |
| Model catalog | `GET /v1/models` — public (no auth needed), OpenAI list format |
| OpenAI **Responses** API | `POST /v1/responses` → models: `grok-4.5`, `gpt-5.6-luna` |
| OpenAI **Chat Completions** API | `POST /v1/chat/completions` → `glm-5.1/5.2/5.3`, `kimi-k3`, `kimi-k2.7-code`, `kimi-k2.6`, `deepseek-v4-pro`, `deepseek-v4-flash`, `mimo-v2.5(-pro)`, `hy3` |
| Anthropic **Messages** API | `POST /v1/messages` → `minimax-m3/m2.7/m2.5`, `qwen3.8-max`, `qwen3.7-max`, `qwen3.7-plus`, `qwen3.6-plus` |
| Auth for Responses / Chat / models / usage | `Authorization: Bearer <key>` |
| Auth for Messages (Anthropic-style) | `x-api-key: <key>` + `anthropic-version: 2023-06-01` (Bearer is **rejected** with `401 AuthError "Missing API key."`) |
| Model IDs in opencode | `opencode-go/<model-id>` |

The live catalog currently also contains models not in docs (`glm-5`, `kimi-k2.5`) and docs state the list changes — **the proxy must fetch the catalog dynamically, never hardcode models.**

### 2.2 Quotas (from docs + verified)
- Subscription: $10/month (first month $5). One Go subscription per workspace member.
- Limits are **dollar-denominated usage**: **$12 per 5-hour rolling window**, **$30 per week**, **$60 per month** (converted to tokens per model price).
- When a limit is hit you can still use free models (none on Go list) or enable "Use balance" fallback to Zen credits (account-side setting, not our concern).

### 2.3 Official usage API (key discovery)
```
GET https://opencode.ai/zen/go/v1/usage
Authorization: Bearer <key>
→ 200
```
```json
{
  "usage": {
    "rolling": { "status": "ok",           "percent": 0,   "resetsAt": "2026-08-16T16:47:46.782Z" },
    "weekly":  { "status": "ok",           "percent": 0,   "resetsAt": "2026-08-17T00:00:00.782Z" },
    "monthly": { "status": "rate-limited", "percent": 100, "resetsAt": "2026-08-25T12:53:38.782Z" }
  }
}
```
- `status` ∈ `"ok" | "rate-limited"`
- `percent` 0–100 — **this is the source of truth for used quota**
- `resetsAt` — exact reset timestamp (UTC ISO-8601) → countdowns + cooldown scheduling
- This is the primary quota source; local token accounting is a secondary estimator only (Section 7.3).

### 2.4 Quota-exhausted error (verified, identical across all 3 API formats)
```
HTTP/2 429
retry-after: 781600
content-type: text/plain;charset=UTF-8   (body is still JSON!)

{
  "type": "error",
  "error": {
    "type": "GoUsageLimitError",
    "message": "Monthly usage limit reached. Resets in 9 days. To continue using this model now, enable usage from your available balance: https://opencode.ai/workspace/wrk_…/go"
  },
  "metadata": { "workspace": "wrk_…", "limitName": "monthly" }
}
```
Machine-readable handles for the proxy:
- `error.type == "GoUsageLimitError"` → account exhausted → fail over
- `retry-after` header (seconds) and `resetsAt` from `/usage` → exact cooldown end
- `metadata.limitName` ∈ `monthly | weekly | rolling(?)` → which window tripped
- `metadata.workspace` → displayable account identity

Other known upstream errors: `401 {"error":{"type":"AuthError","message":"Missing API key."}}` (bad auth), 5xx (upstream flake).

---

## 3. Solution Shape

```
┌────────────────────────────── Desktop machine ──────────────────────────────┐
│                                                                              │
│   opencode (TUI/CLI)                                                         │
│     provider.opencode-go.baseURL → http://127.0.0.1:4880  (configured once)  │
│              │                                                               │
│              ▼  /v1/responses, /v1/chat/completions, /v1/messages, /v1/models│
│   ┌──────────────────────────────────────────────┐                           │
│   │  goproxy core (Go binary)                    │        HTTPS              │
│   │  • routing + failover                        │ ───────────────► opencode.ai/zen/go
│   │  • auth rewriting (Bearer ↔ x-api-key)       │   account key A, B, C…   │
│   │  • quota poller (GET /v1/usage per account)  │                           │
│   │  • local admin API (REST + SSE) on 127.0.0.1 │                           │
│   └──────────────▲───────────────────────────────┘                           │
│                  │ spawn as sidecar + REST/SSE                               │
│   ┌──────────────┴──────────────────────────────┐                            │
│   │  GoProxy app (Flutter desktop)              │                            │
│   │  • tray/clock icon (tray_manager)           │                            │
│   │  • popup window near tray (window_manager)  │                            │
│   │  • dashboard, accounts, routing, settings   │                            │
│   └─────────────────────────────────────────────┘                            │
└──────────────────────────────────────────────────────────────────────────────┘
```

### Why this split
- **Go core**: streaming SSE pass-through, connection handling, schedulers — Go's sweet spot; one static binary, no runtime needed.
- **Flutter app**: required UI framework. Flutter is not suitable to *be* the proxy (Dart HTTP streaming + tray life-cycle is fragile), so it embeds the core as a **sidecar**: the Flutter app starts/stops the core process and talks to it over loopback REST + Server-Sent-Events.
- The core also runs standalone (headless) — useful for servers and for testing without the UI.

### Alternatives considered
| Option | Verdict |
|---|---|
| Wails v2 (Go + WebView) | Best single-binary tray UX, but user chose Flutter. |
| Fyne (pure Go) | Weaker styling, no rich progress-bar dashboards. |
| Flutter-only (Dart proxy in isolate) | SSE streaming proxy + tray life-cycle in Dart is risky; rejected. |

---

## 4. Repository Layout

```
go-proxy/
├── ARCHITECTURE.md            # this file
├── core/                      # Go proxy core (module: github.com/<user>/goproxy-core)
│   ├── cmd/goproxyd/main.go   # daemon entry (proxy + admin API)
│   ├── internal/
│   │   ├── config/            # encrypted JSON config load/save/migrate
│   │   ├── accounts/          # account registry, keyring-lite (encryption)
│   │   ├── quota/             # usage poller, window state machine
│   │   ├── router/            # eligibility, pinning, fallback chains, cooldowns
│   │   ├── proxy/             # HTTP handlers, streaming tee, auth rewrite, retry
│   │   ├── upstream/          # opencode.ai/zen/go client (models/usage/inference)
│   │   ├── admin/             # REST API + SSE for the UI
│   │   └── store/             # state persistence (requests log, snapshots)
│   └── testdata/              # recorded upstream fixtures
├── app/                       # Flutter desktop app (goproxy_app)
│   ├── lib/
│   │   ├── core/              # api_client (REST+SSE), sidecar manager, models
│   │   ├── features/
│   │   │   ├── dashboard/     # quota cards, live updates
│   │   │   ├── accounts/      # CRUD, ordering, test button
│   │   │   ├── routing/       # model pinning UI
│   │   │   └── settings/      # port, threshold, polling, autostart
│   │   ├── tray/              # tray icon + menu, popup positioning
│   │   └── main.dart
│   ├── windows/ macos/ linux/ # platform runners
│   └── assets/icon/           # clock icon set (+ state-tinted variants)
├── packaging/                 # NSIS/wix, .app scripts, .deb/AppImage, autostart
└── scripts/
```

Tech choices:
- **Go ≥ 1.22**, stdlib `net/http` + `httputil` only where helpful; no heavy frameworks. `github.com/99designs/keyring` NOT used (per decision: encrypted file instead of OS keychain). Encryption: `x/crypto/argon2` (KDF) + `crypto/aes` GCM.
- **Flutter ≥ 3.24 desktop**: `tray_manager` (tray icon Win/mac/Linux), `window_manager` (frameless popup placement), `flutter_riverpod` (state), `dio` (REST), `eventsource`-style SSE client, `intl` (countdowns). Optional `package_info_plus`, `launch_at_startup`.

---

## 5. Proxy Core — Detailed Design

### 5.1 Listener & paths
- Binds `127.0.0.1:4880` (configurable; constant-time check that port is free; UI shows error + suggests next port).
- Optional `proxy.token`: if set, requests from opencode must carry it as the API key; mismatch → `401`. Default: accept any key (loopback-only listener; opencode already stores a real-looking key).

| Incoming path | Handler |
|---|---|
| `GET /v1/models` | Serve cached upstream catalog (refresh: every 24h + on-demand via admin API) |
| `POST /v1/responses` | Route → upstream `.../v1/responses` (Bearer) |
| `POST /v1/chat/completions` | Route → upstream `.../v1/chat/completions` (Bearer) |
| `POST /v1/messages` | Route → upstream `.../v1/messages` (`x-api-key` + ensure `anthropic-version`) |
| `/healthz` | `{status, activeAccounts, proxyVersion}` |
| anything else | Pass-through to upstream base with selected account (future-proof) |

### 5.2 Request lifecycle
```
opencode request
  → parse body (buffer; agent requests are small-to-medium JSON; cap 32 MB)
  → extract model ID (body.model; Responses API: body.model too)
  → router.Pick(model):
      candidates = pinned chain for model, else global ordered accounts
      eligible   = candidates where:
                     enabled
                     AND healthy (not in cooldown)
                     AND all windows percent < switchThreshold (default 0.98)
      if none eligible:
         if some candidates merely over-threshold but not hard-limited → use first of those ("best effort", upstream decides)
         else → synthesize 429 GoUsageLimitError back to opencode with
                retry-after = earliest resetsAt across candidates   [never silently drop]
  → rewrite auth header for target endpoint format
  → forward (context timeout: none for streaming; response headers timeout 120s)
  → if pre-stream error:
        GoUsageLimitError      → mark window exhausted (resetsAt from retry-after), retry next account (max = #accounts)
        401 AuthError          → mark account invalid, retry next, surface in UI
        429 other / 5xx        → retry next account up to maxRetries=2 per class, else return error as-is
  → after first byte sent upstream → pure byte-pipe (Flush every chunk), no more retries
  → on completion: record outcome (model, account, latency, status, usage if parseable) → store + SSE event
```

Streaming pass-through requirements: `http.Flusher`, disable response buffering, copy `content-type` (incl. `text/event-stream`), preserve `retry-after` etc. when passing errors through.

### 5.3 Router rules
```jsonc
// global order (drag-reorder in UI)
"accounts": [ {id}, {id}, … ]          // priority order

// per-model pinning (optional)
"routing": [
  { "model": "kimi-k3",        "chain": ["acct-work", "acct-personal"] },
  { "model": "qwen3.8-max",    "chain": ["acct-personal"] },
  { "model": "*",              "chain": ["acct-a", "acct-b", "acct-c"] }   // default = global order
]
```
- Resolution: exact model match → wildcard `*` → global order.
- **Switch threshold** (user decision): an account is skipped once **any** window ≥ 98% (`switchThreshold: 0.98`, configurable 0.50–1.00). Hard-limited accounts (status `rate-limited` or `GoUsageLimitError` seen) are in cooldown until that window's `resetsAt`.
- Concurrency-safe picker (atomic snapshot of state); no per-request locks on the data path.

### 5.4 Quota poller
- Per enabled account: `GET /v1/usage` every `pollInterval` (default 60 s; 15 s while UI connected via SSE; immediate re-poll after any `GoUsageLimitError`).
- Exponential backoff on poll failures (max 10 min), jittered so accounts don't poll in lockstep.
- State transitions: `unknown → ok → near-limit (≥ threshold) → rate-limited → ok` (on reset). Emit SSE events + tray state recomputation on every transition.
- Persist last-known state so tray/dashboard shows sensible data before first poll completes.

### 5.5 Secondary estimator (optional, default ON, display-only)
Between polls, estimate consumption locally: parse `usage` objects from responses (Responses: `usage.input_tokens/output_tokens/cached_tokens`; Chat: same-ish; Messages: `usage.input_tokens/output_tokens/cache_creation_input_tokens/cache_read_input_tokens`) and apply the built-in per-model price table (Section 12). Shown as "~$X.XX since last poll" — never used for routing decisions (server `/usage` percent is authoritative).

### 5.6 Admin API (loopback, for UI)
Base: `http://127.0.0.1:4881` (separate port; token-authenticated with a session token generated at core start and passed to the spawned app via stdin/env — the app is the sole legitimate client).

| Method & path | Purpose |
|---|---|
| `GET /api/state` | full snapshot: accounts(±keys), quotas, routing, settings, recent requests |
| `GET /api/events` | SSE stream: `quota.updated`, `account.state`, `request.done`, `route.changed`, `config.changed` |
| `GET/POST/PUT/DELETE /api/accounts` | CRUD (create validates key via `GET /v1/usage` probe) |
| `POST /api/accounts/{id}/test` | live probe: usage + tiny catalog fetch |
| `PUT /api/accounts/order` | reorder priority |
| `GET/PUT /api/routing` | pinning rules |
| `GET/PUT /api/settings` | port, threshold, pollInterval, autostart flag |
| `GET /api/requests` | last N proxied requests (model, account, status, latency, tokens) |
| `POST /api/actions/recheck` | force poll all accounts now |

### 5.7 Persistence
- `config.json.enc` — accounts (names, keys, enabled), routing, settings. AES-256-GCM, key = Argon2id(password, salt). Password flow on first launch (Section 9.5). Location: `%APPDATA%/GoProxy` / `~/Library/Application Support/GoProxy` / `~/.config/goproxy`.
- `state.json` — last quota snapshot, cooldowns (non-secret; survives restarts so tray is instantly correct).
- `requests.log` (JSONL, ring-buffered, max 5 MB) — recent request history for the UI.

---

## 6. Flutter App — Detailed Design

### 6.1 Tray behavior (the clock icon)
- Icon: clock glyph. **State tinting**: green = ≥1 account healthy; amber = all healthy accounts ≥ threshold; red = all rate-limited (overlay badge + count of healthy accounts on hover tooltip).
- Tooltip: `GoProxy — 2/3 accounts healthy · next reset in 3h 12m`.
- **Left-click → toggle popup window** anchored near the tray icon (platform-specific corner logic; `window_manager` frameless, always-on-top while open, closes on focus loss). Right-click → native menu: *Show dashboard*, *Active account: X → switch submenu*, *Re-check quotas*, *Pause routing* (kill-switch: stop proxying), *Quit*.

### 6.2 Popup UI (single window, 4 tabs, ~900×640)

**Tab 1 — Dashboard (default)**
```
┌──────────────────────────────────────────────────────────────────────┐
│ GoProxy              ● Proxy running :4880      [Re-check] [Settings]│
├──────────────────────────────────────────────────────────────────────┤
│  ACCOUNT: Work (wrk_01KY…)                          [active ●]  ⋮   │
│  5-hour   ▓▓▓▓▓▓▓░░░░░░░░░░░░░  43%  ($5.2/$12)   resets 2h 40m    │
│  Weekly   ▓▓▓▓░░░░░░░░░░░░░░░░  26%  ($7.8/$30)   resets Mon 00:00 │
│  Monthly  ▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓░░░░░  92%  ($55/$60)    resets Aug 25    │
│  Models: kimi-k3 → this · qwen3.8-max → this · +17 via global order │
├──────────────────────────────────────────────────────────────────────┤
│  ACCOUNT: Personal (wrk_02AB…)              [rate-limited ⛔]   ⋮   │
│  Monthly  ▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓ 100%               resets in 9 d   │
├──────────────────────────────────────────────────────────────────────┤
│  Live: 14:22:03 kimi-k3 → Work ✓ 2.1s · 1,204 tk                    │
└──────────────────────────────────────────────────────────────────────┘
```
- One card per account; three quota bars (5h / weekly / monthly) with %, $-of-$ where estimable, and reset countdown.
- Color semantics per bar: <80% green, 80–98% amber, ≥98%/rate-limited red.
- "Active" badge = account the router currently prefers for un-pinned models; manual override via ⋮ menu (*Make preferred*, *Pause*, *Re-check*).
- Bottom live line = last request (stream from SSE), click → full request log list.

**Tab 2 — Accounts**: list w/ drag-reorder (priority); add wizard: *Name → paste API key → Test connection (shows workspace ID + current usage) → Save*; edit/delete; masked keys `sk_…abcd` with reveal toggle.

**Tab 3 — Routing**: table `model | chain`. Model list = live catalog (`/v1/models`) + current pins. Edit a row → ordered multi-select of accounts. Shows which protocol each model uses (chip: `responses` / `chat` / `messages`).

**Tab 4 — Settings**: proxy port, switch threshold slider (default 98%), poll interval, launch-at-login toggle, change config password, export/import config, pause-routing kill switch, core version + logs link.

### 6.3 Sidecar lifecycle
- App start → spawn `goproxyd` (bundled alongside executable; path resolved per-platform) with `--admin-token <generated>` on stdin. Health-check loop; crash-restart with backoff; app quit → core quit (graceful, `SIGTERM`/`GenerateConsoleCtrlEvent`), optional "keep core running" setting.
- If launched a second time: focus existing instance (single-instance lock).

### 6.4 State management
Riverpod controllers mirroring admin API; SSE reduces into `AsyncValue` states; optimistic writes for CRUD; reconnect-with-backoff for SSE (full resync via `GET /api/state` on reconnect).

---

## 7. Failover & Edge Cases

| Case | Behavior |
|---|---|
| Account ≥ 98% in any window | Skipped by picker (threshold), unless no other candidate exists |
| `GoUsageLimitError` received | Retry same request on next account immediately (transparent to opencode); offending window set to rate-limited until `resetsAt` (from `retry-after` or `/usage`) |
| All accounts limited | Return `429 GoUsageLimitError` to opencode with `retry-after` = earliest reset; dashboard red; tray red + optional desktop notification |
| 401 on an account mid-selection | Mark `invalid` (UI warns), skip, try next |
| 5xx / network error | Retry next account (≤2 extra attempts), then surface original error |
| Stream breaks mid-flight | Pass error through (cannot retry safely); logged |
| Config password forgotten | Reset file (accounts lost) — documented; keys also live only there |
| Core port busy | Bind fails → admin API reports → UI suggests port+1 |
| Clock skew | Use upstream `resetsAt` as-is; never compute resets locally |
| Concurrent burst at window reset | Poller re-checks on first post-reset request; picker allows "best effort" attempts |

---

## 8. Security

- Proxy binds **127.0.0.1 only**; admin port too. No LAN exposure.
- Config encrypted at rest: Argon2id(password) → AES-256-GCM; salt + nonce stored alongside; password never persisted. Unlock on app start; core re-encrypts nothing at runtime (keys held in memory only).
- Admin API needs per-launch token (handoff via stdin), so other local processes can't steer your keys.
- Keys logged never; request log stores model/latency/status only (prompt bodies never persisted).
- TLS to upstream only (system trust store).

---

## 9. One-time opencode Setup (what the user runs once)

The app generates and shows this snippet (copy-paste into `~/.config/opencode/opencode.json`):

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "opencode-go": {
      "options": {
        "baseURL": "http://127.0.0.1:4880"   // ← the only change, forever
      }
    }
  }
}
```
The key stored via `/connect` → `OpenCode Go` stays as-is (the proxy accepts it). Swapping subscriptions = editing accounts in the GoProxy popup; opencode is never touched again. **Validated 2026-08-17 with opencode 1.18.18:** the built-in `opencode-go` provider DOES honor `provider.opencode-go.options.baseURL` — with the snippet above in an isolated config, `opencode run -m opencode-go/deepseek-v4-flash` routed through `http://127.0.0.1:4880` (proxy request log recorded the call) and surfaced the proxy's synthesized `GoUsageLimitError` as a clean `AI_APICallError` ("All Go subscription accounts are at their usage limit."). Plan B (custom `opencode-go-proxy` provider with `npm: "@ai-sdk/openai"` / `openai-compatible`) is not needed.

---

## 10. Cross-platform Packaging & Autostart

| OS | Artifact | Autostart |
|---|---|---|
| Windows | MSIX or NSIS installer; WebView-free (Flutter Windows embedder). Tray via Win32 Shell_NotifyIcon (tray_manager). | `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` (launch_at_startup) |
| macOS | `.app` in DMG, ad-hoc signed (notarization optional later). Tray via NSStatusItem. | Login Items |
| Linux | `.deb` + AppImage. Tray via libappindicator/StatusNotifier (needs `libayatana-appindicator`); Flutter Linux GTK shell. | `~/.config/autostart/goproxy.desktop` |

CI: GitHub Actions matrix (windows-latest, macos-latest, ubuntu-latest) → build core (`go build -trimpath`) + Flutter bundles; core unit tests + golden tests on recorded upstream fixtures.

---

## 11. Testing Strategy

1. **Recorded fixtures** of real upstream responses (models list, usage JSON, GoUsageLimitError incl. headers) → `httptest` mock Zen server for deterministic core tests.
2. Core unit tests: picker eligibility/threshold/cooldown logic; auth rewrite per endpoint; retry state machine; SSE fan-out; config encrypt/decrypt round-trip.
3. Integration: run core against mock upstream with 3 fake accounts; script scenarios (monthly-limit on #1 → verify transparent retry on #2 and cooldown timestamps).
4. E2E smoke with **real opencode** against the proxy with the user's real (currently monthly-limited!) account as fixture-in-production: opencode request → expected clean failover error.
5. Flutter widget tests for quota bars/countdowns; manual matrix test on Win/mac/Linux for tray anchor positioning.

---

## 12. Built-in Price Table (for estimator only; from official docs)

Per-1M-tokens USD; `U` = monthly usage allowance embedded per model:

| Model | In | Out | CacheRead | CacheWrite | U |
|---|---|---|---|---|---|
| Grok 4.5 | 2.00 | 6.00 | 0.30 | – | $15 |
| GPT 5.6 Luna ≤272K | 0.20 | 1.20 | 0.02 | 0.25 | $15 |
| GPT 5.6 Luna >272K | 0.40 | 1.80 | 0.04 | 0.50 | $15 |
| GLM-5.3 | 1.40 | 4.40 | 0.26 | – | $15 |
| GLM-5.2 / 5.1 | 1.40 | 4.40 | 0.26 | – | $60 |
| Kimi K3 | 3.00 | 15.00 | 0.30 | – | $15 |
| Kimi K2.7 Code / K2.6 | 0.95 | 4.00 | 0.19/0.16 | – | $60 |
| MiMo V2.5 | 0.14 | 0.28 | 0.0028 | – | $60 |
| MiMo V2.5 Pro | 0.435 | 0.87 | 0.003625 | – | $15 |
| MiniMax M3 | 0.30 | 1.20 | 0.06 | – | $60 |
| MiniMax M2.7 / M2.5 | 0.30 | 1.20 | 0.06 | 0.375 | $60 |
| Qwen3.8 Max | 2.00 | 6.00 | 0.25 | 2.50 | $15 |
| Qwen3.7 Max | 2.50 | 7.50 | 0.50 | 3.125 | $60 |
| Qwen3.7 Plus ≤256K | 0.40 | 1.60 | 0.04 | 0.50 | $60 |
| Qwen3.6 Plus ≤256K | 0.50 | 3.00 | 0.05 | 0.625 | $60 |
| DeepSeek V4 Pro | 0.435 | 0.87 | 0.003625 | – | $15 |
| DeepSeek V4 Flash | 0.14 | 0.28 | 0.0028 | – | $60 |
| Hy3 | 0.14 | 0.58 | 0.035 | – | $60 |

(>context-threshold tiers and future models: table is a config-shipped JSON, updatable without release; estimator is never authoritative — Section 5.5.)

---

## 13. Milestones

| # | Deliverable | Exit criteria |
|---|---|---|
| M1 | Core skeleton: config, accounts, `/v1/models` + chat-completions pass-through, Bearer rewrite | opencode works through proxy with 1 account |
| M2 | Quota poller + all 3 endpoint formats + auth rewrite incl. `x-api-key` | full model set works |
| M3 | Router: threshold, pins+chains, transparent retry on `GoUsageLimitError`, cooldowns via `retry-after` | scripted failover passes |
| M4 | Admin API + SSE + encrypted config | UI backend complete |
| M5 | Flutter app: tray + popup + dashboard + accounts CRUD | manual walkthrough on Linux |
| M6 | Routing & settings tabs, request log, notifications | feature-complete |
| M7 | Packaging (Win/mac/Linux), autostart, CI, docs | installers produced |
| M8 | Command Code provider: gateway wire conversion, credits-based usage polling, provider picker in the app | verified end-to-end against the live gateway |

---

## 15. Command Code provider (M8)

### 15.1 What it is

A second account provider alongside OpenCode Go. Accounts carry
`provider: "opencode" | "commandcode"` (default `opencode`; additive and
backward-compatible). Command Code accounts talk to `api.commandcode.ai`
instead of `opencode.ai/zen/go`; the proxy converts the OpenAI
`chat.completions` wire format to the gateway's `/alpha/generate` envelope and
the gateway NDJSON response back to OpenAI SSE, so opencode needs no extra
plugin or proxy (the conversion logic ports
`commandcode-proxy/convert_reverse.py`).

### 15.2 Usage model (credits + dollar windows)

The gateway exposes `GET /alpha/billing/credits` (verified live):

| Gateway field | Mapped to | Notes |
|---|---|---|
| `windowLimits.fiveHour.{used,cap,exceeded,resetAt}` | `quota.Window.Rolling` | dollar-denominated, percent = used/cap |
| `windowLimits.weekly.{...}` | `quota.Window.Weekly` | same |
| `credits.{monthly,purchased,free}Credits`, `belowThreshold` | `quota.Window.Monthly` | percent 0 + status "ok" while credits remain; "rate-limited"/100 when exhausted or below threshold |

The fiveHour/weekly windows carry the real routing signal; the monthly window
is a coarse credit-exhaustion flag (the credits response has no monthly cap).

### 15.3 Inference path

- `/v1/chat/completions` + pass-through route to Command Code accounts.
- Request: OpenAI body → gateway envelope (`config`/`memory`/`taste`/`skills`/
  `permissionMode`/`threadId`/`mode:"agent"`/`params`), stable `threadId`
  derived from the conversation seed (model + system + first user turn) so the
  gateway's prompt-prefix cache engages across turns.
- Headers: `Authorization: Bearer`, `User-Agent: cli`,
  `x-command-code-version: 1.14.1` (required, else `upgrade_required`),
  `x-cli-environment: prod`, `x-session-id`.
- Response: gateway NDJSON → OpenAI SSE chunks; usage from the `finish` event's
  `totalUsage` mapped to `prompt_tokens`/`completion_tokens` (+
  `prompt_tokens_details.cached_tokens`); always terminates with `data: [DONE]`.
- Errors: 401 → `AuthError` (account marked invalid); "insufficient credits" /
  429 → `GoUsageLimitError` (account cooldown + transparent failover).

### 15.4 Model availability

Command Code models are probed at account-add/test time: each catalog slug is
sent to `/alpha/generate` (`max_tokens: 1`, stream) and counts as available
only when the stream contains a `finish` event (200-with-error streams are
filtered). Available models are exposed as `commandcode/<slug>` so opencode
model ids read e.g. `commandcode/deepseek/deepseek-v4-flash`.



---

## 14. Open Questions (non-blocking; defaults chosen above)

1. Default port `4880`/admin `4881` acceptable?
2. App display name "GoProxy" + clock icon confirmed?
3. When **all** accounts are limited, should we also offer routing to Zen *free* models as emergency fallback (future v1.1)?
4. Desktop notification on account switch / all-limited: on by default? (assumed yes)
5. Keep request log including token counts after 7 days? (assumed rolling 5 MB ring, no long-term retention)
