# GoProxy — Requirements Verification, Fixes & codex-router Comparison

> **Archived.** Moved to `docs/archive/` in the docs cleanup. Historical notes; not maintained. Current state: `AGENTS.md`, `docs/architecture.md`, `docs/runbook.md`.

> 2026-08-19. Scope: the three requirement docs, the hardcoded-credentials
> problem, the bug fixes applied this session, and a fresh comparison against
> `duolahypercho/codex-router`. Verification is static + full `go test ./...`
> (green) + `go test -race` on router/proxy/vision/admin (green). Flutter app
> was not re-verified this round (no Flutter toolchain in this environment) —
> its open items remain in CODE_REVIEW.md.

---

## 1. Requirements verification

### 1.1 VISION_BRIDGE_REQUIREMENTS.md — ~83% checkbox-complete; happy path now fixed

Core engine, evidence contract, resilience, config, logging, observability and
app surface are faithful to the spec (23/35 items fully done before this
session). The verification found **3 integration defects + 2 bugs that
violated requirements** — all fixed now:

| Deviation | Requirement | Status |
|---|---|---|
| D4 — evidence `RecordCache` never wired in production (every turn re-read & re-billed) | R4.1–R4.5 ("pays once per distinct question") | **FIXED** — `NewRecordCache()` wired in `cmd/goproxyd/main.go`, `Cache` option added to `vision.NewBridge` |
| D2 — bridge only constructed when enabled → disabled installs forwarded raw images to text-only models (the exact raw-400 the feature exists to prevent) | R1.5 (strip when unavailable) | **FIXED** — bridge is now always constructed; disabled/unconfigured = strip with placeholder |
| D1 — cache-hit turn returned `Bridged=false` → proxy would forward the original image body even on a hit | R1.1 | **FIXED** — `stats.Bridged` now includes `CacheHits`; route adopts the substituted body |
| B1 — inflight waiters ignored `ctx`; leader cleanup had no `defer` → a panic in `runChain` permanently wedged all future reads of that (image, question, effort) key | Goal 5 / R5.4 ("a failed read degrades one image, never the whole turn") | **FIXED** — leader cleanup in `defer`; waiters `select` on `ctx.Done()`; worker goroutines `recover()` panics into a placeholder |
| B2 — `lineReader` buffered engine-stream lines without bound (8 MB cap only checked after full lines) | R5.1 (8 MB response cap) | **FIXED** — `maxLineBytes = 8 MB` guard in `lineReader.Next()` |

**Still open (documented, not fixed this round):**
- D3 — vision settings changes (enable/engine/effort) take effect on daemon
  restart, not live (`/api/state.visionBridge` reads live config and can
  disagree with the running bridge). Needs a bridge rebuild hook in
  `handleSettings` — moderate, deferred.
- D6 — auto-engine discovery is an account-**name** heuristic
  (`visionModelForAccount`, only recognizes `gpt-5.6-luna`); accounts named
  differently are invisible to auto-selection (strip fallback, honest).
- D7 — `/api/state` vision block lacks cache size / last-read stats (§5.5).
- D8 — `effort` partitions the cache key but is never sent to the engine
  (no `reasoning_effort` in the read body).
- D5 — cache records are keyed per-question (behaviorally equivalent to §4.4,
  structurally different).

### 1.2 TOOL_RESULT_AGING_REQUIREMENTS.md — happy path faithful; 4 spec violations found, all fixed

Core policy, hook, receipt, observability, settings model, tests and the
`measure-aging` tool match the spec. Violations found and fixed:

