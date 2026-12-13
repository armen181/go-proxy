# GoProxy — AGENTS Guide

> Comprehensive guide for users, contributors, and coding agents. Covers
> the app's architecture, providers (OpenCode Go + Command Code GOAT),
> pricing, setup, and the screenshot capture workflow used for visual
> validation.

---

## 1. What This App Does

GoProxy is a **dual-provider local proxy + desktop manager** for AI-agent
billing:

- **OpenCode Go subscriptions** (at `opencode.ai/zen/go`) — the `$10/month`
  plan with per-model dollar caps ($12 / 5-hour rolling, $30 / week,
  $60 / month).
- **Command Code GOAT accounts** (at `api.commandcode.ai`) — the GOAT plan
  described at `commandcode.ai/docs/plans/goat`: **$10/month for $70 of
  credits** with per-model monthly allowances ($70 / $60 / $47 / $33 / $30 /
  $20 — boosted where Command Code negotiated capacity). The plan's global
  monthly window is $70; per-model allowances can be lower (see §4).

You configure `opencode` **once** to point at the proxy
(`http://127.0.0.1:4880`), then manage accounts in the app. The **Go core**
daemon swaps/rotates subscriptions behind the proxy as quotas exhaust;
**opencode itself never re-configures**. Switching providers is done by
selecting the model — provider-scoped model ids (see §3) decide which upstream
account is used.

The Flutter **desktop app** spawns the Go core as a **sidecar** and surfaces
live quotas in a tray-anchored popup with a clock icon. It is single-user,
local-only: the proxy binds to **loopback only** (`127.0.0.1:4880` proxy,
`127.0.0.1:4881` admin API). Keys are encrypted at rest
(Argon2id → AES-256-GCM); prompts are never logged.

---

## 2. Architecture

```
┌────────────────────── Desktop machine ──────────────────────┐
│  opencode (TUI/CLI)                                         │
│   provider.*.baseURL → http://127.0.0.1:4880  (once)        │
│       │                                                     │
│       ▼  /v1/responses, /v1/chat/completions,               │
│          /v1/messages, /v1/models                           │
│  ┌─────────────────────────────┐         HTTPS              │
│  │ goproxy core (Go)            │ ──► opencode.ai/zen/go   │
│  │ • routing + transparent        │      (OpenCode accounts) │
│  │   failover (GoUsageLimitError) │                         │
│  │ • Command Code conversion      │ ──► api.commandcode.ai  │
│  │   (OpenAI → gateway envelope)  │      (GOAT accounts)   │
│  │ • auth rewriting (Bearer /      │                         │
│  │   x-api-key + version header) │                         │
│  │ • quota poller (provider-aware)│                         │
│  │ • admin REST + SSE on           │                         │
│  │   127.0.0.1:4881                 │                         │
│  └──────────▲──────────────────────┘                         │
│             │ spawn as sidecar + REST/SSE                    │
│  ┌──────────┴──────────────────┐                             │
│  │ Flutter desktop app          │                             │
│  │  tray • dashboard • accounts │                             │
│  │  • routing • models •        │                             │
│  │  settings • request log      │                             │
│  └─────────────────────────────┘                             │
└─────────────────────────────────────────────────────────────┘
```

### Entry points

| Layer | Path | Purpose |
|---|---|---|
| **Daemon** | `goproxyd` | Proxy + poller + admin API |
| **App shell** | `app/lib/main.dart` | Single-instance lock, window/tray lifecycle, sidecar handoff |
| **Pricing docs** | `commandcode.ai/docs/plans/goat` | GOAT per-model pricing, monthly allowances |

---

## 3. Providers & Model Namespace

| Concern | OpenCode Go | Command Code GOAT |
|---|---|---|
| **Base URL** | `https://opencode.ai/zen/go` | `https://api.commandcode.ai` |
| **Endpoints** | OpenAI Responses/Chat/Anthropic Messages (`/v1/*`); models via `GET /v1/models` (public) | Gateway `POST /alpha/generate` (converted) + usage `GET /alpha/billing/credits` & `GET /alpha/usage/summary` (for monthly spend), `POST /alpha/generate` for the catalog probe |
| **Auth** | `Authorization: Bearer <key>` (all except Messages: `x-api-key: <key>` + `anthropic-version: 2023-06-01`) | `Authorization: Bearer <key>` + `User-Agent: cli`, `x-command-code-version: 1.74.0` (required, else `upgrade_required`), `x-cli-environment: prod`, `x-session-id: <uuid-v4>` (stable per-session so prompt cache hits). Keys live in `~/.commandcode/auth.json` (written by `cmd login`); optional `COMMANDCODE_API_KEY` env. |
| **Model ids in opencode** | `opencode-go/<model-id>` | `commandcode/<gateway-slug>` (`commandcode/` stripped before upstream; see `proxy/proxy.go:normalizeModel`). Example: `deepseek/deepseek-v4-flash` (DeepSeek V4 Flash), `xai/grok-4.5`, `zai/glm-5.2`. |
| **Routing namespaces** | Bare ids (from the fixture/live `/v1/models`) | `commandcode/<gateway-slug>` |

