# Statistics Page Rework Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Correct speed/first-token metrics, per-session token statistics and a readable one-page Statistics view.

**Architecture:** The proxy adds session id, first-byte time, paused time and stream flag to each request record. `store` computes the corrected aggregates, a per-session roll-up and a zero-filled time series; `admin` exposes them (with user/session filters and session names from the registry). The web page is rebuilt as summary cards → stacked-bar activity chart → sessions/models/users tables.

**Tech Stack:** Go 1.24 (module `github.com/goproxy/goproxy-core`, `core/`), embedded vanilla JS/CSS/SVG web UI (`core/internal/web/web/`), Playwright (Python) for headless checks.

**Spec:** `docs/superpowers/specs/2026-12-15-statistics-page-design.md`

## Global Constraints

- New record/API JSON fields are additive (`omitempty` on records); old log lines must still parse.
- No new dependencies; the web UI stays vanilla JS + SVG, built from the existing `charts.js`/`format.js` helpers.
- CSP is `style-src 'self'`: no `style="…"` attributes in generated HTML; size things with SVG attributes or CSS classes.
- Statistics stay content-free: no prompt/response text beyond the session name the Sessions page already shows.
- All new admin routes go through `s.auth(...)`.
- Speed sample: `stream && 200<=status<300 && output>=32 && (latencyMs-firstTokenMs)>=250`; speed = Σoutput ÷ Σ(latencyMs−firstTokenMs)/1000.
- First token = median of `firstTokenMs − pausedMs` over streamed 2xx records with `firstTokenMs>0`.
- Buckets: hours 1→2m, 24→30m, 168→6h, 0 (All)→24h; other values → hours*60/48 minutes rounded up to a whole minute.
- Session names kept 14 days (`sessions.KeepFor = 14*24h`); Sessions page listing stays `Retention = 25h`.
- Branch `feature/statistics-page`; commits end with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`.

## Review Focus

1. Logs mixing old records (no new fields) with new ones → speed/first token use only new records, `measuredSince` names the first measured one, no NaN/Inf anywhere (Task 3 test `TestStatsOldRecordsExcludedFromSpeed`).
2. A request held by the peak pause → its pause is excluded from first token and speed (Task 1 test `TestRecordTimingExcludesPause`, Task 3 test `TestFirstTokenMedianExcludesPause`).
3. Non-streamed 200s, errors and 499 cancels → never speed samples (Task 3 test `TestSpeedSamplesOnlyStreamedSuccess`).
4. Subagent records whose parent never made a request itself → rolled up under the parent id, named by short id when the registry has no name (Task 3 `TestSessionRollupIncludesSubagents`, Task 5 `TestStatsSessionNamesFromRegistry`).
5. A window with no traffic (fresh install, quiet hour) → API returns zero-filled buckets and empty maps, page shows empty states, not errors (Task 4 `TestSeriesZeroFilledWhenEmpty`, Task 7 screenshot step).

---

### Task 1: Record session id, first-byte time, paused time, stream flag

**Files:**
- Modify: `core/internal/store/store.go` (RequestRecord)
- Modify: `core/internal/proxy/route.go` (main handler around the peak-pause block and `forwardWithRetry` call), `core/internal/proxy/sessions_peak.go`
- Test: `core/internal/proxy/stats_fields_test.go` (new)

**Interfaces:**
- Produces: `RequestRecord` fields `SessionID string "sessionId"`, `ParentSessionID string "parentSessionId"`, `FirstTokenMS int64 "firstTokenMs"`, `PausedMS int64 "pausedMs"`, `Stream bool "stream"` (all omitempty).
- Produces: `type firstByteWriter struct{ http.ResponseWriter; first time.Time }` with `Write` recording the first non-empty write time and forwarding `Flush`.

- [ ] **Step 1: Write the failing tests** in `stats_fields_test.go`, using `newFailoverHarness` + `odWire` (as `peakHarness` does) with `o.Store` set to `store.New(t.TempDir())` and `o.Sessions = sessions.New("")`:
  - `TestRecordCarriesSessionAndTiming`: `sessionPost(t, url, "ses_a", "ses_p", chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true))`; the last record has `SessionID=="ses_a"`, `ParentSessionID=="ses_p"`, `Stream==true`, `FirstTokenMS>0`, `FirstTokenMS<=LatencyMS`, `PausedMS==0`.
  - `TestRecordTimingExcludesPause`: schedule always in peak (`alwaysPeak(t)`), `peakKeepAlive=20ms`, session paused, release after ~150ms by `reg.SetPausePeak(id,false)`; record has `PausedMS>=100` and `FirstTokenMS>=PausedMS`.
- [ ] **Step 2: Run** `go test ./internal/proxy -run 'TestRecordCarriesSessionAndTiming|TestRecordTimingExcludesPause' -count=1` — Expected: compile FAIL (fields undefined).
- [ ] **Step 3: Implement.** Add the fields; in the handler set `rec.SessionID/ParentSessionID` from `sc` (nil-safe) and `rec.Stream = requestIsStreaming(body)`; measure the hold (`holdStreamForOffPeak` and `waitForOffPeak` branches) into `rec.PausedMS`; wrap `w` in `firstByteWriter` immediately before `forwardWithRetry` and set `rec.FirstTokenMS = first.Sub(start).Milliseconds()` when `first` is set.
- [ ] **Step 4: Run** the two tests, then `go test ./internal/proxy -count=1` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(proxy): record session id, first-byte and paused time per request`.