| Deviation | Requirement | Fix |
|---|---|---|
| D1 — `preview()` byte-guard vs rune-slice mismatch: a configured `minBytes` + multi-byte tool output (≈342 CJK chars) **panicked the daemon on the hot path** (per-conversation DoS loop; no `recover` in core) | R2.3 + "aging must never corrupt or fail a turn" | Guard on rune count (`receipt.go`) + regression test |
| D2 — frontier off-by-one: exactly 4 tool messages → **none** protected (spec: "the last N always intact", codex-router `slice(-FRONTIER)`) | R1.3 / §2.1.5 | `min(frontier, len)` protection (`aging.go`) + `TestFrontierExactlyNProtectsAll`; unit/integration tests gained filler turns so targets sit outside the protected tail |
| D3 — mixed text+image tool results were aged: the parts array got replaced by a string, **destroying the binary parts** | R1.5 ("binary parts are skipped") | `toolResultText` returns "" when any non-text part is present → result skipped + `TestMixedContentSkipped` |
| D5 — retention semantics inverted: at-cap and write-failure still shipped the receipt (original destroyed with nothing retained) | R3.3 ("at cap, eligible results pass through uncompacted") + R3.8 ("write failure → proceed unaged and unchanged") | `State.MaybeRetain` returns false at cap / on write failure; `MaybeAge` honors it and forwards the original body unchanged; state tests updated to the correct expectations |
| D7 — `frontier:0` rejected by `Validate` while the app's enable-toggle sends `frontier:0` → **aging could never be enabled from the UI** (400 chicken-and-egg) | R4.2/R4.3/§3.5 ("0 → default 4") | `Validate` accepts `frontier >= 0` (0 = package default); test updated |

**Still open (documented):**
- D6 — TTL semantics: spec self-conflicts (R3.0 "off unless >0" vs R3.4
  "default 7 / 0 = keep-until-purge"); implementation follows R3.0. Indefinite
  retention is inexpressible. Spec should be reconciled or a sentinel added.
- D8 — retention store engagement is not live: wiring happens once at daemon
  start (`main.go`); a live `retentionTTLDays` change needs a restart.
- §3.9 minor: no "purge retained originals" button and no "savings so far"
  line in the Settings tab (both available via admin API / Statistics tab).
- `measure-aging -log` aggregates recorded counters but cannot replay captured
  bodies (R7.1 partial).
- Orphaned `.stage.*` staging files are never GC'd after a crash (§2.3 lists
  them as the store's own patterns).

### 1.3 PROVIDER_GROUPS_REQUIREMENTS.md — NOT implemented (by design)

The doc itself declares: *"Status: requirements only — deferred/backlog (not
implemented in current milestone; spec retained for future phases A-G). No
code change in this commit."* Verified: zero `ProviderGroup` references in
`core/` or `app/lib/`. Nothing to fix — it is a 630-line spec awaiting
implementation (groups, allow-lists, per-group priorities, cross-group
redirects, reset-soonest intra-group ordering, routing simulation, group
quota aggregation in the dashboard). It is the clear next feature candidate
if/when it gets scheduled.

---

## 2. Hardcoded credentials — moved to a configuration file

**Before:** `DefaultAdminUsername = "<redacted>"` /
`DefaultAdminPassword = "<redacted>"` compiled into the binary, seeded
into every fresh *and imported* config by `Normalize()` (with a full 64 MiB
Argon2id re-hash on every load), and present in git history.

**After (this session):**

- **No compiled-in credential exists anywhere** (constants deleted; Normalize
  no longer seeds — also removes the per-load Argon2 cost).
- New `core/internal/config/credentials.go` →
  `Config.EnsureAdminAuth(dataDir)`: credentials live in
  **`<data-dir>/admin-credentials.json`** (mode 0600,
  `{"username": "...", "password": "..."}`), the single source of truth:
  - file absent → generated on first start (`admin` + 16 random chars from
    crypto/rand), path logged;
  - file present → re-hashed into `AdminAuth` on every start — **edit the
    file + restart to change the web UI login**;
  - only the Argon2id hash is persisted in `config.json`; plaintext never
    leaves the credentials file.
- Wired in `cmd/goproxyd/main.go` after config load (persisted immediately).
- **Import hardened:** `POST /api/import/config` preserves the current
  `AdminAuth` when the incoming document omits it — a round-trip export/import
  can no longer reset (or attacker-replace) the web UI login.
- Tests: `TestEnsureAdminAuthCreatesFileAndHash`,
  `TestEnsureAdminAuthReadsExistingFile`; admin tests use explicit
  `test-admin` credentials (`seedTestAdminAuth`); no `"<redacted>"`/`<redacted>`
  reference remains outside git history.

**Action required outside code:** the old password is still in git history
(commits `2c5ff20`, `a4377f4`) — rewrite history (`git filter-repo`) if this
repo is shared, and rotate any account keys managed by installs that ran with
the default.

