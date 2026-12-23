# GoProxy — Web UI (Vanilla JS, daemon-served): Full Replacement Spec

> **Status:** superseded by the embedded web UI (`docs/adr/0001-web-ui-replaces-flutter.md`). References to Flutter are historical.

> Complete specification for replacing the Flutter desktop UI with a
> **vanilla HTML/CSS/JS single-page app** served by `goproxyd` itself on the
> existing admin port (4881). Same origin as `/api/*` → no CORS. Desktop app
> stays and coexists (same admin API). This doc is the working spec for the
> implementation; every section is written to be implemented as-is.
>
> Status: **proposed**. Decisions taken: vanilla JS (not Flutter web — no
> CanvasKit, no kIsWeb work, ~100 KB page vs 5 MB build); side-nav layout
> (modern dashboard feel, better than the current top chips); Material-3-like
> styling in CSS; hand-rolled SVG charts (no Chart.js dependency — the
> daemon must stay single-binary and offline); session auth + 3-failure /
> 10-minute lockout (no cookies — localStorage + Bearer/`?token=`).

---

## 0. Goals, constraints, and non-goals

### Goals
- One binary: `goproxyd` serves the web UI + the admin API on
  `127.0.0.1:4881` (same origin, no CORS, SSE works).
- Parity with the Flutter app's feature set (all 6 tabs + dialogs), with a
  modern animated dashboard.
