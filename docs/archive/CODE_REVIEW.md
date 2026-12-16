# GoProxy — Code Review: Issues & Suggestions

> **Archived.** Moved to `docs/archive/` in the docs cleanup. Historical notes; not maintained. Current state: `AGENTS.md`, `docs/architecture.md`, `docs/runbook.md`.

> Static analysis of `core/` (Go daemon, ~30.5k LOC) and `app/` (Flutter
> desktop, ~4.7k LOC). 2026-08-19. Findings cite `file:line` for
> verification. Nothing was modified. `go`/`flutter` toolchains were not
> available in the review environment, so runtime verification (`go test
> -race`, `flutter test`) is listed under *Process suggestions* instead.

**Totals:** 1 Critical · 11 High · 35 Medium · 25+ Low

---

## 1. Critical

### C1 — Hardcoded default web-UI credentials, compiled in, auto-seeded (and in git history)

`core/internal/config/config.go:48-52` + `:495-509`, seeded again on
`POST /api/import/config` (`core/internal/admin/admin.go:1491`).

```go
DefaultAdminUsername = "<redacted>"
DefaultAdminPassword = "<redacted>"
```

- `Normalize()` runs on **every** config load and seeds these credentials
  whenever `AdminAuth == nil` — including a **full 64 MiB Argon2id re-hash on
  every load** (startup cost).
- Commit `a4377f4` says "remove default creds from login" but only removed
  them from the UI; the constants remain in the binary and in git history
  (`2c5ff20`, `a4377f4`).
- The sanitized export (`admin.go:1387-1410`) omits `adminAuth`, so a config
  export→import round-trip **silently downgrades a changed password back to
  the default**.
- With these creds an attacker gets a full session: all account API keys
  (`?showKeys=1`), config export, settings, token regeneration. Any local
  process can reach `127.0.0.1:4881`; worse if `proxyBind` is ever LAN.

**Fix:**
1. Delete the constants. Generate a random per-install password on first run
   (print once to stderr/log, or force interactive setup).
2. In `handleImportConfig`, preserve the existing `AdminAuth` when the
   incoming document has none; never run cred-seeding on the import path.
3. Refuse to start the admin listener while the default credential is
   detected as unchanged.
4. Purge the secret from git history (`git filter-repo` / BFG) and **rotate
   any account keys managed by installs that used the default**.

---

## 2. High

### Security

#### H1 — `/api/settings` GET/PUT and config export leak `proxyToken` + `webhookSecret` in plaintext

`core/internal/admin/admin.go:852-854` (GET writes `cfg.Settings` raw),
`:897` (PUT response echoes it), `:1425-1432` (export embeds full
`Settings`); fields at `config.go:146,193` are plain JSON-tagged strings.

`buildState` carefully exposes only `proxyTokenSet`/`webhookSecretSet`, and
the comment at `config.go:190-192` claims the secret "is never exposed via
the admin API" — but these three endpoints serialize the whole struct.
Combined with C1: full credential exfiltration via `GET /api/export/config`
(even `?keys=0`).

**Fix:** serve a redacted settings view (mirror the `…Set` booleans used in
`/api/state`), strip both fields from the export, and give them `json:"-"`
+ explicit wire types.

#### H2 — Webhook URL: no host restrictions (SSRF) + redirects forward the secret header

`config.go:593-598` (only scheme+host checked), `notify/webhook.go:83`
(`http.Client` with no `CheckRedirect`), `:188-207`.

- Any `http(s)` URL is accepted: `127.0.0.1`, `169.254.169.254` (cloud
  metadata), LAN hosts.
- Redirects are followed, and while Go strips `Authorization`/`Cookie` on
  cross-host redirects, the custom `X-Webhook-Secret` header (`webhook.go:196`)
  **is forwarded** to the redirect target.

