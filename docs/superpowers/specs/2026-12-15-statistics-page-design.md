# Statistics page rework — design

Status: approved in conversation 2026-12-15 ("yes, start").

## Why

The Statistics page is the user's view of where tokens (and money) go — which
opencode session, which model — and whether requests are fast and caching
well. Today several of its numbers are wrong or misleading and its charts are
hard to read, so it cannot answer those questions.

## Findings (tested on a copy of the live log: 8,728 requests / 13 days)

1. `tps` divides a model's output tokens by the span of the WHOLE window
   (`store/stats.go:finalizeModel(ms, span)` with the global first/last), so
   deepseek-v4.1-flash shows 48.6 tok/s (a daily average) and every other
   model 0. Real per-request speed is 4–99 tok/s (median ~35). The log has no
   time-to-first-token, so generation speed cannot be computed today.
2. The user chart double-counts cache: `Input` already includes cached
   tokens and the chart stacks `Cache` on top (`charts.js` layers,
   `store/timeseries.go` `add(..., Input, Output, Cached)`). Empty periods are
   interpolated as diagonal lines (only non-empty buckets exist). The chart is
   hidden in a per-user dialog with its own window buttons and 5-minute buckets
   even for 7 days.
3. "Tokens 393.9M" headline is 339M cached reads — misleading without a split.
4. "Avg latency" is the mean full-reply duration including peak-pause holds
   (one request held 11.5 min) — not useful.
5. Layout: the Per-model card overflows the right edge (provider badges cut);
   `styles.css:912` `content: '›'` renders literally as "u203a" (CSS
   escapes are `\203a`); rows are long dot-joined strings that truncate.
6. Request records carry no session id → no per-session statistics; the
   sessions registry prunes sessions after 25 h idle, so names of older
   sessions are lost.
7. "All" is really the retained log (~13 days at current volume, 5 MB ring).

## Goals

- Correct speed and first-token wait; numbers that mean what they say.
- Per-session token usage (new input / cached / output, cache %, speed, cost).
- One readable page: summary → activity chart → sessions → models → users.
- Fix the bugs above.

Non-goals: changing log retention size; exact billing (cost stays an
estimate); the pre-existing CSP inline-style warnings on other pages.
Anti-goals: a page that flickers or loses hover state on refresh; numbers that
silently mix old (unmeasured) and new requests.

## Approaches

- A. Patch the current page in place (fix tps, CSS, chart stacking). Cheap, but
  keeps the hidden per-user chart and string rows; no sessions.
- **B. Rework into one page with tables and an on-page chart, plus the record
  fields needed for correct speed and sessions. — chosen (user approved).**
- C. Separate pages per dimension (sessions/models/users). More navigation for
  a single-user tool; rejected.

## Design

### Request records (store.RequestRecord, additive JSON)

- `sessionId`, `parentSessionId` — opencode session headers (from `sessionCtx`).
- `firstTokenMs` — ms from request start to the first response byte written to
  the client by the forwarded reply (after any pause hold).
- `pausedMs` — ms spent held for peak/pause hours.
- `stream` — the request asked for a stream.

### Metrics (store)

- Fresh input = input − cached (cached ⊂ input; never added twice).
- Generation time = `latencyMs − firstTokenMs`. A request is a speed sample
  when stream, 2xx, output ≥ 32 tokens, generation ≥ 250 ms. Speed of a group
  = Σ output ÷ Σ generation seconds (token-weighted; our call over median so
  groups combine consistently).
- First token = median of (`firstTokenMs − pausedMs`) over streamed 2xx
  requests that have the field.
- Old records without the fields are excluded from speed/first-token; the API
  returns `measuredSince` (oldest record with `firstTokenMs`) for the label.
- Per session: grouped by root session (`parentSessionId` or `sessionId`), with
  subagents rolled up (subagent count kept). Requests without a session id form
  one "Other traffic" group.
- Time series for the main chart: zero-filled buckets over the window —
  1h→2 min, 24h→30 min, 7d→6 h, All→1 day — with fresh input, cached, output,
  requests, errors, speed per bucket; filterable by user and by session.
- `/api/stats` and `/api/stats/timeseries` accept `userId` (empty = all users)
  and the time series `sessionId`.

### Sessions registry

Keep session entries (names) for 14 days; the Sessions page still lists only
the last 25 h. The Statistics page names sessions from the registry, falling
back to a short id.

### Page (top to bottom)

- Header: 1h · 24h · 7d · All (All shows "since <date>") and a User filter
  (All users / each user in the window). Subtitle: "Updates live".
- Summary cards: Requests (errors underneath, click → request/error log),
  Tokens (stacked bar New input / Cached / Output with numbers), Cache hit %,
  Speed (tok/s, "measured since …"), First token (median wait), Est. cost.
- Activity chart (new stacked-bar chart): switch Tokens | Requests | Speed;
  hover tooltip with exact values; empty buckets drawn empty.
- Sessions table: name (+ model, subagent count), last active, requests,
  tokens (mini stacked bar + total), cache %, speed, est. cost; sortable;
  top 50 by tokens; click → dialog with that session's summary and chart.
- Models table: model, provider, requests, tokens, cache %, speed, first token,
  errors, est. cost — real columns, no overflow.
- Users table only when the window has more than one user.
- Refresh every 5 s, skipped while the browser tab is hidden; sections patch in
  place only when their data changed (no flicker, hover survives).
- Fix `\203a`; remove the Per user × model card (the user filter replaces it).

## Verification

Go unit tests for record fields, speed/first-token math, session roll-up,
zero-filled series and the user/session filters; headless screenshots of the
page on a copy of the real log plus synthetic new-format records; real
opencode request through a test proxy to confirm the new fields are written.