A `config.Account` carries `provider: "opencode" | "commandcode"` (default `"opencode"` — additive, backward compatible; `config.Normalize()` / `config.Validate()`). The core's **Router** is provider-agnostic (routes by account id); **Registry** + **Poller** are provider-aware.

**Cross-provider model identity:** ids are considered the same model when their
*bare* names normalize to the same form: vendor prefix (after the last `/`)
stripped, lowercased, non-alphanumeric removed (`-`, space, `.`). So
`deepseek/deepseek-v4-flash` ≡ `deepseek-v4-flash` ≡ `DeepSeek V4 Flash` ≡
`GPT-5.6 Luna` ≡ `gpt-5.6-luna`.

Concretely:
- `xiaomi/mimo-v2.5` ≡ `mimo-v2.5`
- `alibaba/qwen-3.6-max-preview` ≡ `qwen3.6-plus` is **not** a match
  (different bare model)
- The Best Price view uses this normalized equivalence; see §5.3.

---

## 4. Pricing (GOAT focus — Page 1)

All figures are **per 1M tokens, USD**, sourced from
`commandcode.ai/docs/plans/goat` **(verified 2026-10-02)**. Peak-hour rates
(`Peak Input/Peak Output`) exist only for **DeepSeek V4 Flash/4.1/Pro**.

### 4.1 GOAT per-model price table (what the app's Command Code tab shows)

| Model (slug) | Input | Output | Cache Read | Cache Write | Monthly (credits) | Peak (In / Out) |
|---|---|---|---|---|---|---|
| `zai/glm-5.3` | $1.40 | $4.40 | $0.26 | — | **$20** | — |
| `google/gemini-3.7-flash` (+50% deal) | $0.75 | $3.75 | $0.075 | $0.04167 | **$40** | — |
| `xai/grok-4.6` | $2.00 | $6.00 | $0.50 | — | **$20** | — |
| `meta/muse-spark-1.2` | $1.25 | $4.25 | $0.15 | — | **$20** | — |
| `meta/muse-spark-1.2-contributor` | $0.10 | $0.20 | $0.002 | — | **$20** | — |
| `alibaba/qwen3.8-max` | $2.00 | $6.00 | $0.25 | $2.50 | **$20** | — |
| `deepseek/deepseek-v4-flash` | **$0.15** | **$0.60** | **$0.003** | — | **$60** | $0.30 / $1.20 |
| `deepseek/deepseek-v4.1-flash` | **$0.15** | **$0.60** | **$0.003** | — | **$60** | $0.30 / $1.20 |
| `thinkingmachines/inkling-small` | $0.50 | $1.20 | $0.10 | — | **$20** | — |
| `alibaba/qwen3.7-flash` | $0.03 | $0.13 | $0.006 | $0.038 | **$20** | — |
| `poolside/laguna-s-2.1-free` | Free | Free | Free | — | — | — |
| `thinkingmachines/inkling` | $1.00 | $4.05 | $0.17 | — | **$20** | — |
| `moonshotai/kimi-k3` | $3.00 | $15.00 | $0.30 | — | **$20** | — |
| `gpt-5.6-luna` | $0.20 | $1.20 | $0.02 | $0.25 | **$20** | — |
| `xai/grok-4.5` | $2.00 | $6.00 | $0.50 | — | **$20** | — |
| `tencent/hy3` | $0.14 | $0.58 | $0.035 | — | **$70** | — |
| `zai/glm-5.2-fast` | $3.00 | $10.25 | $0.50 | — | **$20** | — |
| `zai/glm-5.2` | $1.40 | $4.40 | $0.26 | — | **$70** | — |
| `moonshotai/kimi-k2.7-code-highspeed` | $1.90 | $8.00 | $0.38 | — | **$20** | — |
| `moonshotai/kimi-k2.7-code` | $0.95 | $4.00 | $0.19 | — | **$60** | — |
| `nvidia/nemotron-3-ultra-550b-a55b` | $0.60 | $2.40 | $0.12 | — | **$20** | — |
| `minimax/minimax-m3` | $0.30 | $1.20 | $0.06 | — | **$47** | — |
| `alibaba/qwen3.7-plus` | $0.40 | $1.60 | $0.08 | $0.50 | **$33** | — |
| `stepfun/step-3.7-flash` | $0.20 | $1.15 | $0.04 | — | **$20** | — |
| `xiaomi/mimo-v2.5` | $0.14 | $0.28 | $0.0028 | — | **$30** | — |
| `xiaomi/mimo-v2.5-pro` | $0.435 | $0.87 | $0.0036 | — | **$20** | — |
| `alibaba/qwen3.7-max` | $2.50 | $7.50 | $0.50 | $3.13 | **$33** | — |
| `stepfun/step-3.5-flash` | $0.10 | $0.30 | $0.02 | — | **$20** | — |
| `zai/glm-5.1` | $1.40 | $4.40 | $0.26 | — | **$20** | — |
| `minimax/minimax-m2.7` | $0.30 | $1.20 | $0.06 | — | **$20** | — |
| `alibaba/qwen-3.6-max-preview` | $1.30 | $7.80 | $0.26 | $1.63 | **$20** | — |
| `alibaba/qwen3.6-plus` | $0.50 | $3.00 | $0.10 | — | **$33** | — |
| `deepseek/deepseek-v4-pro` | **$0.66** | **$1.98** | **$0.022** | — | **$20** | $1.32 / $3.96 |
| `moonshotai/kimi-k2.6` | $0.95 | $4.00 | $0.16 | — | **$20** | — |
| `zai/glm-5` | $1.00 | $3.20 | $0.20 | — | **$20** | — |
| `moonshotai/kimi-k2.5` | $0.60 | $3.00 | $0.10 | — | **$20** | — |
| `minimax/minimax-m2.5` | $0.30 | $1.20 | $0.03 | — | **$20** | — |