**Fix:** resolve and reject loopback/link-local/private/metadata ranges at
validation time (explicit opt-in flag to allow), and set `CheckRedirect` to
refuse redirects (or rebuild the request without the secret on host change).

#### H3 — Unauthenticated unbounded memory growth via web-UI gzip cache

`core/internal/web/web.go:164-165,173,193-211,329-341`; mounted
unauthenticated at `admin.go:144`.

The SPA fallback serves `index.html` for **any** unknown path; the gzip
writer caches compressed responses keyed by raw request path, **forever**
("entries are never invalidated"). Any unauthenticated client looping
`GET /x<random>` with `Accept-Encoding: gzip` grows daemon memory without
bound.

**Fix:** skip caching on the SPA-fallback path (cache only real embedded
files), or cap the cache with a small LRU.

#### H4 — Login lockout bypassable: identity is a client-controlled cookie

`core/internal/admin/session.go:84-120` (lockout keyed by cookie) and
`:171-198` (cookie mint). Failed-attempt counting is keyed on `gp_lock`.
A scripted client that discards `Set-Cookie` gets a fresh identity per
request → the counter never reaches 3 → unlimited online brute force of the
web-UI password.

**Fix:** key lockout by remote IP (+username) server-side; add a global
per-IP throttle on `/api/auth/login`; keep the cookie only as a UX hint.

### Reliability

#### H5 — Response cache key ignores most of the request body → cross-conversation leakage (when enabled)

`core/internal/proxy/cache.go:121-146`, used at `route.go:176-190,330-332`.

`cacheKey` hashes only `method+path+model+max_tokens+temperature+stream+messages`:

1. **`/v1/responses` has no `messages` field** (it uses `input` and
   `max_output_tokens`) → key collapses to `method+path+model+stream` →
   every non-streaming request for the same model collides; the first
   user's answer is served to all later callers.
2. Even for chat completions: `tools`, `tool_choice`, `system`, `seed`,
   `top_p`, `stop`, `n`, `response_format` are omitted.

Mitigation: the feature is opt-in (`ResponseCache` bool defaults false), but
anyone who enables it gets content poisoning.

**Fix:** decode into `map[string]any`, `delete(m, "stream")`, hash the full
canonical JSON (`encoding/json` sorts map keys) — or hash the raw body minus
the `stream` flag.

#### H6 — Data race in response cache: `Get` returns a live pointer that `Put` mutates in place

`cache.go:50-59,74-82`; consumed lock-free at `route.go:179-183`.

`Put` rewrites an existing entry's `status`/`ct` in place and does
`append(e.body[:0], body...)` — rewriting the very bytes a concurrent `Get`
caller is `w.Write`-ing to its client. Textbook data race with user-visible
corrupted JSON; triggered by exactly the duplicate-request workload the
cache exists for.

**Fix:** entries immutable — on replacement assign a new `&cacheEntry{...}`
to `el.Value`; or copy fields+body under the lock inside `Get`.

#### H7 — Router snapshot races: lost cooldowns / kill-switch / preferred account

`core/internal/router/router.go:73-130`.

1. `Rebuild` reads `prev` under `r.mu` but `r.cur.Store(s)` happens
   **outside** the lock (`:100-101`) — two concurrent rebuilds can store in
   reverse order; a lost `MarkCooldown` keeps routing to a rate-limited
   account.
2. `SetPreferred` (`:105-119`) and `SetPaused` (`:125-130`) take **no lock
   at all** — a rebuild concurrent with an admin pause can silently revert
   the kill-switch (and vice versa).

**Fix:** do the whole load→mutate→`Store` under `r.mu` in all three
methods; `Pick`/`Candidates` keep lock-free `Load`.

#### H8 — Usage sniffing buffer freezes at 64 KB → token usage and budget enforcement silently break

`core/internal/proxy/route.go:1241-1265`.

```go
if len(s.buf) < head {   // once len(s.buf) == 65536 this is false forever
```

