# GoProxy — Feature Ideas & Gap Analysis

> **Archived.** Moved to `docs/archive/` in the docs cleanup. Historical notes; not maintained. Current state: `AGENTS.md`, `docs/architecture.md`, `docs/runbook.md`.

> A prioritized list of candidate features for the GoProxy dual-provider proxy
> (OpenCode Go + Command Code GOAT). Each entry notes what already exists,
> what the feature would add, the effort/risk, and why it matters for this
> single-user local tool. This is a living backlog — nothing here is committed
> to; we pick items as needed.

---

## 1. Current feature inventory (what exists today)

Everything below is implemented and tested (Go + Flutter):

### Core daemon (`goproxyd`)
- **Proxy surface:** `/v1/responses`, `/v1/chat/completions`, `/v1/messages`
  (with `x-api-key` + `anthropic-version` auth rewrite), `/v1/models`,
  `/healthz`, pass-through catch-all. 32 MB body cap, SSE chunk-flush
  streaming, 120 s response-header timeout.
- **Failover / router:** exact-model pins → wildcard `*` → global order;
  switch-threshold eligibility (0.50–1.00, default 98%); per-account
  cooldowns with `retry-after`-derived reset; transparent retry on
  `GoUsageLimitError` / 401 / 429 / 5xx (≤2 class retries); best-effort
  picks; synthesized `429 GoUsageLimitError` with earliest-reset
  `retry-after`; routing kill-switch pause/resume; manual "preferred
  account" override; immutable snapshot (lock-free pick path).
- **Quota poller:** 3 windows (rolling / weekly / monthly), provider-aware
  fetchers (OpenCode `/v1/usage`, Command Code credits), fast mode (15 s)
  while the UI is connected, exponential backoff + jitter, immediate re-poll
  on limit errors, state machine `unknown → ok → near-limit → rate-limited`,
  persisted last-known state.
- **Users:** API user registry (CRUD, SHA-256-hashed bearer tokens,
  regenerate, enable/disable, LastSeen), request attribution by presented
  token on the proxy path.
- **Store:** JSONL `requests.log` (5 MB ring + 30-day retention) with
  content-free records (model / account / user / status / latency / tokens /
  error); `state.json` non-secret snapshot.
- **Stats:** `/api/stats` (totals, per-user, per-model incl. provider + TPS,
  per-user×model) and `/api/stats/timeseries` (per-user token buckets,
  5m–1h resolution, user + model filters).
- **Config:** encrypted at rest (Argon2id → AES-256-GCM) or plaintext dev
  mode, schema v1, price table shipped as config JSON, `ProxyToken`
  enforcement, notifications toggle.
- **Admin API** (loopback 4881, token-auth): `/api/state`, `/api/events`
  (SSE), accounts CRUD + `{id}/test` + `order`, routing GET/PUT, settings
  GET/PUT, requests, users CRUD + `regenerate-token`, stats + timeseries,
  `recheck`, `refresh-models`, `refresh-catalog`, `pause` / `resume`.
- **Upstreams:** OpenCode Go client (3 API formats + 24 h catalog cache +
  docs scraper with 4 h cache), Command Code gateway (NDJSON → OpenAI SSE
  conversion, stable `threadId` for prompt-cache hits, catalog probe at
  add-time), GOAT pricing catalog with per-model monthly allowances +
  DeepSeek peak rates.

### Flutter app
- 6 tabs: Dashboard, Statistics, Accounts, Routing, Settings, Models + tray
  (clock icon, state tinting, native menu), desktop notifications
  (account-limited, all-limited), per-user usage chart popup, error log
  dialog, Users sub-tab, model detail dialog with price tiers, Best Price
  dual-provider view.

### Known gaps in the current design
- `state.json` doesn't persist users' LastSeen (it lives in config).
- ARCHITECTURE.md §14 open questions (Zen free-model emergency fallback,
  >7-day log retention) remain open.

---

## 2. What comparable tools offer (research baseline)

Researched: LiteLLM, Portkey, OpenRouter / one-api / new-api, Kong/APISIX,
Aider, Continue.dev. Features those tools have that GoProxy does not:

- Request / prompt caching (local, semantic)
- Per-key / per-user budgets + rate limits
- Model access control (which user can use which model)
- Cost estimation per request
- PII / request redaction rules
- Backup / restore / export
- Health / uptime metrics + observability export (Prometheus / OTel)
- Traffic mirroring / canary
- Alerting to external channels (webhook / email)
- Load shedding / time-of-day scheduling
- Request replay

---

## 3. Prioritized feature backlog

### HIGH value / low effort (reuse existing components)

#### H1. Cost-per-request estimation + per-user monthly budgets
- **What exists:** per-request token parsing, per-model price table,
  per-model monthly allowances, users registry, stats aggregation.
- **Add:** `estimatedCost` on `RequestRecord`; a per-user monthly budget
  enforced at pick time; budget display in Statistics + dashboard.
- **Why:** the single highest-leverage feature for a cost-management tool —
  prevents surprise over-spend on the GOAT $70 window.
- **Effort:** low. **Risk:** estimator is display-only; must stay honest.

#### H2. Per-user rate limits
- **What exists:** `routeInference` reads the bearer token before routing.
- **Add:** requests-per-minute / tokens-per-second caps per user, enforced
  before `router.Pick`.
- **Why:** protects accounts from runaway agent loops.
- **Effort:** trivial. **Risk:** none.

#### H3. Model access control per user
- **What exists:** users registry + router snapshot.
- **Add:** per-user allow/deny model lists, enforced in `Pick`.
- **Why:** lets you give a user only DeepSeek, not GPT-5.6 Luna, etc.
- **Effort:** low–medium.

#### H4. Backup / restore / export
- **What exists:** config save/load (encrypted + plaintext), request log.
- **Add:** one admin endpoint + Settings button for config backup/restore and
  requests.log export (JSONL/CSV).
- **Why:** answers long-term retention without keeping 5 MB forever in memory.
- **Effort:** low.

#### H5. Cost + latency on the dashboard live line
- **What exists:** latency + tokens already rendered.
- **Add:** the per-request estimated cost.
- **Why:** instant feedback while coding.
- **Effort:** trivial.

### MEDIUM (useful, more involved)

#### M1. Local response cache
- Upstream prompt caching already exploited (stable `threadId`). A local
  hash-based cache for identical requests is doable but riskier for
  streaming agents (cache invalidation, tool calls).
- **Effort:** medium. **Risk:** correctness.

#### M2. Request replay + traffic mirroring
- Great for debugging routing/failover; streaming bodies make it medium.
- **Effort:** medium.

#### M3. Observability export
- Stats are computed on-demand from the log; add a Prometheus/OTel or JSONL
  export endpoint.
- **Effort:** medium.

#### M4. PII / request redaction rules
- The tool never persists prompts already; a configurable redaction layer is
  a privacy nicety.
- **Effort:** medium.

#### M5. External alerting (webhook / email)
- Local notifications exist; add a webhook on `all.limited` / account-limited
  events.
- **Effort:** medium.

### LOW / not applicable (enterprise multi-tenant)

- Virtual keys with per-key billing, SSO/RBAC, org/workspace provisioning,
  guardrail marketplaces, Kong-style plugin architecture, audit logs —
  all conflict with the single-user loopback design.

---

## 4. Vision handling (separate track — investigated, not decided)

Goal: keep DeepSeek (cheap) as the main model; handle images only when
needed.

- **Current:** a `vision` subagent pinned to `gpt-5.6-luna` in the opencode
  planner config; the planner delegates image tasks via the `task` tool.
  Verified working through the proxy.
- **Ecosystem research:** the standard approach is agent-level subagent
  delegation (which we have). No mainstream gateway does content-based
  vision routing (LiteLLM only classifies text complexity; Aider requires a
  vision model; Continue routes by role).
- **Possible (net-new) idea:** proxy-side image detection that auto-delegates
  image requests to a vision-capable model, or extracts image→text (OCR)
  before forwarding to DeepSeek. Not needed now per decision; recorded for
  later.

---

## 5. Recommended next picks

1. **H1 — cost-per-request + per-user monthly budgets** (builds directly on
   the price table + stats you already have; most aligned with the tool's
   purpose).
2. **H5 — cost on the dashboard live line** (trivial win alongside H1).
3. **H2 — per-user rate limits** (cheap account protection).
4. **H4 — backup/restore/export** (data safety + long retention).
5. **H3 — model access control per user** (fits the user-management story).

We can pick from this list whenever ready.