*Laguna S 2.1 Free is billed $0 (free while capacity lasts). Some models
on GOAT carry discounted **deals** (already baked in: 50% off Gemini 3.7 Flash,
e.g. $1.50→$0.75). Newer models start at $20 credits. Credits vary by model
because they reflect negotiated capacity.*

### 4.2 Plan-level caps (identical across models)

**GOAT:** **$14** of usage per 5 hours, **$35** per 7 days, and **$70** per
month globally — regardless of which GOAT models are used (the per-model
monthly cap of $70 is not additional). Usage allowance applies to the monthly
budget only; extra pay-as-you-go credits cost real model prices, roll over and
never expire.

### 4.3 How the app maps this

- **OpenCode tab:** per-model caps come from the flat `PriceRow.U` in
  `config.DefaultPriceTable()` (pure `Input/Output/CacheRead/CacheWrite/U`);
  source data is stored as config JSON (updatable without a release) and is
  merged with the on-the-fly **Docs catalog** (proxied tiers scraped from
  opencode docs). display-only prices are estimator data; **upstream
  `/v1/usage` percent is always authoritative for routing.**
- **Command Code tab:** per-model caps come from the **GOAT plan** (above);
  source is the **GOAT catalog** in `core/internal/upstream/command_goat.go`
  (`goatCatalog`), exposed over the admin API via `GET /api/state →
  commandCatalog` (slug, display name, per-1M prices, `monthly` allowance,
  `peakInput/peakOutput` for DeepSeek). The Command Code tab reads from
  `AppState.commandCatalog`, not from the model protocol map.
- **Best Price tab:** joins the two datasets by **normalized model name**
  (§3) — `deepseek/deepseek-v4-flash` ≡ `deepseek-v4-flash` ≡
  `DeepSeek V4 Flash`. Each shared row carries **both** providers' prices
  side by side (dual view: one line per metric, the winner bolded, the loser
  struck-through), and a per-row **OC/CC winner badge**. The winner is chosen
  by **per-1M `input+output` price (lower wins)**, tie-broken by the higher
  **monthly** allowance. Models on only one provider render with a single price.

---

## 5. Features & Workflows

### 5.1 Dashboard