After the first read crosses 64 KB the truncation sets `len(s.buf)` exactly
to `head`; the append condition never holds again. Usage arrives in the
**final** SSE chunk — for any stream >64 KB (the common case) `pr.tokens`
stays 0 → `EstimatedCost` 0 → per-user monthly-budget enforcement
(`route.go:99-116` → `users.MonthlySpend`) sees ~$0 spend and never trips.
Non-streaming JSON >64 KB also fails (`json.Unmarshal` on truncated body).
Responses <256 bytes are never parsed at all.

**Fix:** sliding **tail** window:

```go
s.buf = append(s.buf, p[:n]...)
if len(s.buf) > 64*1024 { s.buf = s.buf[len(s.buf)-64*1024:] }
```

For non-streaming bodies, buffer fully (bounded by practical response size)
or parse usage from the tail.

#### H9 — Non-atomic config save; concurrent saves unserialized → all keys lost on torn write

`core/internal/config/config.go:691-700` (`Save` = direct `os.WriteFile`),
called from every mutating admin handler plus `OnChange` callbacks
(`main.go:127-134,151-161`).

A crash/power loss mid-write corrupts `config.json` — the **only** copy of
all subscription keys — and GCM auth fails on next load (keys unrecoverable).
Two simultaneous admin mutations can interleave writes too. No fsync either.

**Fix:** funnel all saves through one goroutine/queue; write
`path+".tmp"` → `f.Sync()` → `os.Rename` → fsync dir (pattern `store.
SaveState` already uses). Keep one previous-generation backup.

#### H10 — Time-modulo ID generation → collisions → silent overwrite & cross-user token attribution

`users/users.go:176` (`UnixNano()%1000000` — wraps every ms),
`accounts/accounts.go:593-595` (`%1000000`), `config/config.go:798-800`
(`%100000` — wraps every 100 µs).

- Accounts: `Add` overwrites the map entry, `Normalize` silently **drops
  duplicate IDs on save** — one account's key is permanently lost from the
  config.
- Users: on collision the **old user's bearer token still maps to the new
  user's ID** in `tokenIndex` (`users.go:190-193`) — wrong attribution,
  budget/RPM/model-ACL crossing between users.

**Fix:** `crypto/rand`-backed IDs (16 hex bytes), uniqueness checked under
the lock; never derive identity from wall-clock low bits.

#### H11 — Deterministic panic in aging receipt preview (byte/rune mismatch) on the proxy hot path

`core/internal/aging/receipt.go:43-51`.

```go
if len(text) <= n {  // BYTES (n=1024)
    return text
}
runes := []rune(text)
return string(runes[:n])  // RUNES — panics when len(runes) < 1024
```

~342 CJK characters (3-byte) or ~256 emoji (4-byte) of tool output triggers
slice-out-of-range. `BuildReceipt` runs on the hot path
(`route.go:160 → MaybeAge`), so a conversation containing such a tool result
panics on **every subsequent turn** (http recovers, client retries, panics
again — per-conversation DoS loop).

**Fix:**
```go
runes := []rune(text)
if len(runes) <= n { return text }
```

---

## 3. Medium

### Proxy / routing