### Task 2: Keep session names for 14 days

**Files:** Modify `core/internal/sessions/sessions.go`; Test `core/internal/sessions/sessions_test.go`

**Interfaces:** Produces `const KeepFor = 14 * 24 * time.Hour`; `Get(id)` returns sessions up to `KeepFor` old; `List(now)` unchanged (25 h).

- [ ] **Step 1: Write** `TestFlushKeepsNamesForTwoWeeks`: observe `old` at now−3 days and `ancient` at now−15 days, `Flush`; `List(now)` contains neither, `Get("old").Name != ""`, `Get("ancient").ID == ""`.
- [ ] **Step 2: Run** `go test ./internal/sessions -run TestFlushKeepsNamesForTwoWeeks -count=1` — Expected: FAIL (`old` pruned).
- [ ] **Step 3: Implement**: prune with `KeepFor` in `Flush`; `List` keeps filtering by `Retention`.
- [ ] **Step 4: Run** `go test ./internal/sessions -count=1` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(sessions): keep session names 14 days for statistics`.

### Task 3: Correct aggregates, per-session roll-up, user filter

**Files:** Modify `core/internal/store/stats.go`; Test `core/internal/store/stats_speed_test.go` (new)

**Interfaces:**
- Consumes: Task 1 record fields.
- Produces: `type StatsQuery struct{ Since time.Time; UserID string }`; `func BuildStatsQuery(recs []RequestRecord, q StatsQuery) *Stats`; `BuildStats(recs, since)` = `BuildStatsQuery(recs, StatsQuery{Since: since})`.
- Produces on `Stats`: `FreshInputTokens int "freshInputTokens"`, `EstimatedCost float64 "estimatedCost"`, `SpeedTPS float64 "speedTps"`, `SpeedSamples int "speedSamples"`, `FirstTokenMS int64 "firstTokenMs"`, `MeasuredSince *time.Time "measuredSince,omitempty"`, `OldestRecord *time.Time "oldestRecord,omitempty"`, `Users []UserRef "users"` (every user in the window before the user filter; `UserRef{UserID "userId", UserName "userName"}`), `PerSession map[string]*SessionStats "perSession"`.
- Produces on `ModelStats` and `UserStats`: `FreshInput int "freshInput"`, `EstimatedCost float64 "estimatedCost"` (ModelStats), `SpeedSamples int "speedSamples"`, `FirstTokenMS int64 "firstTokenMs"`; `ModelStats.TPS` (`"tps"`) now = generation speed (0 when unmeasured). `RequestsPerSec` is removed (no users).
- Produces: `type SessionStats struct{ ID "id"; Name "name" (set by admin); Model "model" (most requests); Requests; Tokens; TokensIn; TokensOut; FreshInput; CacheReadTokens; ErrorRequests; EstimatedCost; TPS "tps"; SpeedSamples; FirstTokenMS; Subagents int "subagents"; FirstSeen, LastSeen time.Time }` keyed by root id (`ParentSessionID` else `SessionID`; records with neither → key `""`, the "Other traffic" group).

- [ ] **Step 1: Write the failing tests** (`stats_speed_test.go`):
  - `TestSpeedUsesGenerationTime`: one record stream, 200, output 1000, latency 11000, firstToken 1000 → model `TPS == 100`, `Stats.SpeedTPS == 100`, `SpeedSamples == 1`.
  - `TestSpeedSamplesOnlyStreamedSuccess`: non-stream 200, stream 500, stream 499, stream with output 10 → `SpeedSamples == 0`, `TPS == 0`.
  - `TestFirstTokenMedianExcludesPause`: three streamed 200s with (firstToken, paused) = (1200,0), (61500,60000), (3000,0) → `FirstTokenMS == 1500`.
  - `TestStatsOldRecordsExcludedFromSpeed`: one old record (no new fields) + one new → `SpeedSamples == 1`, `MeasuredSince` == the new record's time, `OldestRecord` == the old one's time.
  - `TestSessionRollupIncludesSubagents`: records for `ses_p` (2), `ses_c` with parent `ses_p` (1), no session (1) → `PerSession["ses_p"].Requests == 3`, `.Subagents == 1`, `PerSession[""].Requests == 1`.
  - `TestStatsUserFilter`: users u1 and u2 → `BuildStatsQuery(..., StatsQuery{UserID:"u1"})` counts only u1's requests, `Users` lists both.
  - `TestFreshInputIsInputMinusCached`: input 1000 cached 800 → `FreshInputTokens == 200`; `TotalTokens` unchanged (input+output).
- [ ] **Step 2: Run** `go test ./internal/store -run 'Speed|FirstToken|OldRecords|SessionRollup|UserFilter|FreshInput' -count=1` — Expected: compile FAIL.
- [ ] **Step 3: Implement** in `stats.go`; per-group speed/first-token accumulators (Σoutput, Σgen ms, []firstToken) finalized per group; median = middle value (mean of the two middles, integer ms). Delete the global-span TPS code.
- [ ] **Step 4: Run** `go test ./internal/store -count=1` — Expected: PASS (existing stats tests still pass; update only assertions on the old `tps`/`requestsPerSec` semantics).
- [ ] **Step 5: Commit** `fix(stats): real generation speed, first-token wait, per-session roll-up, user filter`.

### Task 4: Zero-filled activity series

**Files:** Create `core/internal/store/series.go`; Test `core/internal/store/series_test.go`

**Interfaces:**
- Produces: `func BucketFor(hours int) time.Duration` (Global Constraints values); `type SeriesQuery struct{ Since, Until time.Time; Bucket time.Duration; UserID, SessionID string }`; `type SeriesBucket struct{ Time time.Time "time"; FreshInput "freshInput"; Cached "cached"; Output "output"; Requests "requests"; Errors "errors"; TPS float64 "tps" }`; `type Series struct{ BucketSeconds int64 "bucketSeconds"; Buckets []SeriesBucket "buckets" }`; `func BuildSeries(recs []RequestRecord, q SeriesQuery) *Series`. `SessionID` matches the root id (Task 3 rule); `Since` zero → oldest record's bucket.

- [ ] **Step 1: Write** `TestSeriesZeroFilledWhenEmpty` (no records, Since=Until−1h, Bucket 2m → 30 buckets, all zero), `TestSeriesSplitsTokensWithoutDoubleCounting` (input 1000 cached 800 output 50 → bucket fresh 200, cached 800, output 50), `TestSeriesFiltersSessionIncludingSubagents`, `TestSeriesSpeedPerBucket` (one sample → bucket TPS 100; empty bucket TPS 0), `TestBucketFor` (1→2m, 24→30m, 168→6h, 0→24h, 48→60m).
- [ ] **Step 2: Run** `go test ./internal/store -run 'Series|BucketFor' -count=1` — Expected: compile FAIL.
- [ ] **Step 3: Implement** `series.go`: bucket starts aligned to `Bucket` in UTC; every bucket from aligned(Since) to Until present.
- [ ] **Step 4: Run** `go test ./internal/store -count=1` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(stats): zero-filled activity series with session/user filters`.

