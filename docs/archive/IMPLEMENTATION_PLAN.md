# GoProxy — Implementation Plan

> **Archived.** Moved to `docs/archive/` in the docs cleanup. Historical notes; not maintained. Current state: `AGENTS.md`, `docs/architecture.md`, `docs/runbook.md`.

> Sequential execution plan for the FEATURES.md backlog. Each feature is
> implemented, tested (Go + Flutter), and verified before the next starts.
> The order below is the agreed sequence.

---

## Order of execution

1. **H1 — Cost-per-request + per-user monthly budgets**
2. **H5 — Cost on the dashboard live line** (pairs with H1, trivial)
3. **H2 — Per-user rate limits**
4. **H3 — Model access control per user**
5. **H4 — Backup / restore / export**
6. **M1 — Local response cache**
7. **M2 — Request replay + traffic mirroring**
8. **M3 — Observability export**
9. **M4 — PII / request redaction rules**
10. **M5 — External alerting (webhook)**

Each section: goal, what exists, exact changes (Go core + Flutter app),
tests, and verification.

---

## H1 — Cost-per-request estimation + per-user monthly budgets

### Goal
Estimate the USD cost of every proxied request, accumulate per-user monthly
spend, and enforce a configurable per-user monthly budget at routing time so
a user can't over-spend.

### What exists
- Per-request token parsing (`proxy/usage.go`) → `store.Tokens` on
  `RequestRecord`.
- Per-model price table (`config.DefaultPriceTable`, `PriceRow`) with
  `Input/Output/CacheRead/CacheWrite` per-1M tokens.
- GOAT catalog with per-model prices + monthly allowances.
- Users registry (`internal/users`), stats aggregation, `routeInference`
  reads the bearer token.

### Changes — Go core
1. **`store.RequestRecord`**: add `EstimatedCost float64` (json
   `estimatedCost,omitempty`).
2. **`proxy/route.go`**: after `forwardWithRetry` returns tokens, compute
   `rec.EstimatedCost` via a new `estimateCost(model, tokens)` helper that
   looks up the price table (fall back to a conservative flat rate for
   unknown models).
3. **`config`**: add `Budget` (USD, 0 = unlimited) to `config.User`;
   `users.User` gains a `MonthlySpend` accumulator (persisted in config, or
   recomputed from the request log — recompute is simpler and honest).
4. **`router`**: at `Pick` time, if the chosen account's user has a budget
   and accumulated spend + estimated cost would exceed it, mark the user as
   over-budget (a new state) and fail the request with a 429-style error (or
   route to another user/account if eligible).
5. **`admin`**: `/api/stats` per-user gains `monthlyBudget`, `monthlySpend`;
   expose the budget via `/api/users` PUT.

### Changes — Flutter
- `UserView` + `UserStats` gain budget/spend fields.
- Statistics per-user rows show `$spend / $budget` with a progress bar.
- Accounts → Users: edit a user's budget.

### Tests
- Go: `estimateCost` unit tests (known/unknown model); budget-enforcement
  test in `route`/`router` (over-budget user rejected); stats aggregation
  includes spend.
- Flutter: users pane budget display; statistics budget bar.

### Verify
- `go test ./...`, `flutter test`, live request → log has `estimatedCost`,
  stats show spend, over-budget user blocked.

---

## H5 — Cost on the dashboard live line

### Goal
Show the per-request estimated cost on the dashboard's live request line.

### What exists
- Live line already renders latency + tokens (`dashboard_tab.dart`).

### Changes — Flutter only
- `RequestRecord` already has `estimatedCost` (from H1) — render it as
  `$0.01` on the live line and in the request log dialog.

### Tests
- Widget test: live line shows cost when present.

---

## H2 — Per-user rate limits

### Goal
Cap requests-per-minute and/or tokens-per-second per user.

### What exists
- `routeInference` reads the bearer token before routing; users registry.

### Changes — Go core
1. **`config.User`**: add `RPM int` and `TPM int` (0 = unlimited).
2. **`internal/users`**: add a sliding-window rate limiter per user (simple
   in-memory counters with timestamps).
3. **`proxy/route.go`**: after resolving the user, check the limiter; if
   exceeded return a 429 with a clear message (and record it in the log).

### Changes — Flutter
- Accounts → Users: edit RPM/TPM.

### Tests
- Go: limiter unit tests (burst, window reset); route test returns 429 when
  over the limit.