| # | Location | Issue | Fix |
|---|---|---|---|
| M1 | `route.go:271-280,449-490` | Mirroring is **synchronous** despite "fire-and-forget" comment — a slow mirror adds its full latency (up to 64 MB drain) to every non-streaming primary request | run mirror in a goroutine with its own timeout-bounded context |
| M2 | `proxy.go:203-222`, `route.go:779-799,467-478` | Body rewrite round-trips through `map[string]any` — every JSON number becomes `float64`; integers >2^53 (seeds, IDs) silently rounded on essentially **every** request (prefixed model ids are the normal case) | `json.Decoder` + `UseNumber()`, or surgically replace only the `"model"` value |
| M3 | `route.go:905-953` + `1200-1231` | `pipeCommandNonStreaming`: `lineScanner` discards a trailing partial line at EOF → if the gateway's final `finish` line (carrying usage) lacks `\n`, usage/finish reason vanish. The streaming sibling handles it (`drain`, `route.go:1116-1129`) | feed `sc.buf` remainder to `conv.FeedLine` after scan |
| M4 | `cache.go:207-248` | `cacheCaptureWriter`: unbounded response buffering (no size cap before discard) + `ReadFrom` infinite-recursion trap (`io.Copy(w, r)` where `w` implements `ReaderFrom` — currently unreachable, future foot-gun) | stop capturing past the cache cap; copy via `io.MultiWriter` |
| M5 | `route.go:99-116`, `store.go:314-371` | Per-user budget check does `Recent(0)` = read+unmarshal the **whole** 5 MB JSONL log per request; `appendJSON` runs `pruneLocked` with an unconditional `os.ReadFile` of the whole file on every append once >64 KB — throughput cliff on the hot path | maintain in-memory rolling per-user monthly spend (reset on month rollover); prune by in-memory earliest-timestamp |
| M6 | `proxy.go:153-162`, `route.go:302,613-615` | `"/"` catch-all forwards **arbitrary paths** to the upstream host with live account keys attached; primary forward hardcodes POST (method param dead) | whitelist known inference paths, 404 the rest; pass method through |
| M7 | `route.go:619-627,732-735,1283-1285` | If all candidates vanish from `Accounts.Get` (admin deleting accounts mid-flight) the loop exits with `lastErr == nil` and `writeBadGateway` nil-derefs (`err.Error()`) | `if lastErr == nil { lastErr = errors.New(...) }`; make `writeBadGateway` nil-safe |
| M8 | `route.go:1091-1162` | `commandToSSEReader`: after a gateway error line, `Read` keeps feeding subsequent lines to the converter before checking `errMsg` — content frames can be delivered **after** the error frame, no terminal `[DONE]` | once `errMsg` is set, stop feeding and jump to drain |
| M9 | `upstream/command.go:485-516`, `upstream/convert.go:519-546` | Upstream NDJSON scanners accumulate lines **without bound** until `\n` — one huge line from a malformed/hostile gateway = unbounded memory on the live proxy path | cap line size (e.g. 16 MB), abort stream on overflow |

### Accounts / quota / store / config

| # | Location | Issue | Fix |
|---|---|---|---|
| M10 | `accounts.go:397-448,203` | Races: `Test()` reads `a.Key/Provider/State` after `r.mu.Unlock()`; `Add` reads `r.threshold` without the lock | snapshot fields under the lock; atomic threshold |
| M11 | `quota/poller.go:117-119,124-146,167-184,219-225` | `Start` after `Stop` panics (re-close of `done`/`stop`); `Stop` blocks up to 30s × N accounts (sequential `pollAll`) | recreate channels in `Start` or make single-shot; cancel in-flight fetches via context; poll concurrently with a small semaphore |
| M12 | `store.go:390-402,407-436` | `pruneLocked`/`trimLocked` close the log, `WriteFile`, reopen — if write/reopen fails they return with `l.f` **closed**; every subsequent `Append` fails until restart (ENOSPC → permanent log loss) | temp+rename; swap handles only after success |
| M13 | `store.go:406-437` | If one record > `max/2`, `trimLocked` finds no newline in the keep window → keeps the whole file forever → every append re-triggers a full rewrite (I/O thrash, unbounded ring) | drop to empty when no line boundary; hard-cap single record size at append |
| M14 | `config.go:752-765` | `LiveConfig.Update` returns the **live** config pointer — any caller mutating it races and bypasses validation (unlike `Get` which clones) | return `cloneConfig(cp)` |
| M15 | `crypto.go:19-28` | Argon2id `t=1, m=64MiB` — below OWASP/libsodium interactive guidance (~t=3 @ 64 MiB); protects paid provider keys against offline brute force of the passphrase | raise `argonTime = 3`; store params in the envelope so old files stay decryptable |