---

## 3. All fixes applied this session (core)

Security:

| # | Fix | Files |
|---|---|---|
| 1 | Default credentials removed → per-machine credentials file (§2) | `config/config.go`, `config/credentials.go` (new), `cmd/goproxyd/main.go`, `admin/admin.go` |
| 2 | `GET/PUT /api/settings` + config export no longer return `proxyToken` / `webhookSecret` plaintext (`redactSecretSettings`); PUT "empty = keep" semantics preserve stored secrets | `admin/admin.go` |
| 3 | Login lockout keyed by **cookie id + remote host** (cookie-only lockout was bypassable by discarding cookies → unlimited brute force) | `admin/session.go` |
| 4 | Admin-token compare hashes both sides before `ConstantTimeCompare` (no length leak) | `admin/session.go` |
| 5 | Request-body limits: `MaxBytesReader` 4 MB on all admin JSON endpoints, 10 MB on config import | `admin/admin.go` |
| 6 | SSE subscriber cap (32) — each connection is a goroutine + upstream snapshot fetches | `admin/admin.go` |
| 7 | `rebuildWebhook` serialized under a mutex (settings PUT vs import race) | `admin/admin.go` |
| 8 | HTTP servers get `ReadHeaderTimeout`/`IdleTimeout` (Slowloris) | `cmd/goproxyd/main.go` |

Reliability / correctness:

| # | Fix | Files |
|---|---|---|
| 9 | **Config save is atomic** (tmp + fsync + rename) — a torn `config.json` meant unrecoverable loss of all subscription keys | `config/config.go` |
| 10 | **Collision-proof IDs** from crypto/rand (accounts/users/config): time-modulo IDs wrapped every 0.1–1 ms → silent account overwrite (key lost on save) and cross-user token attribution | `config/config.go`, `accounts/accounts.go`, `users/users.go` |
| 11 | **Router snapshot races**: `Rebuild` stored outside the lock; `SetPreferred`/`SetPaused` were lock-free → rebuilds could revert the kill-switch or drop cooldowns; now fully serialized | `router/router.go` |
| 12 | **Usage sniffing**: buffer froze forever at 64 KB (head window) → token counts and per-user budget enforcement silently zero for every stream/response >64 KB; now a sliding **tail** window | `proxy/route.go` |
| 13 | **Response cache**: key now hashes the **entire canonical body** (old subset key collapsed all `/v1/responses` requests per model → cross-conversation leakage; `tools`/`system`/`seed` collisions on chat); entries are immutable on replace (concurrent Get/Put was a data race corrupting served JSON); capture writer bounded (64 MB) + `ReadFrom` recursion trap removed | `proxy/cache.go` |
| 14 | **Aging**: preview rune panic, frontier off-by-one, mixed-content destruction, retention at-cap/write-failure semantics, `frontier:0` rejection (§1.2) | `aging/*.go` |
| 15 | **Vision bridge**: cache wired, always-constructed (strip when off), cache-hit `Bridged` stat, panic-safe inflight leader cleanup, ctx-aware waiters, worker recover, line-reader bound (§1.1) | `vision/bridge.go`, `vision/engine.go`, `vision/wire.go`, `cmd/goproxyd/main.go` |

**Verification:** `go vet ./...` clean · `go test ./...` all packages pass ·
`go test -race` green on router/proxy/vision/admin · existing tests updated
where they had codified the buggy behavior (documented in-table above).

---

## 4. Known issues still open (from CODE_REVIEW.md — not touched this round)

Highest value next, all described with fixes in CODE_REVIEW.md:

- **Core:** webhook URL SSRF validation + redirect secret leak (H2);
  unauthenticated gzip-cache memory growth in the web UI (H3); settings PUT
  patch semantics (`proxyToken` can't be cleared; LAN bind persists without
  confirmation); `?token=` query-param auth for SSE (use one-shot tickets);
  CSP/XFO headers on the web UI; store `pruneLocked` full-file reads per
  append + closed-file failure mode; poller restart panic; `mapModelToCommandSlug`
  float64 round-trip (large-int precision); mirror runs synchronously;
  `ParseCommandError` precedence/over-broad classification.