### Task 5: Admin API

**Files:** Modify `core/internal/admin/admin.go` (`handleStats`), Create `core/internal/admin/stats_series.go`; Test `core/internal/admin/stats_api_test.go` (new)

**Interfaces:**
- Consumes: Tasks 2–4.
- Produces: `GET /api/stats?hours=N&userId=U` → `{"stats": Stats}` with `PerSession[*].Name` from `s.opts.Sessions.Get(id).Name` (fallback `"Session " + last 6 chars of id`; key `""` → `"Other traffic"`). `GET /api/stats/series?hours=N&userId=U&sessionId=S` → `{"series": Series}` with `Until=now`, `Bucket=BucketFor(hours)`. Old `/api/stats/timeseries` unchanged.

- [ ] **Step 1: Write** `TestStatsSessionNamesFromRegistry` (registry knows `ses_p` as "Fix router"; records for `ses_p`, unknown `ses_x123456`, no session → names "Fix router", "Session 123456", "Other traffic"), `TestStatsUserFilterParam`, `TestStatsSeriesEndpoint` (hours=1 → 30 buckets; unauthenticated → 401).
- [ ] **Step 2: Run** `go test ./internal/admin -run 'TestStatsSessionNames|TestStatsUserFilterParam|TestStatsSeriesEndpoint' -count=1` — Expected: FAIL.
- [ ] **Step 3: Implement**; register `/api/stats/series` with `s.auth`.
- [ ] **Step 4: Run** `go test ./internal/admin -count=1` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(admin): stats user filter, session names, /api/stats/series`.

### Task 6: Stacked-bar chart component

**Files:** Modify `core/internal/web/web/charts.js`, `core/internal/web/web/styles.css`

**Interfaces:** Produces `window.StackedBars(buckets, opts)` → SVG element. `opts`: `{ width, height, layers: [{key, label, cls}], format: fn(value)→string, timeFormat: fn(Date)→string }`. Bars stack `layers` bottom-up; zero buckets draw nothing; y-axis 3 gridlines with formatted labels; 4–6 x labels; hover shows a tooltip with the bucket time, each layer's value and the total.

- [ ] **Step 1: Write** a node check `scratchpad/stackedbars-check.js` that loads `charts.js` with a minimal DOM shim (`createElementNS`/`setAttribute`/`appendChild`) and asserts: 30 buckets → 30 bar groups; a bucket with fresh 200/cached 800/output 50 → rect heights proportional (cached = 4× fresh); all-zero buckets → no rects, no `NaN` in any attribute.
- [ ] **Step 2: Run** `node scratchpad/stackedbars-check.js` — Expected: FAIL (`StackedBars` undefined).
- [ ] **Step 3: Implement** with SVG attributes and CSS classes only (no inline style).
- [ ] **Step 4: Run** the check and `node --check charts.js` — Expected: PASS.
- [ ] **Step 5: Commit** `feat(web): stacked-bar chart with hover tooltip`.

### Task 7: Statistics page

**Files:** Modify `core/internal/web/web/app.js` (Statistics section), `core/internal/web/web/styles.css` (incl. `styles.css:912` → `'\203a'`)

**Interfaces:** Consumes `/api/stats`, `/api/stats/series`, `StackedBars`, existing `openRequestLog`, `FMT.*`.

- [ ] **Step 1:** Replace the Statistics view per the spec's "Page" section: header (window + User select + "Updates live" / "since <date>" for All), six summary cards, activity chart with Tokens | Requests | Speed switch, Sessions table (sortable, top 50, click → dialog with session summary + its series chart), Models table, Users table only when `stats.users.length > 1`. Speed/first-token cells show "—" when `speedSamples==0`, with title "measured since …". Refresh every 5 s, skipped when `document.hidden`; each section patched only when its HTML fingerprint changes; chart re-rendered only when the series JSON changes.
- [ ] **Step 2: Run** `node --check app.js` and `go test ./internal/web -count=1` — Expected: PASS.
- [ ] **Step 3: Headless check** on the test proxy with a copy of the live log plus 40 synthetic new-format records (2 sessions, one with a subagent): screenshots at 24h and 7d, a session dialog, the User filter, the chart hover; plus an empty data dir. Expected: no overflow past the card edge, no "u203a", no `NaN`/`undefined` in page text, no console errors from the Statistics view.
- [ ] **Step 4: Commit** `feat(web): rework Statistics page (summary, activity chart, sessions/models/users tables)`.

### Task 8: End-to-end verification

- [ ] **Step 1:** Real opencode (isolated HOME) → test proxy → fake upstream: one streamed request; Expected: its log line has `sessionId`, `firstTokenMs>0`, `stream:true`; the Statistics page shows the session by name with a speed value.
- [ ] **Step 2:** `cd core && go vet ./... && go test -race -count=1 ./internal/... ./cmd/...` — Expected: all ok.
- [ ] **Step 3:** Ask the user before restarting the live service.