### Admin / web / session

| # | Location | Issue | Fix |
|---|---|---|---|
| M16 | `admin.go:149-156,112` | Admin token accepted via `?token=` on **every** endpoint, and SSE has no alternative → token leaks to browser history, `Referer`, shell history, access logs | SSE: short-lived single-use ticket minted via bearer-auth `POST /api/auth/session/ticket`; sanitize query strings in logs |
| M17 | `admin.go:1491-1505` | Import replaces state wholesale (`*c = *incoming`); can install attacker-chosen `AdminAuth` hashes; drops users without token hashes (see also C1 re-seed) | preserve current `AdminAuth` unless explicit `replaceAdminAuth: true` |
| M18 | `main.go:285-286` | Both HTTP servers have zero timeouts → Slowloris / fd exhaustion | `ReadHeaderTimeout` ~10s + `IdleTimeout`; keep `WriteTimeout=0` only where SSE is served |
| M19 | `admin.go:1633-1644,895,1521` | Data race on `s.opts.WebhookNotifier` (settings PUT vs config import both rebuild it, no serialization) | `atomic.Pointer[notify.WebhookNotifier]` or mutex; stop-then-start under it |
| M20 | `admin.go:585-620,333-364`, `proxy/events.go:72-92` | Each SSE connect spawns a goroutine + **synchronous upstream fetches** (docs scrape!) for the snapshot; no subscriber cap | cap subscribers (e.g. 16, 429 beyond); serve initial snapshot from cached state |
| M21 | `admin.go:862-882` | Settings PUT is whole-struct replace: `proxyToken` can never be cleared (empty = keep); omitted fields revert to defaults; `proxyPort/adminPort/proxyBind` changes persist but only take effect on restart — including `0.0.0.0` LAN bind by any session holder | patch semantics with explicit nulls; confirmation flag for non-loopback bind |
| M22 | `admin.go:1476,1646-1650` | No request-body limits on admin endpoints (`io.ReadAll` unbounded in import) | `http.MaxBytesReader` (10 MB import, 1 MB others) |

### Vision / aging

| # | Location | Issue | Fix |
|---|---|---|---|
| M23 | `aging/aging.go:100-105` | Frontier off-by-one: `len(toolIdx) > frontier` — with **exactly** N tool results the protect set is empty and all are eligible, contradicting the spec ("last N always protected") | `>=` (or slice `min(frontier, len)` of the tail unconditionally) |
| M24 | `aging/aging.go:128,155,245-266` | Mixed-content tool results (text **plus** image parts): text is aged and `Content` is replaced with a plain string — non-text parts destroyed | skip aging (or rewrite only text parts in place) when non-text parts exist |
| M25 | `vision/bridge.go:357-413` | In-flight dedup: waiters block on bare `<-ent.done` with **no `ctx.Done()` select** (leader can run ~18 min worst case); leader cleanup has **no defer** — a panic in `runChain` leaves `done` unclosed and the entry undeleted → all current/future waiters for that key block forever | waiters: select on `ctx.Done()`; leader: defer cleanup; `recover` in the pool goroutine |
| M26 | `vision/engine.go:347-354,355-407,471-504` | `lineReader.Next()` buffers without bound (8 MB cap only checked after a full line; one huge NDJSON line blows past it); 400 (`upgrade_required`) retried 3× instead of failing fast | bound the line buffer; treat all 4xx except 408/425/429 as non-retryable |

### Flutter app