Shows live usage gauges (5-hour rolling, weekly, monthly — each with
`status`/`percent`/`resetsAt`), effective allowances, and the current routing
target. Proxied request events are persisted as a 5 MB ring buffer
(`store/requests.log`, JSONL) and streamed live; the dashboard derives prompt,
completion, and cache token totals via a JSON-extracted token usage parser.

### 5.2 Accounts

Enriched records (movement, health, cooldown, etc.) in addition to the raw
`config.Account` triple `{Name, Key, Enabled}` plus `Provider`. Each
line links to a **per-provider status endpoint**:

- **OpenCode** — `GET /v1/usage`: `{rolling, weekly, monthly}` windows with
  `status` / `percent` / `resetsAt`.
- **Command Code** — `GET /alpha/billing/credits` (`credits` + windowed usage
  status) *and* (when available) `GET /alpha/billing/subscriptions` or the
  live page for the GOAT credits limit, decoded in
  `core/internal/upstream/command.go`.
- **Open-Design** — the Coding Plan allowance is on a **separate control
  plane** (`https://amr-api.open-design.ai`, key `vela_ctrl_…`), not the model
  plane (`amr-link…`, key `sk-amr-…`). Per-account `config.Account.ControlKey`
  (or the `--open-design-control-api-key` / `OD_CONTROL_TOKEN` fallback) is read
  by `upstream/open_design_control.go`: `workspaces/current` →
  `billing/preflight` (`codingPlan.windows[]`: 18000s/604800s, credits,
  `resetsAt`, `eligible`, `balanceUsd`) → `billing/summary` (tier/period).
  The reading is **advisory/display-only** (`quota.Usage.Advisory`): shown in
  the dashboard's 5h/7d gauges and tier/balance line, never used for routing,
  cooldowns or demotions. No control key ⇒ quota unsupported and **no billing
  request** (never fall back to the runtime key).

Accounts are fully validated (proper keys, live endpoint checks) before the
proxy will let them serve traffic. Usage fetching errors are parsed as
`GoUsageLimitError` (or the `upgrade_required` 400 shape for Command Code via
`ParseCommandError`) and surfaced as **cooldown kicks**.

### 5.3 Quota & Polling

- Three windows (`rolling`/`weekly`/`monthly`) map to the plan-level caps
  (`$12/$30/$60` OpenCode; `$14/$35/$70` Command Code — see §4). Display
  rendering uses `effectiveAllowance` so Command Code windows show the **US
  caps from `allowance`/`quota.Window.Allowance`**, not the OpenCode defaults;
  see `app/lib/core/models.dart:QuotaWindow.effectiveAllowance`,
  `core/internal/upstream/command.go:commandWindow`, and
  `app/lib/features/dashboard/dashboard_tab.dart`.
- State values come from **authoritative upstream percent** (or via
  `quota.Window` staleness heuristics) — price-tier `estimateTokensToUSD`
  is purely cosmetic.
- For Command Code GOAT, the monthly credit allowance (`$70/60/47/…` per
  §4.1) is stored as `ModelPrice.u` / `CommandCatalogEntry.monthly` and
  contributes to the **Best Price winner decision** (see §5.4).

### 5.4 Models Pricing & "Best Price" (M8 — Page 1)

The app's **Models** pane has three views governed by `models_tab.dart:PriceView`:

| View | Source | What it shows |
|---|---|---|
| **Best Price** | Both | **Unified**: shared models (on both catalogs, per normalized-name match) come first (one row, **both providers stacked** — winner bolded, loser struck-through, OC/CC badge), then OpenCode-only, then CommandCode-only |
| **OpenCode Go** | `GET /v1/models`, `config/DefaultPriceTable`, Docs catalog | Full OpenCode price table (bare ids). AI SDK package available. |
| **Command Code** | `GET /api/state → commandCatalog` (also probed via `GET /alpha/billing/...` when a Command Code account is active) | Full command catalog (gateway slugs + GOAT prices). SDK package omitted for commandcode. |

The **Best Price** comparison is:
- `cheaper := cheaperPerToken(a, b)` — lower `input+output` wins.
- tie-breaker: higher monthly allowance (`u` / `monthly`) wins.
- Trend notes: DeepSeek V4 Flash/Pro **peak** rates (`PeakInput`/`PeakOutput`)
  are stored on the GOAT entries and rendered on the rows (see
  `core/internal/upstream/command_goat.go`).