- **Auth**: a login screen (admin token once), a session, and a lockout:
  **3 failed login attempts → 10-minute block** (server-side, so reloading
  the page can't bypass it).
- Feels like the current app: Material-3 look, smooth transitions, gauges,
  charts, live updates.

### Constraints
- **No new runtime dependencies.** Vanilla JS + CSS; the daemon serves the
  static files from `//go:embed all:web`. Hand-rolled SVG charts.
- **Loopback-only today.** The daemon binds `127.0.0.1` (admin 4881). Remote
  access = SSH tunnel / Tailscale on the client; the web UI is served on the
  same loopback port. (If we ever bind to LAN, the lockout + token flow
  already exist — but we don't need to design for it now.)
- **The desktop app keeps working.** Both UIs call the same admin API. The
  web UI never spawns processes, has no tray, no window manager, no native
  notifications — browsers own those.

### Non-goals
- No PWA/offline, no native install, no Web Notifications (native desktop
  app covers them). No multi-user login (single admin token). No CORS
  support (same-origin only). No OAuth.

---

## 1. Architecture

```
Browser ──► http://127.0.0.1:4881/
             │  (same origin: no CORS, no preflight)
             ├── GET /                       → web/ (embedded, index.html)
             ├── GET /assets/...             → embedded file server (MIME + cache headers)
             ├── POST /api/auth/login        → session (no cookie; in-memory server-side)
             ├── GET/PUT/POST/DELETE /api/*  → Bearer <session> (existing handlers)
             └── GET /api/events?token=…     → SSE (EventSource can't set headers)
```

- The **existing** `auth()` middleware (admin.go L119–137) is extended: a
  request may authenticate with **either** the admin token (unchanged —
  desktop app, scripts, curl) **or** a valid session token.
- The web app is a **single `index.html` + `styles.css` + `app.js`** (+ a
  tiny `icons.js` for inline SVG icons). No build step, no npm.
- `//go:embed all:web` + the SPA fallback from WEB_UI.md §3, plus gzip
  middleware and cache headers.

---

## 2. Auth: session + lockout (server-side)

### 2.1 Login flow
```
POST /api/auth/login  { "token": "<admin token>" }
```
- Success → `200 { "ok": true, "session": "<random 32-byte hex>", "expiresIn": 86400 }`
  and the server records the session in an in-memory map (id → expiry).
- Failure → `401 { "error": { "type": "AuthError", "message": "Invalid token." } }`
  and the failure is counted (see 2.3).
- The **admin token itself never leaves the server** after login (it is only
  compared; the session is what the browser holds).
- **Session TTL**: 24 h sliding? No — **24 h absolute** (simple; a user
  logging in once a day is fine). On expiry, the browser gets 401 → the app
  shows the login screen again. Configurable later if needed.
- The browser stores the session in `localStorage["goproxy.session"]` and
  sends it as `Authorization: Bearer <session>` on all `/api/*` calls and as
  `?token=<session>` on the SSE EventSource.

### 2.2 Lockout
- State kept per **client identity**: the server sets `Set-Cookie:
  gp_lock=<random id>` (HttpOnly, SameSite=Lax, Path=/; the cookie is **not**
  auth — it just ties the counter to a browser). On failure the server also
  returns the cookie (first request without one creates it).
- **3 consecutive failed attempts** (same `gp_lock` id) → the id is blocked
  for **10 minutes**.
- While blocked:
  - `POST /api/auth/login` returns `429 { "error": { "type":
    "RateLimitExceededError", "message": "Too many failed attempts. Try again
    in 10 minutes.", "retryAfterSecs": 600 } }` — **no token comparison even
    happens** (prevents timing/brute force).
  - A correct token does NOT reset the block (the block is per-client).
- Successful login resets the failure counter for that id.
- Lockout state is in-memory (a daemon restart clears it — acceptable).

### 2.3 Logout
```
POST /api/auth/logout   (Bearer <session>)
```
- Invalidates the session server-side; `200 { "ok": true }`. The browser
  deletes `localStorage["goproxy.session"]` and shows login.

### 2.4 Auth middleware change (admin.go `auth()`)
```go
tok := r.URL.Query().Get("token")
if tok == "" { tok = bearer(r.Header.Get("Authorization")) }
if s.opts.Token != "" && tok == s.opts.Token { next(w, r); return }      // admin token
if s.sessions.Valid(tok) { next(w, r); return }                          // session token
writeJSON(w, 401, ...)
```
- `/api/auth/*` routes are **not** behind `auth()`.
- **CSRF note**: no cookies used for auth → a malicious page cannot
  authenticate; the only cookie is the harmless lockout counter. This is why
  "just auth is enough" holds here.

---

## 3. Layout & design language (the modern dashboard)

### 3.1 App shell
```
┌────────┬──────────────────────────────────────────────┐
│  LOGO  │  topbar:  status dot · "Proxy running :4880" │
│ GoProxy│           search? · right: version · logout │
├────────┤──────────────────────────────────────────────┤
│  Nav   │                                              │
│  ● Dashboard  │           CONTENT (view)              │
│  ● Statistics │                                       │
│  ● Accounts   │                                       │
│  ● Routing    │                                       │
│  ● Settings   │                                       │
│  ● Models     │                                       │
├────────┤──────────────────────────────────────────────┤
│  core: │  footer/status strip: proxy port · admin port│
│ ● live │  · accounts healthy · next reset countdown   │
└────────┴──────────────────────────────────────────────┘
```

### 3.2 Side nav (replaces the top chips — per your "left side like most dashboards")
- Fixed 220 px rail; dark-slate gradient background (#0F172A → #1E293B) with
  a blue accent line; white active pill + ripple on hover/click.
- Icons (inline SVG): Dashboard grid, Statistics chart, Accounts users,
  Routing split, Settings gear, Models tag.
- Nav items animate: background slides via `transition: background 150ms
  ease`, active pill uses `::before` 3px accent bar.
- Bottom of rail: **core status** (green/amber/red dot + "core: live" or
  "core: unreachable" + version), then **Logout** button.
- **Collapse**: a hamburger at the top collapses the rail to 64 px
  (icons only) — CSS-only with a `.collapsed` class; preference in
  localStorage.

### 3.3 Topbar
- Status dot (pulsing when reconnecting SSE) + "Proxy running :4880" /
  "Routing paused" / "Core unreachable".
- Right: core version (`goproxyd v…`), a "Re-check" refresh button
  (`POST /api/actions/recheck`), and a **Live** pill showing SSE state
  (green "live" / amber "reconnecting…").

### 3.4 Design tokens (CSS custom properties)
```css
:root {
  --bg: #F9F9FF;            /* page */
  --surface: #FFFFFF;       /* cards */
  --surface-2: #F1F3F9;     /* wells, hover */
  --border: #E4E7F0;
  --primary: #1565C0;       /* seed (same as Flutter) */
  --primary-soft: #E8F0FB;
  --text: #1A2233;  --muted: #64748B;
  --green: #2E7D32; --amber: #B26A00; --red: #C62828; --blueGrey: #607D8B;
  --indigo: #3949AB; --teal: #00796B; --deepPurple: #5E35B1;
  --radius: 12px; --shadow: 0 1px 3px rgba(15,23,42,.08);
  --ease: cubic-bezier(.4,0,.2,1);
  --font: "Inter","Segoe UI",system-ui,sans-serif;
}
```
- **Font**: system stack (no webfont — offline, no extra asset).
- **Cards**: white surface, 12 px radius, 1 px border + soft shadow; hover
  lifts `translateY(-1px)` with 150 ms transition.

### 3.5 Motion
- **View transitions**: content fades+slides (`opacity 0→1`, `translateY(8px→0)`,
  200 ms `--ease`) when switching nav items.
- **Numbers**: count-up animation on KPI cards (small rAF tween, ~500 ms).
- **Progress bars**: width transition 400 ms `--ease`.
- **Toasts/snackbars**: slide up from bottom-right, auto-dismiss 4 s.
- **Modal dialogs**: scale-in (`transform: scale(.96)→1` + fade), 160 ms;
  backdrop `rgba(15,23,42,.45)`.
- **Reveal on data change**: when a view re-renders after an SSE refresh,
  rows animate in with a stagger (`animation: fadeUp 200ms both;
  animation-delay: calc(var(--i) * 20ms)`).
- `prefers-reduced-motion: reduce` → disable animations (accessibility).

---

## 4. Shared UI components (JS + CSS)

| Component | Notes |
|---|---|
| `Toast` | `toast(msg, type='info'\|'success'\|'error')` — slide-up, 4 s |
| `Modal` | `openModal(title, bodyEl, {actions})` — scale-in, backdrop click to close |
| `Confirm` | `confirmDialog(msg, {danger}) → Promise<bool>` |
| `Spinner` | inline SVG spinner for buttons (`.is-loading`) |
| `Badge` | colored pill: `badge(text, color)` — green/amber/red/blueGrey/indigo/teal/deepPurple |
| `Switch` | Material toggle (checkbox styled) |
| `Field` | labeled input/textarea with error state + validation message |
| `Select` | styled `<select>` with chevron |
| `EmptyState` | centered icon + text + optional action button |
| `ErrorState` | "Core not reachable" + Retry |
| `KPI` | value + label + icon + tint; count-up; click action (e.g. errors → log) |
| `Gauge` | SVG donut (percent) with arc animation (stroke-dashoffset transition) |
| `Sparkline` | tiny SVG polyline (last N requests) |
| `AreaChart` | stacked SVG area (input/output/cache) with hover tooltip + vertical cursor |
| `Copy` | `navigator.clipboard.writeText` + toast |
| `IconBtn` | icon button with ripple |

---

## 5. Data layer

### 5.1 `api.js`
```js
const api = {
  get(path, {query}={})  → fetch, Bearer, JSON
  put(path, body), post(path, body), patch, del
  text(path)            → raw text (metrics, bodies)
  eventSource(path)     → new EventSource(path + '?token=' + session)
}
```
- On **401** → clear session, show login, toast "Session expired".
- On network failure → surface "core unreachable" state (keep last good
  data).
- All calls return Promises; the app serializes a **single `AppState`** in
  JS (mirror of the wire `AppState`).

### 5.2 State + SSE (`state.js`)
- `getState()` → `GET /api/state` (full snapshot) → cache in a global
  `AppState` object.
- `GET /api/events?token=<session>` → `EventSource`.
  - On open → `getState()` full refresh.
  - `state` event → full replace.
  - `request.done` → prepend to `requests` (cap 50) — no full refetch.
  - `quota.updated`, `account.state`, `route.changed`, `config.changed`,
    `models.refreshed`, `all.limited`, unknown, reconnect (`resync`) →
    debounce 300 ms → `getState()`.
  - Reconnect: EventSource auto-reconnects; show "reconnecting…" pill while
    `readyState != OPEN`.
- **Notifications**: the web app shows a **toast** (not a system
  notification) for `account.state` rate-limited/invalid ("GoProxy: account
  limited — {name}") and `all.limited` ("All accounts limited").
- **Views subscribe** to AppState (a tiny pub/sub: `onState(fn)`), re-render
  their own DOM region. Views are idempotent (re-render on every state
  change; simple, no diffing needed at this scale).

### 5.3 Money + number formatting (`format.js`)
- `fmtMoney(x)`: `$15`, `$2.00`, `$0.0028` (4 decimals < $0.01), `—` for 0/NaN.
- `fmtCompact(n)`: `1.2K`, `3.4M`.
- `fmtTokens(t)`: `5.0K in / 2.1K out` compact.
- `fmtLatency(ms)`: `<1ms`, `123ms`, `2.1s`.
- `fmtCountdown(iso)`: `resets in 40m`, `resets in 2h 40m`, `resets Mon 00:00`,
  `resets now`, `resets soon` (epoch 0), and `9d`.
- `quotaLevel(percent, status)`: `<80 green · 80–98 amber · ≥98/rate-limited red`.

---

## 6. Views (the six tabs)

### 6.1 Dashboard (`#view-dashboard`)

**Header**: greeting + "Proxy running :4880" + **Re-check** + **Settings**.

**Account cards** — one per `state.accounts`, same semantics as Flutter:
- Card tint: red (rate-limited) / green (preferred) / neutral.
- Row: preferred star, name, provider badge (`Command Code` indigo,
  `OpenCode Go` teal), masked key, status badge (`active` green-filled /
  `rate-limited` red / `invalid key` red / `paused` grey / `near limit`
  amber / `ok` blueGrey).
- **3 gauges** (5-hour / Weekly / Monthly): SVG donut with percent, colored
  by `quotaLevel`; under each: `$X/$Y` estimate (percent/100 ×
  effectiveAllowance, `—` when percent ≤ 0) + countdown. Arc animates on
  update (stroke-dashoffset 500 ms).
- Routing summary line (same wording as Flutter: "Routes all un-pinned
  models (global order)" / "Pinned: … · default: global order").
- Kebab menu: Make preferred · Pause/Resume · Re-check.

**Live line** — the star of the dashboard:
- A single animated row (bolt icon + text):
  `{latency} · {model} → {accountName} ✓/✗ ({status}) · {tokens} · {cost} · {error}`
  with badges `mirror` / `replay` / `cache` inline. New entries slide in
  from the right; stale entries fade.
- Click → **Request log dialog** (560×420): list of `state.requests`, each
  row: ok/error icon, model → account, badges, `HH:mm:ss · status ·
  latency · tokens · cost · error`, **Replay** button when `captured && id`
  (calls `POST /api/requests/{id}/replay`, toast the result, refresh).

**Empty state**: "No accounts yet — add your first OpenCode Go key in the
Accounts tab."
**Error state**: "Core not reachable" + Retry.

### 6.2 Statistics (`#view-statistics`)

- Header: "Statistics (content-free · auto-refresh 2s)" + window
  `SegmentedButton` **1h | 24h | 7d | All** (re-fetch `/api/stats?hours=` on
  change + every 2 s while visible).
- **4 KPI cards**: Requests (blue), Tokens (teal, compact), Errors (red →
  opens Error log), Avg latency (amber).
- **Per user** card: rows sorted by requests desc; avatar (first letter
  circle), name, subtitle `{req} req · {tok} tok · {avg} avg · {err} errors ·
  {cost}/{budget}$/mo` (spend only when budget > 0), trailing `{N} models ›`.
  Click → **User usage dialog** (6.2.1).
- **Per model** card: rows sorted by tokens desc; bare model (after last
  `/`), subtitle `{req} req · {tok} tok (in X / out Y) · {avg} avg · {err}
  errors`, trailing provider label + `{tps} tok/s`.
- **Per user × model** card: user expandable groups; rows
  `{bare model} · {provider} · {req} req · {tok} tok · {tps} tok/s`.
- **Error log dialog**: non-2xx from `GET /api/requests?n=200`: `{model} ·
  {provider}`, timestamp, status, user, `{latency}ms`, error (up to 3 lines).

#### 6.2.1 User usage chart dialog
- Legend: Input blue `#1E88E5`, Output green `#43A047`, Cache amber `#FB8C00`.
- Model filter chips: "All models" + one per model in the series.
- Window 1h/24h/7d; fetch `GET /api/stats/timeseries?userId&model&hours&bucket=5m`.
- **Stacked area chart** (SVG, same colors; cache bottom → output → input),
  5 horizontal gridlines, x labels at first/middle/last bucket, hover →
  vertical cursor + tooltip (`HH:mm`, input/output/cache values). Animated
  reveal (opacity + path draw).

### 6.3 Accounts (`#view-accounts`)

**Toggle**: Providers | Users (segmented control).

#### Providers pane
- "Priority order (drag to reorder)" + **Add account**.
- Sortable list (HTML5 drag-and-drop; on drop → `PUT /api/accounts/order`).
- Row: drag handle, name, chips `command` indigo / `preferred` green /
  `rate-limited` red, masked key, `paused` / `invalid key` labels, eye →
  key dialog (`GET /api/state?showKeys=1`; masked when absent), kebab:
  Edit · Pause/Resume · Delete (confirm).
- **Add/Edit wizard** (modal, 5 steps with progress dots):
  1. **Provider**: radio cards "OpenCode Go (opencode.ai/zen/go)" /
     "Command Code (api.commandcode.ai)".
  2. **Name**.
  3. **API key** (obscured; edit keeps existing when blank).
  4. **Test** → button calls `POST /api/accounts/{id}/test` (edit) or probes
     the live upstream (new): shows `Key valid. Usage — 5h: X% · weekly: Y% ·
     monthly: Z%`.
  5. **Save** → `POST /api/accounts` or `PUT /api/accounts`.

#### Users pane
- "API users · {N} users" + **Add user** (name + monthly budget → POST →
  **one-time token dialog** with copy button + warning "save this now").
- Row: avatar, name, `disabled` chip, subtitle `never used | last seen {dt} ·
  created {dt} · budget ${X}/mo · rpm {rpm} · tpm {tpm} · only: {models} ·
  deny: {models}`.
- Kebab: Enable/Disable · Set budget (decimal, 0=unlimited) · Set rate
  limits (RPM + TPM integers) · Set model access (allowed/denied textareas,
  comma/space separated, denied wins) · Regenerate token (confirm →
  one-time token dialog) · Delete (confirm, "statistics stay in the log").

### 6.4 Routing (`#view-routing`)

> Replaced on 2026-12-23: see `docs/runbook.md` section 4a0. The text below describes the first version.

- Header: "Model routing (pin models to account chains)" + **Refresh
  catalog** (`POST /api/actions/refresh-models` → toast "Catalog refreshed:
  N models") + **Add rule**.
- Wildcard `* (default)` row always first; then specific rules sorted by
  model name. Each row: icon, model name, protocol chip (`responses` indigo
  / `messages` amber / `chat` blueGrey — from `state.modelProtocols`),
  subtitle `Default chain:`/`Chain:` + `{name} → {name} → …` (or "global
  account order"), edit + delete buttons.
- **Rule dialog**: model dropdown (from `state.models`; hidden for
  wildcard), "Ordered chain (checked, top = preferred)" — all accounts with
  checkbox + drag handles; Save disabled when chain empty → `PUT /api/routing`.
- Pause/resume switch in the header (reflects `state.routing.paused`).

### 6.5 Settings (`#view-settings`) — same sections as Flutter

- **Proxy**: port field (1–65535, "Requires a core restart") + monospace
  `"baseURL": "http://127.0.0.1:{port}"` hint with copy.
- **Quota**: "Re-check quotas"; poll interval select 15s/30s/60s/2min/5min. The
  switch threshold is on the Routing page.
- **Startup**: "Launch at login" switch (Linux autostart .desktop; on web
  this is a no-op for the browser but still controls the daemon setting —
  keep, since the daemon writes the file).
- **Notifications**: "Desktop notifications" — the daemon setting; note "Web
  UI shows in-app toasts instead". Keep the toggle (it controls the desktop
  app).
- **Response cache**: toggle + max MB field (min 1).
- **Request capture & mirroring**: capture toggle + max bodies MB; mirror
  toggle + account dropdown + model override + endpoint fields.
- **Webhook alerts**: URL field (empty = disabled), secret field (obscured;
  blank submit keeps current secret), event chips: All accounts limited ·
  Account state (limited/invalid) · Quota updated (state change) · Config
  changed.
- **Redaction**: toggle + replacement + patterns textarea (one regex/line;
  built-ins always apply).
- **Kill switch**: "Pause routing" red switch → `POST /api/actions/pause|resume`.
- **Backup**: Export config (no keys) · Export config with keys · Import
  config (`<input type=file>` → `POST /api/import/config` → resync) · Export
  request log · Export stats. Downloads via `window.location` or Blob
  download (filename `goproxy-config-{ms}.json` etc.).
- **Observability**: read-only "Metrics endpoint" field
  `http://127.0.0.1:{adminPort}{metricsPath}?token=<session>` + copy +
  monospace Prometheus scrape-config snippet.
- **Core**: `goproxyd v{version} · admin {port}`; "Data directory" — no
  xdg-open on web; show the path + copy instead.

All settings save via `PUT /api/settings` (full `AppSettings` JSON, same
preservation semantics as the Flutter app: empty webhookSecret keeps current,
absent proxyToken keeps current).

### 6.6 Models (`#view-models`)

> Replaced on 2026-12-23: see `docs/runbook.md` section 4a0. The text below describes the first version.

- Header: "Models & pricing · {N} models" + **Refresh catalog**; view
  toggle: **Best Price | OpenCode Go | Command Code**.
- **Sorting/grouping** (identical to Flutter): each view = shared
  (normalized-name matches) first then provider-only, both sorted by
  normalized name. Best Price = shared dual rows → open-only → cc-only.
- **Winner logic**: lower `input+output` wins; tie → higher monthly
  allowance; un-priced never wins.
- **Table columns**: Model (display name + `OC` teal / `CC` indigo winner
  badge + `N tiers` chip) · Input $/1M · Output $/1M · Cache $/1M (cache
  write in a title tooltip) · Monthly · How to configure (pinned → X, Y /
  global order (*) / global order, or "(no public pricing)").
- **Dual cells** (Best Price): OC on top, CC below; winner bold, loser
  struck-through grey; missing `—`.
- Single-provider cells: value + `peak ${price}` sub-line (DeepSeek peak).
- Row click → **Model detail dialog**:
  - Title: display name (CC catalog name → modelDisplayName map → raw id) +
    monospace id.
  - **Protocol & endpoints**: protocol chip + text + SDK package chip
    (`@ai-sdk/…`); "Local (this proxy)" `http://127.0.0.1:{port}/v1/{…}`;
    "Upstream (opencode.ai)" endpoint; LAN hint `http://{lan-ip}:{port}` when
    a non-loopback IPv4 is available (best-effort).
  - **Pricing**: docs tiers table (label/Default, in/out, cache read/write,
    "Peak" note "peak hours 01:00–04:00 & 06:00–10:00 UTC", emphasized
    "Monthly usage allowance") — else flat rows — else "No documented public
    pricing."
  - **How to configure**: selectable JSON block
    `{"provider":{"opencode-go":{"options":{"baseURL":"http://127.0.0.1:{port}"}}}}`
    + "Select model `opencode-go/{id}`".
  - **Routing**: pinned label + "Currently served by: {account}".

---

## 7. Server changes (Go)

### 7.1 Embed + SPA handler (new `core/internal/web/web.go`)
- `//go:embed all:web` → `fs.Sub` → `spaHandler()` per WEB_UI.md §3 (real
  file → `http.FileServer`; else `index.html`). Must NOT serve assets as
  `text/html` (the classic MIME bug).
- **Gzip middleware**: wrap the handler; gzip when the client accepts it and
  the path ends in `.js|.wasm|.json|.html|.css|.svg`; set
  `Vary: Accept-Encoding`. Cache the compressed bytes per file (the build is
  static) to avoid recompressing on every request.
- **Cache headers**: `index.html` → `no-cache`; scripts/js/wasm/json →
  `max-age=0`; images/fonts/css/svg → `max-age=3600`.
- **Mount**: `GET /` and `GET /assets/*` etc. on the admin mux — BEFORE the
  `/api/*` routes (prefix conflict is fine: `/api/` still wins by
  specificity; the SPA fallback only fires for non-`/api/` paths).
- The web build directory lives at `core/web/` (embedded) — the Flutter
  desktop app and the web app coexist: the desktop app never calls the web
  routes.

### 7.2 Sessions + lockout (new `core/internal/admin/session.go`)
```go
type sessionStore struct {
  mu sync.Mutex
  sessions map[string]time.Time   // token → expiry
  locks    map[string]*lockState  // cookie id → {fails, until}
}
```
- `POST /api/auth/login` — compare token (constant-time `subtle.ConstantTimeCompare`),
  create session (32 random bytes hex, 24 h TTL), return `{ok, session,
  expiresIn}`; reset the client's fail counter on success.
- `POST /api/auth/logout` — delete session.
- Lockout helpers: `checkLock(cookieID) (blocked bool, retryAfter)`,
  `recordFail(cookieID) (fails, blocked bool)`, `resetFails(cookieID)`.
- Wire into `auth()` (see 2.4).

### 7.3 State snapshot addition
- `/api/state` gains `"webAuth": { "loginRequired": true }` (informational;
  the web app can show the login screen even before calling login) — or
  simply have the web app always show login first. Keep it minimal: the web
  app always shows the login screen on first load; `/api/state` doesn't
  change.

### 7.4 Tests (Go)
- Login success/failure; session valid/invalid/expired; logout invalidates.
- Lockout: 3 fails → blocked (login returns 429 even with the right token);
  10-minute window; success resets; cookie ties the counter to the client.
- SPA handler: real file served with correct MIME + cache headers; unknown
  path → index.html; gzip on for js/wasm with `Vary`.
- Auth middleware accepts session OR admin token; `/api/auth/*` open.
- SSE `?token=<session>` works.

---

## 8. Web app files (all under `core/web/`)

```
core/web/
  index.html          # shell: nav rail, topbar, <main> per view, modals, toast
  styles.css          # tokens (§3.4), components, per-view styles, animations
  app.js              # boot, router, state, per-view renderers, event wiring
  api.js              # fetch wrapper + SSE
  state.js            # AppState cache + pub/sub + SSE handling
  format.js           # money/number/latency/countdown/level formatters
  charts.js           # Gauge, Sparkline, StackedAreaChart (SVG)
  icons.js            # inline SVG icon registry
  (no build step; no external libs)
```
- The Flutter app stays untouched. `app/` and `core/web/` are independent
  UIs for the same API.
- **Dev loop**: edit `core/web/`, rebuild the Go binary, refresh the
  browser. No hot reload (acceptable for a static page).

---

## 9. Build & release

- `make web` (new target): `flutter build web` NOT needed — nothing to
  build; just copy `core/web/*` (it IS the source of truth; embed it
  directly, no copy step needed).
- The Go binary embeds `core/web` via `//go:embed all:web` → single binary
  grows by the web dir size (~100 KB).
- Desktop app continues to build as today.

---

## 10. Security review

| Threat | Mitigation |
|---|---|
| Brute-force admin token | 3 fails → 10-min lockout per client (server-side, constant-time compare) |
| Session theft (XSS) | We control the only scripts (no CDN, no external JS) → XSS surface is minimal; session in localStorage (standard for SPAs) |
| CSRF | No auth cookies; the lockout cookie is not auth → CSRF moot |
| Malicious site hitting loopback | Auth required on all `/api/*`; browser can't guess a 256-bit session |
| Token in URL (SSE) | `?token=` is the only option for EventSource; sessions expire in 24 h; loopback-only binding keeps it out of network traces |
| Secrets in export | Unchanged: `/api/export/config?keys=1` only with the session; still loopback |
| Timing attacks on login | `subtle.ConstantTimeCompare` on the admin token |
| Reduced-motion | `prefers-reduced-motion` disables animation |
| Lockout bypass | In-memory (restart clears) — accepted; cookie not forgeable to *grant* access |

---

## 11. Implementation order

1. **Server auth + sessions + lockout** (7.2, 7.4) + tests.
2. **SPA handler + gzip + cache headers + embed** (7.1) + tests; serve a
   placeholder `index.html` and verify `/` loads in the browser.
3. **Shell**: index.html + styles.css + side nav + topbar + router + login
   screen + session wiring (localStorage) + SSE connect.
4. **Dashboard** (account cards + gauges + live line + request log dialog).
5. **Statistics** (KPI cards, per-user/per-model, error log, chart dialog).
6. **Accounts** (providers + users panes, wizard, key dialog).
7. **Routing** (rules table + rule dialog + reorder).
8. **Settings** (all sections).
9. **Models** (Best Price/OpenCode/Command Code + detail dialog).
10. **Polish**: animations, reduced-motion, empty/error states, live pill,
    collapse rail.
11. **E2E validation**: the existing Go e2e suite stays green; add Go tests
    for auth/lockout/SPA (7.4); manual browser walk-through of every view.

---

## 12. Open decisions (defaults chosen — override if you disagree)

1. **Vanilla JS vs Flutter web** — vanilla JS (chosen; see Goals).
2. **Side nav** (chosen; matches "left side like most dashboards").
3. **Hand-rolled SVG charts** vs Chart.js — hand-rolled (no runtime
   dependency, offline, single-binary).
4. **Session TTL** — 24 h absolute (simple).
5. **Lockout scope** — per browser cookie (gp_lock); in-memory; restart
   clears.
6. **Notifications on web** — in-app toasts only (native desktop app keeps
   system notifications; the daemon setting stays).
7. **Autostart / xdg-open on web** — settings still saved via the API;
   data-dir "open" becomes copy-path.
8. **Keep desktop app** — yes (unchanged, coexists).
9. **Login screen on first load** — yes, always (no token in URL; the admin
   token is entered once, session persists 24 h in localStorage).