| # | Location | Issue | Fix |
|---|---|---|---|
| M27 | `app/lib/core/api_client.dart:551-576` | SSE parser splits each TCP chunk into lines independently — a `data:` line fragmented across chunks is corrupted/dropped; multi-line `data:` joined without `\n`. Happens whenever a large `state` event fragments | persistent line buffer across chunks; join multi-line `data:` with `\n` per spec |
| M28 | `app/lib/core/providers.dart:105-132` | `AppState.fromJson` (unconditional casts) runs inside the SSE `onData` with no try/catch — one malformed event → unhandled zone error (crash in debug, UB in release) | wrap in try/catch + log/skip; add `PlatformDispatcher.onError` safety net |
| M29 | `app/lib/core/sidecar_manager.dart:235,279-304` | Restart backoff defeated: `_restartDelaySec` resets to 1 on every **spawn** success, so a crash-looping core restarts forever at ~1–3 s; health loop kills the process on the **first** failed probe at t+2 s (slow startup → kill→restart→kill cycle); no give-up/circuit breaker | reset backoff only after sustained health; startup grace period (~10–15 s); terminal "crashed" status after N failures |
| M30 | `app/lib/core/sidecar_manager.dart:239-244` | `process.stdin.writeln(_token)` unawaited (broken pipe if core exits early → unhandled async error); stdout/stderr `utf8.decoder` listeners have no `onError` (one invalid byte in a Go panic trace → app-wide crash) | guard stdin writes; `onError` handlers / `allowMalformed` |
| M31 | `sidecar_manager.dart` + `main.dart:66-82` | Orphaned `goproxyd` from a crashed app session holds 4880/4881; new instance fails to bind and restarts forever — no detection/adoption/kill | probe `/healthz` on startup; adopt or kill via a `goproxyd.pid` written in the data dir |
| M32 | `sidecar_manager.dart:189,348-363`, `providers.dart:29-35` | Ports read from config once; changing ports via Settings strands REST/SSE/health on old ports → permanent restart loop | re-read ports after settings change; rebuild client providers |
| M33 | `app/lib/core/instance_lock.dart:26-46` | TOCTOU race: two concurrent launches both pass `exists→read→alive→delete→write`; `release()` can delete a successor's lock | real file lock (`RandomAccessFile.lock(FileLock.exclusive)`), auto-released on crash |
| M34 | `app/lib/main.dart:30-41` | Second-instance path focuses *its own* window, not the running one (no IPC) — misleading no-op | sentinel file / localhost socket handoff, or exit quietly |
| M35 | `app/lib/tray/tray_controller.dart:87-101,308-314` | Tray-less Linux (`GOPROXY_NO_TRAY=1`, missing libayatana): close hides the window with no way to reopen or quit — user locked out | enable hide-on-close only when tray is available; otherwise close = quit |

---

## 4. Low

### Core

1. **`session.go:140-145`** — `equal()` short-circuits on length before
   `subtle.ConstantTimeCompare`, partially defeating it. Compare
   `sha256(a)` vs `sha256(b)` instead.
2. **`main.go:64-66`** — `--password` / `--admin-token` in argv are visible
   in `/proc/<pid>/cmdline` and `ps`. Prefer stdin/env/file (stdin path
   already exists for the token).
3. **`crypto.go:55-128`** — GCM envelope has **no AAD**: kdf/version/salt/
   nonce aren't authenticated; `env.Version` never checked; params not
   recorded → silent rollback of the whole envelope to an older captured
   version. Add AAD over `kdf||version||salt||nonce||params`; validate salt
   length; monotonic version counter.
4. **`crypto.go:38,48,78,111`** — derived keys never zeroed after use.
5. **`config.go:66-73`** — no-password mode stores all keys plaintext under
   only `0600`; consider explicit `--insecure-plaintext` flag or
   machine-local key.
6. **`upstream/errors.go:40-53`** — `retryAfterSecs` doesn't implement the
   HTTP-date form its doc comment advertises (returns 0).
7. **`upstream/errors.go:187`** — `A || B && C` precedence: "insufficient
   credits" at **any** status classifies as usage-limit → cooldown/failover
   on transient errors (compounded by `quotaWindowName("")` defaulting to
   monthly). Add explicit parentheses matching intent.