Behavior: within each group (shared / provider-only), rows are **sorted by
normalized display name**, so the two single-provider tabs line up row-for-row
when comparing prices for the same model.

### 5.5 Push-to-talk dictation (tray)

The tray (`core/cmd/goproxy-tray`) hosts a push-to-talk dictation feature:

- **Shortcut detection** — `internal/stt/keymon` reads `/dev/input/event*`
  (evdev) directly and matches the configured combination (default `ALT+Shift_L`).
  This works on Wayland without the compositor/portal, but needs read access
  to the input devices: a udev rule
  (`KERNEL=="event*", SUBSYSTEM=="input", ENV{ID_INPUT_KEYBOARD}=="1", TAG+="uaccess"`)
  or `usermod -aG input`. When access is missing the tray shows a
  "Keyboard access denied" item that copies the fix command.
  Injected-input devices (ydotoold) are ignored, keys are tracked per device
  and cleared when a device vanishes, and a watchdog force-releases when a
  held keyboard goes silent — so a dropped release cannot leave PTT stuck.
  The `Shortcut:` menu item captures a new combination (Esc cancels).
  `internal/stt/hotkey` is a GlobalShortcuts-portal alternative backend,
  currently unwired.
- **Capture** — `internal/stt/capture` drives `parec`/`pw-record`/`arecord`
  for 16 kHz mono s16le PCM; the Microphone menu selects the source
  (`capture.Sources()` parses `pactl -f json list sources`).
- **STT** — `internal/stt/google` ports the esp32s3-voice-assistant engine:
  batch `POST /speech-api/v2/recognize` (NDJSON, highest-confidence
  transcript) and the full-duplex streaming pair (4-byte length-prefixed
  protobuf `SpeechRecognitionEvent` frames) for live interims. FLAC encoding
  is `internal/stt/flacenc` (verbatim frames, validated with the `flac` CLI).
  `FinalSource` picks the authoritative final: `batch` (default, more
  accurate for Armenian) or `stream`.
- **Delivery** — `internal/stt/output`: clipboard (`wl-copy`), paste-based
  typing via `ydotool` (Ctrl+V or Shift+Insert; `wtype` is used when the
  compositor supports the virtual-keyboard protocol), `notify-send` for
  errors. Transcripts are never logged.
- **State machine** — `internal/stt/ptt` serializes Start/Stop/Cancel on a
  worker goroutine; settings persist in `~/.config/goproxy/tray.json`
  (`internal/stt/settings`, full locale list, Armenian first).

Live tests (hit the real service/desktop, opt-in):

```bash
# STT over a directory of 16 kHz mono WAV recordings (batch + streaming)
GOPROXY_STT_LIVE=1 GOPROXY_STT_SAMPLES_DIR=/path/to/wavs \
  go test ./internal/stt/google -run TestLiveSamples -v -timeout 5m
# Same samples through the whole PTT pipeline (capture -> STT -> delivery)
GOPROXY_STT_LIVE=1 GOPROXY_STT_SAMPLES_DIR=/path/to/wavs \
  go test ./internal/stt/ptt -run TestLiveSamplePipeline -v -timeout 5m
# One raw sample end to end, plus streaming interims
GOPROXY_STT_LIVE=1 GOPROXY_STT_RAW=/path/to/16k-mono-s16le.raw \
  go test ./internal/stt/ptt -run 'TestLiveEndToEnd|TestLiveStreamInterim' -v -timeout 2m
# evdev shortcut detection and real ydotool paste injection (keycodes read back)
GOPROXY_KEYMON_TEST=1 GOPROXY_TYPING_TEST=1 go test ./internal/stt/keymon \
  -run 'TestLiveYdotool|TestLivePasteInjection' -v
```

---

## 6. App Bootstrap & Lifecycle

`app/lib/main.dart` orchestrates the entire runtime:

0. **`windowManager.ensureInitialized()`** + single-instance guard
   (`core/instance_lock.dart` on `${effectiveDataDir}/goproxy.lock`, with a
   best-effort `windowManager.show/focus` on the already-running instance).
1. **`ProviderContainer`** + **`TrayController`** set-up.
2. **`windowManager.setTitle('GoProxy')`** / `setSize(900×640)` /
   `setMinimumSize`.
3. **`GoproxyApp`** — a **`RepaintBoundary`**-wrapped `MaterialApp`
   (`_shotKey`) so the **dev screenshot workflow** (see §7) can capture the
   full widget tree (including dialogs/overlays).

