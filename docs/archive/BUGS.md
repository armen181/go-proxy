# GoProxy — Bug Log

> **Archived.** Moved to `docs/archive/` in the docs cleanup. Historical notes; not maintained. Current state: `AGENTS.md`, `docs/architecture.md`, `docs/runbook.md`.

> Live record of investigated bugs: reproduction, root cause, evidence, and
> proposed fix. Entries are appended as found; fixed entries are marked
> **fixed (verified)**.

---

## B1 — Command Code responses are fully buffered: no streaming to the client

**Status:** fixed in bc044a9 (verified 2026-08-19) — incremental commandToSSEReader

**Severity:** high (kills time-to-first-token for all Command Code accounts)

**Date:** 2026-08-19

### Symptom

When a request routes through a **Command Code** account (e.g. the `acct-a`
account, `acct-416793`), the client receives **no partial output** — it waits
the full generation time, then the entire message arrives at once. Streaming
gives zero time-to-first-token benefit; the perceived behavior matches a
non-streaming request even when `"stream": true` was sent.

### Reproduction

```bash
TOKEN=<commandcode-user-token>
curl -s -N -m 20 -o /dev/null -w "total=%{time_total} starttransfer=%{time_starttransfer}\n" \
  -X POST http://127.0.0.1:4880/v1/chat/completions \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"model":"gpt-5.6-luna","stream":true,"messages":[{"role":"user","content":"Write a long story about a cat, at least 500 words."}]}'
```

Observed:

```
total_time=16.358161 starttransfer=16.354323 size=69338
```

`starttransfer` ≈ `total` (gap of ~4 ms) → the first byte arrives only when
the upstream has finished generating; all 1348 SSE chunks (69 KB) then dump at
once.

### Evidence

- Streaming request: `starttransfer=16.354s`, `total=16.358s` → ~4 ms gap.
- Non-streaming control (same prompt): `total=13.055s` → streaming provides
  **no** time-to-first-token improvement.
- Request log confirms the affected requests route through the Command Code
  account:
  ```
  model=deepseek-v4-flash  acct=acct-416793  status=200  user=<name>  lat=4988ms
  ```
  (`acct-416793` = `acct-a`, provider `commandcode`).

### Root cause

`commandToSSEReader.Read()` in `core/internal/proxy/route.go:822-852`.

The proxy must convert the Command Code gateway's NDJSON stream into OpenAI
SSE frames before forwarding to the client. That conversion is implemented as
an `io.Reader` (`commandToSSEReader`), but it is **not incremental**:

- On the **first `Read()` call** it sets `r.done = true` (route.go:831) and
  runs `sc.scan(...)` — the `lineScanner` loop (route.go:869) that **reads the
  upstream `resp.Body` until EOF** — converting every NDJSON line into a
  `strings.Builder` buffer (`sb`).
- Only **after the entire upstream stream is drained** does the first
  converted byte get returned to the caller.
- `pipeResponse` (route.go:783) copies that reader through the `flushWriter`
  (proxy.go:269, flushes after every write), but the writes only begin once
  the whole response is already buffered.

By contrast, the **OpenCode** (non-Command) path (`pipeResponse` route.go:804)
copies `resp.Body` directly with `io.Copy` + per-write flush, which streams
correctly. Only the Command Code conversion path buffers.

### Fix applied (bc044a9 — verified 2026-08-19)

`commandToSSEReader.Read()` is now incremental (`core/internal/proxy/route.go:1018-1180`):

- Holds `CommandStreamConverter` state across `Read()` calls (`r.conv` lazily
  initialized, reused).
- Per `Read()`: pulls one upstream chunk (4 KiB blocking `r.src.Read`), feeds
  it through `ingest` (partial-line buffer → `conv.FeedLine` per NDJSON line
  → `queue` SSE frames), and returns the next frame via `frameNext` as soon
  as any frame is queued — **before** upstream EOF.
- `drain()` (EOF) handles the trailing partial line, calls `conv.Finish()` to
  emit the terminal `finish` chunk + usage, and appends `data: [DONE]`.
- `partial` carries an incomplete line across chunk boundaries; `frames` queues
  pre-rendered SSE frames; `done`/`finished` gate termination.

The OpenCode (non-Command) path is unchanged: `pipeResponse` still does a
direct `io.Copy` + `flushWriter` flush (route.go:880-884).

Expected post-fix: `starttransfer` drops to ~1s (first chunk) for a Command
Code streaming request instead of `starttransfer ≈ total` (~4 ms gap).