- Flutter: users pane shows/edits limits.

---

## H3 — Model access control per user

### Goal
Allow/deny which models each user can use.

### What exists
- Users registry, router snapshot (Pick path).

### Changes — Go core
1. **`config.User`**: add `AllowedModels []string` (empty = all) and
   `DeniedModels []string`.
2. **`router`**: in `Pick`, if the user has restrictions and the model isn't
   allowed, return a synthesized 403 error.
3. **`proxy`**: pass the resolved user id into `Pick` (extend the router
   snapshot to carry per-user model access).

### Changes — Flutter
- Accounts → Users: edit allowed/denied model lists.

### Tests
- Go: router test — allowed/denied/empty behavior.
- Flutter: users pane editing.

---

## H4 — Backup / restore / export

### Goal
Backup/restore config, export the request log.

### What exists
- Config save/load (encrypted + plaintext), JSONL request log.

### Changes — Go core
1. **`admin`**: `GET /api/export/config` (download config JSON), 
   `POST /api/import/config` (restore), `GET /api/export/requests`
   (download requests.log JSONL or CSV).
2. Sanitize: export omits keys unless a flag is set.

### Changes — Flutter
- Settings tab: Backup / Restore / Export buttons.

### Tests
- Go: export/import round-trip, key masking.
- Flutter: settings buttons trigger the right calls.

---

## M1 — Local response cache

### Goal
Cache identical requests to avoid re-billing.

### What exists
- Upstream prompt caching (stable threadId).

### Changes — Go core
1. Key = hash(model + normalized messages + max_tokens + temperature).
2. Store non-stream responses in an LRU (bounded, in-memory or small file).
3. On hit, replay the cached SSE/JSON response; skip upstream.

### Risks
- Tool-call correctness, cache invalidation. **Default off**, opt-in setting.

### Tests
- Go: cache hit/miss, invalidation, bounded size.

---

## M2 — Request replay + traffic mirroring

### Goal
Debug routing/failover by replaying a past request or mirroring live traffic
to a second account.

### What exists
- Request log (but no bodies — privacy). Replay needs bodies, which are
  **never persisted** today. This feature conflicts with the privacy model.

### Design decision needed
- Replay requires storing request bodies (or a "capture mode" that records
  them temporarily). Mirroring can be done without storing (copy the body in
  memory and send to a second account silently).

### Suggested scope
- **Traffic mirroring only** (no body persistence): a setting that sends a
  copy to a "mirror account" and logs the mirrored outcome.
- Skip request replay (needs body capture) unless you explicitly want to
  relax the no-prompt-storage rule.

---

## M3 — Observability export

### Goal
Export stats/metrics for external monitoring.

### What exists
- On-demand stats from the request log.

### Changes — Go core
- `GET /metrics` (Prometheus text format) with request/token/error counters
  per model/user, or `GET /api/export/stats.json` (full JSONL export).
- Prometheus is the standard; JSONL export is simpler and fits the app.

### Tests
- Go: metrics endpoint returns valid format; counters increment.

---

## M4 — PII / request redaction rules

### Goal
Configurable redaction of sensitive content.

### What exists
- The tool never persists prompts — there's nothing to redact on disk.

### Design decision needed
- Redaction only matters if we start storing bodies (e.g. M2 replay) or
  logging errors that may contain content. As-is, this is low priority.

### Suggested scope
- Add a `redact` setting applied to any stored `Error`/metadata fields
  (e.g. strip api-key-like patterns from error strings before logging).

---

## M5 — External alerting (webhook)

### Goal
Notify external systems on important events.

### What exists
- Local desktop notifications on `account.state` / `all.limited` events.

### Changes — Go core
- Add `Settings.WebhookURL` (optional). On `EventAllLimited` /
  `EventAccountState` (rate-limited), POST a JSON payload to the webhook
  (fire-and-forget, timeout, retry once).

### Changes — Flutter
- Settings: webhook URL field.

### Tests
- Go: webhook fired on all-limited event (httptest).

---

## Cross-cutting notes
- Every feature keeps the **no-prompt-storage** privacy rule unless a feature
  explicitly requires otherwise (only M2 replay does — gated by a capture
  mode).
- All new user fields (budget, rate limits, model access) live on
  `config.User` and flow through `config.Normalize`/`Validate` for
  backward compatibility.
- Each feature ships with Go + Flutter tests and is verified live before the
  next starts.
