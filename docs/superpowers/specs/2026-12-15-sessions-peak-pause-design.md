# Sessions page and "Pause in peak hours": design

**Date:** 2026-12-15. **Status:** approved in conversation ("follow DeepSeek schedule", "see active sessions … last 25 hours … name/title", "short version of first request", "start implementing … intuitive and easy to use"). GoProxy runs on a **different PC** than opencode.

## Intent

DeepSeek costs 2× during peak hours. The user wants to mark individual opencode sessions **"Pause in peak hours"** in the web UI. During a peak window the proxy holds those sessions off. When the window ends, opencode continues **by itself**, with nobody typing "continue". To do that the user must see which sessions are active (last ~25 h) under a recognisable **name**, not a session id.

## Verified opencode behaviour (spike, opencode v2.5.1, isolated instance against a fake server)

- Every request carries `x-opencode-session-id` (`ses_…`). Subagents add `x-opencode-parent-session-id`.
- **The title request comes through the proxy with the same session id.** opencode generates a session title with a separate request:
  - no tools;
  - its first system message starts "You name conversations so the user can find them later…";
  - it runs in parallel with the first turn.
- **429 + `Retry-After`:** opencode waits exactly the given time and retries, showing `retrying (attempt N): <our error message>`.
  - It kept going past attempt 11; the spike then runs to 20 minutes to look for a hidden cap.
  - In opencode's code the wait is capped at 15 minutes per retry for rate-limit errors.
- A 429 whose type or message reads like a **quota** (`GoUsageLimitError`, "usage limit", "insufficient quota") is classified differently by opencode. The pause must answer as a **plain rate limit**.

## Behaviour

### Sessions (proxy-side registry)

- **Recording.** Every proxied request with a session id updates its session:
  - first/last seen, model, account, request count;
  - input, cached and output tokens;
  - parent id (subagents).
- **Retention.** Sessions not seen for 25 h drop off. The registry persists to `<data-dir>/sessions.json` (atomic write, at most every 5 s) so names and pause switches survive restarts.
- **Name**, best first:
  1. opencode's own title, captured from the title request's response (first line, ≤ 100 chars);
  2. the first ~60 characters of the session's first user message;
  3. `Session …<last 6 of id>`.
- **Title requests** are recorded as the session's title only. They are **excluded from request statistics and from the cache guard**, because a title request has different messages and would reset the guard's comparison.

### Peak schedule

- **Default:** DeepSeek windows from the OpenCode Go catalog, **Mon–Fri 01:00–04:00 and 06:00–10:00 UTC**.
- **Override:** `settings.peakHours = {windows:[{days:["mon",…], from:"HH:MM", to:"HH:MM"}], models:["deepseek"]}` (UTC; JSON only for now).
- **Scope:** only requests whose model name contains a listed pattern (default `deepseek`) are ever paused.

### Pause in peak hours

- **Per-session switch**, persisted. A subagent is paused when its parent is.
- **During a window,** a request of a paused session on a peak-priced model is answered **before forwarding**:
  - Status `429`, `Retry-After: min(seconds until window end, 900)`.
  - Body `{"error":{"type":"rate_limit_error","code":"peak_pause","message":"Paused for DeepSeek peak hours until 10:00 UTC (in 1h 12m) — GoProxy resumes automatically."}}`.
  - Recorded with status 429 and error "paused for peak hours". It is not a bench and not a failover: no account is touched.
- **Allowed through:** title requests (tiny), and requests that started before the window.
- **"Resume now"** lifts the pause until the current window ends. It is cleared when the window ends.

## Web UI (intuitive first)

A new **Sessions** page in the left rail, right after Dashboard:

- **Header strip — peak status at a glance**, in the browser's local time:
  - "🌙 Off-peak — next peak today 10:00–14:00 (in 2h 15m)", or
  - "⚡ Peak hours until 14:00 (1h 12m left) — 2 sessions paused".
  - The weekly schedule sits behind a small "Schedule" disclosure.
- **One card per top-level session**, most recent first:
  - **Name** (title), with a muted "model · last active 3 min ago".
  - A status badge: **Running** (green), **Waiting for off-peak** (amber, "resumes 14:00"), **Stopped by cache guard** (red).
  - Small stats: requests, tokens, cache hit %.
  - The **"Pause in peak hours"** switch, with a one-line explanation beside it ("opencode waits and continues automatically after peak").
  - Contextual buttons: **Resume now** while waiting; **Unblock** when stopped.
  - "+N subagents", collapsible, listing their names. They follow the parent's switch.
- **Empty state:** "No opencode sessions in the last 25 hours. Sessions appear here as soon as opencode sends a request."
- **Dashboard:**
  - A compact "Sessions" summary card ("4 active · 1 waiting for off-peak · 1 stopped") linking to the page.
  - The cache-guard banner gains a "View sessions" link.
- **Live:** the page refreshes on request events (throttled) so new sessions, titles and status changes appear within seconds.

## API

- `GET /api/sessions` returns `{sessions:[…], peak:{active, windowEnd, nextStart, nextEnd, windows, models}}`.
- `PUT /api/sessions/{id}` with `{"pausePeak": bool}`.
- `POST /api/sessions/{id}/resume`.
- `/api/state.sessions` carries the summary counts and the peak status for the dashboard card.

## Non-goals

- Pausing non-DeepSeek models.
- Holding requests open.
- Reading opencode's database: it is on another PC.
- Editing the schedule in the UI (JSON settings for now).

## Approaches considered

| Approach | Trade-off | Verdict |
|---|---|---|
| **429 + Retry-After (≤ 15 min) per request until the window ends** | No held connections. opencode shows the reason and retries by itself (verified) | **Chosen** |
| Hold the request open until off-peak | Long-lived connections; opencode/HTTP timeouts unknown (spike pending) | Rejected unless the retry cap appears |
| Title from opencode's DB | Exact, but opencode runs on another PC | Rejected |
| Title only from the first request | Simple, but differs from opencode's list | Kept as the fallback |