- **Flutter app:** SSE parser line fragmentation (corrupts events), uncaught
  `AppState.fromJson` exceptions, defeated sidecar restart backoff + kill-on-
  first-probe, orphaned-daemon adoption after crash, port-change stranding,
  TOCTOU instance lock, tray-less Linux lockout, small `copyWith`/RangeError
  guards. (No Flutter SDK in this environment — verify with
  `flutter analyze && flutter test` before shipping.)

---

## 5. codex-router comparison (current state)

Live comparison against `duolahypercho/codex-router` (19 `src/*.mjs` read),
combined with the repo's own `CODEX_ROUTER_IDEAS.md` / `COPY_CODEX_ROUTER.md`.

### 5.1 Already adopted — and how ours compares

| Feature | Verdict |
|---|---|
| Command Code incremental streaming (B1 fix) | **Match** — JS async generator vs Go pull-reader; both deliver first frame before EOF (`route.go:1027-1196`) |
| Wire/envelope gaps (neutral system, image mediaType, error-text tool results, tool-name map, coalescing, 64k max_tokens default) | **Match** — all six in `upstream/convert.go`; one deliberate divergence (system folding) |
| Non-streaming assembly + mid-stream error frame | **Match** |
| Entitlement/plan memory | GoProxy **ahead on wiring** (failover + UI state), **behind on persistence** (in-memory only vs `commandcode-plan.json`) |
| Tool-result aging | **Policy parity** + GoProxy safer default (retention off = zero I/O) + better observability; codex-router ahead on lifecycle UX (env kill-switch, native toggle, doctor row, TTL CLI) |
| Vision bridge | **GoProxy ahead** — evidence cache + in-flight dedup + per-read request records; evidence contract 1:1 |
| Stable session id, response cache | **GoProxy ahead** (codex-router still random UUID per request; no response cache) |
| Atomic writes | Partial — `state.json`/aging yes; `config.json` **now fixed this session** |

**Note:** every "COPY THIS" item from COPY_CODEX_ROUTER.md is implemented and
tested (`bc044a9` + this session's fixes). The two big IDEAS items (aging,
vision) shipped with GoProxy-specific improvements.

### 5.2 Not yet adopted — recommended backlog (value/effort order)

1. **Error translation/sanitization** (S) — `error-translation.mjs`: extract
   innermost message across 5 body shapes, strip wrapper noise, cap 300 chars,
   classify quota/entitlement with 20+ patterns (incl. Chinese). Hook:
   `upstream/errors.go` + `writeUpstreamError`. *Why:* today only Zen +
   Command shapes are classified — any other provider's quota wording skips
   failover/cooldown, and raw gateway internals reach the app's error dialog.
2. **Passive rate-limit headers** (S) — `rate-limit-headers.mjs` /
   `rate-limit-state.mjs`: parse `x-ratelimit-*` / `anthropic-ratelimit-*`
   off proxied responses (zero extra requests), overlay quota state, drive
   cooldowns. Hook: `pipeResponse`/`route.go`, `quota.Usage`. *Why:* Command
   Code's $14/5h window is currently only discovered by polling; a 429's
   headers already carry the honest reset time.
3. **Empty-completion guard** (S/M) — hold terminal SSE events until content
   is proven; synthesize a clean error (or retry once) on content-less 200s.
   Hook: `commandToSSEReader`/`sniffReader` drain path.
4. **SSE prefix classification** (S) — sniff first bytes (BOM/comment/blank
   aware) instead of trusting `Content-Type` for cacheability/MIME decisions
   (`cache.go:responseCacheable`).
5. **Sidecar health patience** (S) — codex-router's TTL-cached probes +
   backoff + no-kill-on-first-failure; GoProxy's app still SIGKILLs the core
   on the first missed 2 s probe and restarts forever at ~1 s (see Flutter
   items above).
6. **Cross-provider failover completion** (M) — filter candidates by catalog
   membership per provider, hop/budget caps, normalized-name equivalence
   chains (plumbing already exists via prefix-stripped models +
   `mapModelToCommandSlug`).
7. **Pre-header upstream retry** (M) — 2 same-account retries (250→750 ms)
   for connect resets before burning an account switch.