Quit path: stop the sidecar, dispose tray, release the lock, `destroy()` the
window (with a timed fallback).

The **opencode-side plugins** live in `.opencode/` (`planner-plugin.json`,
`plugins/planner.ts`, `plugins/vision-delegation.ts`, `agent/*.md`): an
auto-refreshing config registry, vision-language delegation, plus agent
prompt and planner routing.

---

## 7. Screenshots (Headless + Local)

`app/lib/core/dev_screenshots.dart:DevScreenshotter` is a **headless/CI
verification** channel, not a production feature — until `GOPROXY_SCREENSHOT_DIR`
is set it is inert.

- The **Flutter test** capture path (no desktop needed) renders `ModelsTab`
  with a fixed `AppState` in a controlled harness, loads the real
  `DejaVuSans.ttf` font via `FontLoader` (otherwise the Ahem test font renders
  every glyph as an opaque block), wraps content in a `RepaintBoundary`, and
  calls `RenderRepaintBoundary.toImage(pixelRatio: 1.5)` → PNG via
  `ui.ImageByteFormat.png` inside `tester.runAsync(...)`:

  ```dart
  // Load the real font so text renders readably (used in models_tab_test.dart
  // via a dedicated harness test).
  Future<void> _shot(WidgetTester tester, String name) async {
    await tester.runAsync(() async {
      final boundary = tester.renderObject<RenderRepaintBoundary>(
          find.byType(RepaintBoundary).first);
      final image = await boundary.toImage(pixelRatio: 1.5);
      final bytes = await image.toByteData(format: ui.ImageByteFormat.png);
      File('/tmp/opencode-screenshots/go-proxy-10sjhwc/$name.png')
          .writeAsBytesSync(bytes!.buffer.asUint8List());
    });
  }
  ```

  This was used to generate `models_best.png`, `models_opencode.png`, and
  `models_commandcode.png` for **vision validation** (the surface renders the
  real pricing data fed to the tables). The screenshots live
  temporarily in `/tmp/opencode-screenshots/` and are dropped on reboot —
  `$OPENCODE_SCREENSHOT_DIR` remains **unset** so a normal app run does not
  emit them.

- The **planner plugin** also emits images: it watches
  `$TMPDIR/opencode-screenshots/<project-slug>/` (per
  `.opencode/plugins/planner.ts:SCREENSHOTS_ROOT = $TMPDIR/opencode-screenshots`
  and the project-slug-hash `base-<hash>`), detects new `*.png`s from agent
  runs, ingests an inline image (`convertImageToPngBlobWithBase64`) and
  forwards a **`noReply:true`** `promptAsync` up to the parent
  (main) session so the rendered image surfaces without jumping into the
  subagent session. The `VISION_GATED` system block (injected for vision-less
  models) says "you cannot read images, delegate to `vision` via `task` with
  `subagent_type: vision`".