8. **`upstream/errors.go:70,141`** — `Error.Raw` retains up to 1 MB of
   upstream body and is JSON-exported (admin/SSE/webhook); cap/redact.
9. **`store.go:131-136,165-227`** — `SetBodiesMax` swaps `s.Bodies` without
   synchronization; closes old log before reopen succeeds.
10. **`store/timeseries.go:47-50`** — division by `int64(bucketSize.Seconds())`
    → sub-second bucket = divide-by-zero panic; validate ≥1 s.
11. **`accounts.go:636-651`, `store.go:249-263`** — `RestoreState` copies
    arbitrary `State` strings/quota values from `state.json` into live state
    without validation.
12. **`accounts.go:262-297`** — `Update` accepts a new key without probing
    and never clears `Invalid`; a replaced revoked key stays flagged until
    restart. Probe on key change.
13. **`poller.go:90-91,197`** — backoff maps never cleaned on account delete
    (slow leak); `rand.Int63n(interval/4)` panics for tiny intervals.
14. **`config.go:554-598`** — no upper bound on `PollIntervalSec`,
    `ResponseCacheMaxMB`, `ReplayMaxBodiesMB` (the `int64(mb)<<20` shifts
    overflow past ~8.8 TB configs).
15. **`upstream/command.go:112-128`** — percent clamped at 100 but not 0 →
    negative usage possible in UI.
16. **`proxy.go:170`** — `handleHealthz` dereferences `Live()` without the
    nil guard used everywhere else; `proxy.go:234-250` writes JSON with
    `Content-Type: text/plain`.
17. **`route.go:88,1283`** — proxy-token compare uses `!=` (non-constant
    time); upstream error text (incl. full URLs from `url.Error`) passed to
    clients unredacted. Low risk on loopback; revisit if LAN bind is used.
18. **`route.go:641-643,876-887`** — mid-stream `io.Copy` errors discarded;
    failed streams recorded as clean 200s (observability gap).
19. **`aging/state.go`** — orphan `.stage.*` files never GC'd (regex matches
    only final names); expiry scans the whole dir under mutex on the hot
    path; `evictOldest` sorts by hash, not time.
20. **`users/users.go:431-439,470-483`** — limiter re-inserted for deleted
    users; `MonthlySpend` compares `.Year()/.Month()` without Location
    normalization (month-boundary bucket drift).
21. **`vision/cache.go:73-94`** — expiry cleanup under `if !ok` is inverted
    (effectively unreachable); expired readings linger until a `Put` evicts.
22. **`notify/webhook.go:180`** — URL logged with possible embedded
    `user:pass@` userinfo; all non-2xx retried including permanent 4xx; race
    on `n.cancel` in `Stop`.
23. **`web`/`session` hardening** — no CSP/`X-Frame-Options`/
    `X-Content-Type-Options` headers; session token in `localStorage` for a
    fixed 24 h (no idle timeout, not invalidated on password change).
    XSS posture is currently good (`escapeHtml` used consistently in
    `app.js`), but add CSP before that changes.
24. **`config/redact.go:11-18`** — redaction only catches `sk-`-style keys
    and literal `x-api-key:`; JSON-shaped `"Authorization": "…"` slips
    through when capture is enabled. Defense-in-depth only.

### Flutter app

25. **`api_client.dart:140-147`, `providers.dart:29-35`** — throwaway `Dio`
    per `testKey` never closed; no `ref.onDispose(client.dispose)`.
26. **`accounts_tab.dart:277-289`** — "reveal key" always shows the masked
    key (`getState` runs with `showKeys=false`); feature is a no-op. Make a
    one-off `getState(showKeys: true)` for the dialog only.