8. **Doctor/support-bundle endpoint** (S) — redacted config/health summary.

### 5.3 New in codex-router since the local analysis docs

Devin CLI integration, Gemini CLI surface + DeepSeek Harness, GitHub Copilot
provider, Grok/Kimi OAuth providers, a wave of new API-key providers
(ClinePass, Meta Model API, Xiaomi MiMo, qwen-plan, zai split, ollama-cloud,
minimax-token-plan, free gateways, custom endpoints), **context-window drift
detection** (portable — `requests.log` already has prompt tokens), native
context variants (1M-window second slugs), prompt-token substitution
calibration, usage-ledger maturation (parity with GoProxy's stats/Prometheus),
model curation, standalone web-search declaration, gateway supervision + log
rotation, MiniMax media generation, vision-host/benchmark additions, larger
body-size knobs, and aging kill-switch/native split.

**Bottom line:** GoProxy has parity-or-better on everything it copied, the
highest-payoff remaining adoptions are items 1–5 above (all small), and cross-
provider failover (6) is the one medium-sized resilience win.

---

## 6. Implementation round 2 — codex-router backlog + security hardening (done)

This round implemented the concrete, testable backlog items and the remaining
high-value security hardening from the code review. All changes are verified
by `go vet`, the full `go test ./...` suite, and `go test -race` on the
touched packages — all green.

### Security hardening

| Fix | Where | Tests |
|---|---|---|
| **Webhook SSRF**: URL validation rejects link-local (cloud metadata `169.254.x.x`) and unspecified IP literals; hostname targets are re-checked at dial time; **redirects are never followed** so the `X-Webhook-Secret` header can't leak to a redirect target; URL userinfo redacted from logs. Loopback + private LAN stay allowed (legitimate local notification targets; only an authenticated admin sets the URL). | `notify/webhook.go` (`newWebhookClient`, `disallowedWebhookIP`, `ValidateWebhookURL`, `logURL`), `config/config.go` Validate | `TestValidateWebhookURL`, `TestWebhookRefusesRedirects`, `TestWebhookDialGuardBlocksLinkLocal` |
| **Web UI security headers**: strict CSP (`default-src 'self'`, `frame-ancestors 'none'`, no inline code), `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: same-origin` on every UI response. | `web/web.go` Handler | `TestSecurityHeaders` |
| **Bounded gzip cache**: the per-path gzip cache (keyed by raw request path, fed by the SPA fallback for *any* path) is capped at 1024 entries — an unauthenticated loop of random paths can no longer grow it without bound. | `web/web.go` (`gzipCacheCount`, `maxGzipCacheEntries`) | `TestGzipCacheBounded` |
| **Error.Raw cap**: upstream error bodies are kept as a 4 KB display snippet instead of up to 1 MB before being exported over the admin API / SSE. | `upstream/errors.go` (`rawSnippet`, `rawCap`) | covered in `TestParseCommandError` |

### Correctness / classification

| Fix | Where | Tests |
|---|---|---|
| **Command error classification precedence** made explicit: bare "credits" only counts on 403; "insufficient credits" on 402/403/429; a 500 that merely *mentions* credits no longer triggers cooldown/failover. | `upstream/errors.go` `ParseCommandError` | extended `TestParseCommandError` |
| **`Retry-After` HTTP-date** parsing (RFC 7231 date + Go duration + epoch), not just integer seconds. | `upstream/errors.go` `retryAfterSecs` | `TestRetryAfterHTTPDate` |
| **`lastErr` nil guard** in the defensive tail of the retry loop (no more nil deref if every candidate vanished mid-flight). | `proxy/route.go` `forwardWithRetryMethod` | — |

### codex-router feature adoptions

| Feature | Where | Tests |
|---|---|---|
| **Empty-completion guard**: a 200 Command Code stream that finishes with no content/reasoning/tool-call now terminates with a synthesized `api_error` frame instead of a clean `[DONE]` — the client reports a clean failure rather than an empty success. | `proxy/route.go` `commandToSSEReader` (`contentSeen`, `frameHasContent`, `drain`) | `TestCommandToSSEReaderEmptyCompletionGuard`, `TestCommandToSSEReaderContentStreamStillDones` |
| **Passive rate-limit harvesting**: `x-ratelimit-*` / `anthropic-ratelimit-*` headers are parsed off every successful proxied response (zero extra requests); an exhausted counter with a known reset puts the account in cooldown immediately (attributed to the 5 h rolling window; the next poll reconciles). | `upstream/ratelimit.go` (new), `proxy/route.go` `harvestRateLimits` | `TestParseRateLimitHeaders*` |
| **SSE prefix classification**: the response-cache capture sniffs the first body bytes (BOM / blank-line / comment aware) and refuses to cache a stream that is actually SSE even if it is mislabeled `application/json`. | `proxy/cache.go` `cacheCaptureWriter` (`classifyBodyPrefix`) | `TestClassifyBodyPrefix`, `TestCacheCaptureRejectsMislabeledSSE` |
| **Pre-header upstream retry**: a connection-level failure is retried on the SAME account up to twice (250 ms, 750 ms) before burning an account switch — a transient reset costs ~1 s instead of a failover. | `proxy/route.go` `forwardWithTransportRetry` | `TestTransportRetrySameAccount`, `TestTransportRetryExhausted` |

### Still open after this round

- **Error translation/sanitization** (backlog #1) — the largest remaining item;
  needs a shared upstream-error normalizer across 5 body shapes.
- **Sidecar health patience** (#5) and the other Flutter items (SSE parser,
  restart backoff, orphan adoption, etc.) — require the Flutter toolchain.
- **Cross-provider failover completion** (#6) and **doctor endpoint** (#8) —
  medium/larger, not started.
- Vision live-settings rebuild (D3), retention live-toggle (aging D8), TTL
  semantics reconciliation (aging D6) — documented in §1.

---

## 7. Web UI analysis + fixes (embedded SPA)

Analyzed the full embedded front end: `web/web/index.html`, `app.js` (3.1k
lines), `api.js`, `state.js`, `format.js`, `charts.js`, `icons.js`,
`styles.css`. Verified CSP-safe (no inline scripts/handlers/eval, all
`<script>` same-origin, favicon `data:` image allowed, no external
fonts/CDNs). All JS validated with esbuild (parses clean).

### What was already solid

- **XSS posture**: one consistent `escapeHtml` at nearly every dynamic sink;
  charts/DOM-built content uses `textContent`/`createElement`.
- **CSRF-safe**: bearer-header auth only, no cookies to auto-send.
- **No external resources**: nothing `connect-src`/`img-src` breaks.

### Issues found & fixed this round

| # | Sev | Finding | Fix |
|---|---|---|---|
| W-1 | High | **Logout never invalidated the session server-side** — `doLogout` cleared the token *before* the logout POST, so the request went out unauthenticated and the session lived until TTL | `app.js`: POST first, then clear |
| W-2 | Medium | **CSP regression from §-round hardening**: 14 inline `style=""` attributes are blocked by `style-src 'self'` (layout silently degrades) | moved all to utility classes in `styles.css` (`mt-8`, `row-flat`, `dl-em-divider`, `inline-code`, …); zero inline styles remain |
| W-3 | Medium | **SSE dead-token loop**: an expired session made `/api/events` 401 forever with native EventSource silently retrying and no path back to the login screen | `api.probeSession()` + after 3 consecutive SSE failures, probe the session → `onUnauthorized()` if the token is dead |
| W-4 | Medium | **Session token displayed shoulder-surfable in Settings** (metrics scrape URL) | display masks the token (`?token=••••••••`); the real URL is only in the copy-to-clipboard payload |
| W-5 | Medium | **SSE re-renders wiped in-flight form input** (settings commit on blur) | skip the full re-render while an input/textarea/select has focus |
| W-6 | Medium | **Malformed SSE `state` frame nulled the cached snapshot** | `if (!ev) return` guard |
| W-7 | Medium | **Webhook-secret field had no autofill armor** (a password manager could stuff it and the change handler would save the junk as the new secret) | `autocomplete="new-password"` + a dirty flag — only a value the user actually typed is saved |
| W-8 | Low | 401 errors thrown without `.status` → the catch guard never matched (double `onUnauthorized`/`onUnreachable` firing) | `err.status = 401` set in `api.js` (both `request` and `text`) |
| W-9 | Low | Boot session check used `?token=` query | Bearer header via `api.get('/api/auth/session')` |
| W-10 | Low | Router hash resolved prototype names (`#/constructor`) | `hasOwnProperty` guard |
| W-11 | Low | 16 fire-and-forget `state.refresh()` calls became unhandled promise rejections when the core was down/expired | centralized `state.refreshQuiet()` |
| W-12 | Low | Modal titles double-escaped (`textContent` + pre-escaped names) | pass raw names to `openModal` |
| W-13 | Low | Defense-in-depth: ~15 unescaped numeric/server-derived interpolations (ports, thresholds, MB caps, counts, `metricsPath`) | wrapped in `escapeHtml(String(...))` |
| W-14 | Low | Invalid cache/bodies MB input stayed in the field after the error toast | reset to the last good value |
| W-15 | Low | Config import replaced the whole config with no confirmation | `confirm()` before reading/POSTing the file |
| W-16 | Low | Wizard API-key input | `autocomplete="new-password"` |

### Known web-UI limitations (documented, not fixed)

- **L1 — Settings lost-update (full-object PUT)**: every control PUTs the
  entire settings object rebuilt from the local snapshot; concurrent edits
  from two tabs can overwrite each other's fields. Needs server PATCH
  semantics or optimistic concurrency. Single-user local tool → accepted.
- **L2 — SSE token in URL**: `EventSource` cannot set headers, so the SSE
  session rides in `?token=` (browser history). Long-term: short-lived
  single-use SSE tickets (same as the Flutter app).
- **L3 — Token in `localStorage`**: readable by any XSS; the accepted
  tradeoff of the no-httpOnly-cookie design, mitigated by the strict CSP +
  escaping discipline (raised the stakes of any future escaping miss).
- **L4 — Stats fetch pileup**: while `statsState.data` is null, every
  SSE-driven render can launch another stats fetch (parallel storm if the
  endpoint keeps failing). Minor.

Verification: `go build`/`go vet`/full `go test ./...` green (embedded UI is
rebuilt into the binary via `go:embed`), esbuild syntax check clean on all 6
JS files, zero inline styles remaining.

### Anti-flicker: AJAX-style in-place updates (no more full re-renders)

The UI used to rebuild the whole view (`#view.innerHTML = ...`) on **every**
state event — every proxied request, every 60 s quota poll, the stats view
even every 2 s. That tore down gauges/rows/charts and replayed animations
(visible blink). The update model is now kind-aware:

- `state.js` classifies every emit: **'live'** (request.done, quota.updated,
  account.state) vs **'full'** (navigation, config/route/model changes,
  resync, CRUD syncs). Debounced reconciliation refreshes inherit the kind
  (ratcheting to 'full' if any coalesced event is structural).
- `app.js` dispatcher: 'live' → `patchCurrentView()` (in-place); 'full' →
  the existing full render (still guarded against wiping focused inputs).

Per-view patchers:

| View | In-place behavior |
|---|---|
| **Dashboard** | Account cards are fingerprinted; only a card whose content changed is swapped (gauges re-mounted just for that card). Live feed rows are keyed (`data-key`): new requests are **prepended** with the enter animation, unchanged rows stay put, rows beyond 6 are trimmed. Routing summary updates as text. Membership/order changes fall back to a full render. |
| **Accounts** (providers pane) | Rows fingerprinted by content; unchanged rows untouched, changed rows swapped and drag handlers re-bound (click actions are delegated on the list container, so they survive swaps). Users pane has no live data → skipped entirely. |
| **Statistics** | The 2 s refresh patches three stable sections (`#stats-kpi`, `#stats-cols`, `#stats-um`); a section's innerHTML is replaced **only when its content changed**, and only replaced sections are re-wired. No full-view tear-down. |
| **Routing / Settings / Models** | No live content — 'live' events skip them entirely (previously they re-rendered on every event). |

Net effect: quota polls and proxied requests no longer rebuild the page;
numbers/gauges/rows update in place, animations fire only for genuinely new
rows, and structural changes (add/remove/reorder accounts, settings edits)
still do a correct full render. Verified with esbuild (parses clean) and the
embedded-UI Go tests.