- The **daemon** notices the dir via `.opencode/plugins/vision-delegation.ts`
  (the path-member of the plugin SDK's `sidecar.env` hook): it appends
  `OPENCODE_SCREENSHOT_DIR=$TMPDIR/opencode-screenshots/<project-slug>`
  so agents know where to put captures.

- **Manual desktop capture**: because the app runs **native Wayland** (KDE
  Plasma `WAYLAND_DISPLAY=wayland-0`), an X11 grab (`ffmpeg -f x11grab` on
  `:0` or `magick x:`) produces a black 1920×1080 frame. To capture the live
  UI, either run the bundle with the X11 backend
  (`GDK_BACKEND=x11 DISPLAY=:0 ... ./goproxy_app`) or use a Wayland
  compositor screenshot (`grim`/`slurp` — not always installed; the Flutter
  test path above is recommended).

### Verifying pricing visually

The vision workflow used in M8: provider toggle captures were taken with the
test harness (no desktop required). Recommended manual check after rebuilding:

- Launch `app/build/linux/x64/debug/bundle/goproxy_app` locally.
- Switch Models → Best Price | OpenCode Go | Command Code — confirm GLM-5,
  GLM-5.1/5.2/5.3, GPT-5.6 Luna, DeepSeek V4 Flash, Grok 4.5, etc. line up in the
  same order across the two provider tabs and appear as one dual-price row in
  Best Price.

---

## 8. Developer Entry Points

### 8.1 `goproxyd` (the core)

| Area | Path | Notes |
|---|---|---|
| **Daemon wiring** | `core/cmd/goproxyd/main.go` | Loopback listeners, wiring (`--upstream`, `--commandcode-upstream`), graceful shutdown, `saveState` persistence |
| **Config + crypto** | `core/internal/config/{config,crypto,prices}.go` (+ `command_goat.go`'s GOAT pricing in `core/internal/upstream/command_goat.go`) | Encrypted-at-rest `config.json`, per-model price table, effective-limit derivation |
| **Accounts** | `core/internal/accounts/accounts.go` | Provider-aware registry (CRUD + single-instance lock); snapshot for tray reload |
| **Quota & poller** | `core/internal/quota/quota.go` + `poller.go` | Percent/allowance/status, provider-plural poller loop |
| **Proxy + router** | `core/internal/proxy/{proxy,route,events,usage}.go` + `core/internal/router/*.go` | Path routing, `normalizeModel` (strips `opencode-go/` + `commandcode/`), transparent retry state machine (retries up to 2, per-window cooldown via `quotaWindowName`) |
| **Upstreams** | `core/internal/upstream/client.go` + `command.go` + `command_goat.go` + `convert.go` + `errors.go` | Dual providers: OpenCode Go vs Command Code GOAT gateway + wire conversion; pricing/allowance caps included in the stream |
| **Docs scraper** | `core/internal/upstream/docs.go` | Model catalog + price tiers from the upstream docs — live scraping with a 4h cache |
| **Admin** | `core/internal/admin/{admin,routes}.go` | REST + SSE; token-gated admin API; `/_snapshot`, `/routing`, `/port` |
| **Store** | `core/internal/store/store.go` + `cmd/goproxyd/main.go:saveState` | JSONL `requests.log` (5 MB ring); non-secret `state.json` (persisted on every state transition + on every successful quota poll) |
| **Test data** | `core/testdata/{models,usage,golimit,go-docs.html}` | Recorded upstream fixtures for deterministic tests |

### 8.2 `goproxy_app` (the desktop app)

| Area | Path |
|---|---|
| **App bootstrap** | `app/lib/main.dart` (shell), `app/lib/tray/*` |
| **Admin API** | `app/lib/core/sidecar_manager.dart` (`Ports`, `SidecarManager`, health probe on `/api/state` + `/healthz`), `api_client.dart` (`AdminApiClient` — REST + SSE `SseClient`) |
| **History + state** | `app/lib/core/models.dart` (`AppState`, `AccountView`, `WindowName`/`QuotaWindow`/`AccountQuota`, `normalizeModelName`, `ProviderKind`) |
| **Routing/UI** | `app/lib/features/{dashboard,accounts,routing,settings,models}/` |
| **UI wiring** | `app/lib/widgets/quota_bar.dart`, `protocol_chip.dart`, `app/lib/core/providers.dart` (`stateProvider`) |
| **Tests** | `app/test/{models_test,models_tab_test,best_price_real_test,quota_and_format_test,accounts_wizard_test,...}` |

---

## 9. Networking Contract (the only public surface)

- **Opencode-facing ports** (the daemon): `POST /v1/responses`,
  `POST /v1/chat/completions`, `POST /v1/messages`, `GET /v1/models`,
  `GET /v1/usage`, `GET /healthz`. Body caps: 32 MB.
- **Admin ports** (the app): `GET /api/state` → the core's state snapshot;
  `GET /api/events` → SSE fan-out (account transitions, routing, config);
  CRUD on `POST/PUT/DELETE /api/accounts`; pinning via `POST/PUT /api/routing`;
  settings via `GET/PUT /api/settings`; live request trace `GET /api/requests`;
  async polls `POST /api/actions/recheck` + docs refresh
  `POST /api/actions/refresh-models`. Bearer-token authenticated.

---

## 10. TOTOs & Non-Goals (v1)

- See **`ARCHITECTURE.md` §14** for the open questions (port defaults, tray icon,
  routing pause, etc.).
- Providers beyond **OpenCode Go + Command Code GOAT** are explicitly
  non-goals for v1; the provider abstraction supports more later.
- The CLI-native `/alpha/generate` is **inverted** inside `goproxyd` so that
  the standard OpenAI chat shape survives through `opencode` — the TUI and CLI
  continue to present the `commandcode/` model id, and every local path
  (quota checks, store, SSE) stays provider-keyed via the account's
  `ProviderKind` + `normalizeModelName`-aware routing.