27. **`providers.dart:285`** — `updateAccount`: `key.substring(key.length-4)`
    throws `RangeError` for keys shorter than 4 chars (createAccount guards,
    update doesn't).
28. **`providers.dart:492-495`, `models.dart:1041-1063`** —
    `copyWith(token: null)` means "keep", so the intent to scrub a
    regenerated one-time token silently fails.
29. **`providers.dart:176-188`** — every SSE event (incl. per-request
    `request.done`) enqueues a full state fetch; no debounce/coalescing; the
    "never clobber optimistic state" comment has no implementation.
30. **`api_client.dart:520-548`** — `SseClient.close()` doesn't abort the
    in-flight HTTP stream (socket + decode loop linger); `onReconnect` fires
    on first connect; permanent 401 retries forever.
31. **`instance_lock.dart:61-76`** — Windows pid-liveness via `tasklist`
    substring match (false positives; pid reuse).
32. **`notifications.dart:19-23`** — only `linux:` init settings →
    notifications silently dead on Windows/macOS.
33. **`providers.dart:572-585`** — backup dir from `$HOME` only (unset on
    Windows → exports land in temp); POSIX separators hardcoded.
34. **`accounts_tab.dart:949-1024`** — `setState` after `await` without
    `mounted` checks; fire-and-forget notifier calls rethrow unhandled.
35. **Misc** — `main.dart:_quit` never disposes the `ProviderContainer`;
    Windows spawn flashes a console window (`ProcessStartMode.normal`);
    `WindowName.fromWire` silently maps unknowns to `monthly`.

---

## 5. Suggested fix order

**Immediate (security):** C1 (rotate + remove default creds, purge git
history) → H1 (settings/export secret leak) → H2 (webhook SSRF/redirect
secret) → H4 (lockout by IP) → H3 (gzip cache DoS). These five compose into
full local takeover of paid API keys and become network-exposed the moment
`proxyBind` is set to LAN (a settings option any session holder can flip
today — M21).

**Week 1 (data loss & correctness):** H9 (atomic config save), H10
(random IDs), H11 (receipt panic), H8 (usage sniffing → budget
enforcement), H5/H6 (cache keying + race), H7 (router locks).

**Week 2+:** M-series grouped by subsystem; Flutter M27–M35 (SSE framing,
crash-safe event handling, real restart backoff, daemon adoption).

## 6. Process suggestions

- **CI:** add `go test -race ./...` and `go vet` (a race detector run would
  catch H6/H7/M10/M19 immediately); `gosec` or `golangci-lint` for the
  timeout/MaxBytesReader class; `flutter analyze` already present — keep.
- **Fuzz targets:** `preview()` (receipt), both NDJSON line scanners, SSE
  parser (Dart) — all are hot-path parsers fed by untrusted upstreams.
- **SECURITY.md + rotate policy:** document what "LAN bind" exposes and
  gate it behind an explicit confirmation flag.
- **BUGS.md:** append verified entries from this review (B1's format works
  well — keep it).
- **Secrets hygiene:** never ship default credentials; consider `git
  filter-repo` for history cleanup of `<redacted>`.

## 7. What checked out clean

- All upstream HTTP calls: deferred `Body.Close()`, bounded `LimitReader`,
  cancellable contexts; probe goroutines joined via `WaitGroup`.
- `EventBus`: non-blocking sends under mutex; `close(ch)` only after removal
  — no send-on-closed-channel.
- Auth rewrite deletes both headers before re-applying; hop-by-hop headers
  skipped on forward; 32 MB request cap sound.
- GCM tamper/wrong-password detection works; `VerifyPassword` constant-time;
  nonce is `crypto/rand` fresh per save; account `Key` fields `json:"-"`.
- Admin listener always loopback (`proxyBind` affects only the proxy port);
  empty admin token fails closed at startup; no CORS headers emitted
  (cross-origin reads fail); web static serving has a real traversal guard.
- Vision cache LRU accounting consistent; evidence fencing/truncation sound;
  aging file names sha256-only (no traversal).
- Docs cache/singleflight correctly synchronized.
