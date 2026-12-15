# Cache guard: design

**Date:** 2026-12-15. **Status:** approved in conversation ("idea is correct … block session … web UI unblock … notification … start implementing").

## Intent

Prompt-cache misses on long contexts cost about 50× more than cache hits. In the week before the context-guard fix they were 76% of input spend. When a session keeps missing the provider's prompt cache, the proxy should notice by itself and **stop that session**: return an error to opencode so the agent halts instead of burning quota. It should **notify** the user, and the **web UI** should let them unblock the session. In most cases the user simply opens a new session.

## Detection

Keyed per session: `x-opencode-session-id`, which opencode sends on every request. Fallbacks: `X-Session-Id`, then `x-session-affinity`, then a fingerprint of the conversation's first two messages (other clients).

- **Fingerprints.** Each request is reduced to per-message fingerprints (64-bit FNV). No text is stored, and state lives in memory only (LRU of 256 sessions).
  - Both the client's history (as received) and the forwarded history (after proxy rewrites) are fingerprinted.
  - Messages come from: chat `messages`, Responses `instructions` + `input`, Anthropic `system` + `messages`.
- **Evaluation.** A turn is evaluated only if all of these hold:
  - The provider *reported* the cache (`tokens.reported` and `cacheProvenance == "observed"`).
  - The previous turn of the session succeeded on the **same account and model**.
  - It came less than **30 min** after the previous turn (the provider's cache expires).
  - The session has **already had a cache hit** on a long request. This is the user's own definition: earlier requests were fine and now it is failing. It also prevents false alarms on providers that never cache.
- **What counts as a miss.**
  - If the previous forwarded history is a prefix of this one, the expected cached tokens equal the previous input. A turn with expected ≥ **50k** and cached < **50%** of that is an *unexpected miss*, cause **provider**.
  - If the forwarded prefix changed while the client's prefix did not, the proxy rewrote history. Cause **proxy**; it counts.
  - If the client's own prefix changed (compaction, edits), the turn is not counted and the expectation resets.
- **Subagents.** They carry their own session id plus `x-opencode-parent-session-id`. Their first turn has no predecessor, so it is never counted, and they are tracked as separate sessions.
- **Threshold.** **10 unexpected misses among the session's last 20 evaluated turns.** Not "10 in a row": in the real incident misses alternated with hits.

## Block, notify, unblock

- **Block.** Every later request carrying a blocked session id is answered before forwarding with **HTTP 400** (opencode does not retry 400s):
  - `type: invalid_request_error`, `code: cache_guard_blocked`.
  - The message gives the counts, an estimate of the money wasted, and what to do: start a new session or `/compact`, or unblock in the GoProxy dashboard.
  - It is recorded in the request log with that error.
- **Notify.**
  - A `cache.blocked` event goes on the bus. The web UI shows a toast and a dashboard banner via SSE, and webhooks receive it if the event is selected.
  - The daemon also sends a desktop notification via `notify-send` when `settings.notifications` is on (the default) and `notify-send` exists. It is best effort.
- **Unblock.**
  - `GET /api/cache-guard` lists blocked and recently tracked sessions.
  - `POST /api/cache-guard/sessions/{id}/unblock` clears the block and the miss window.
  - The dashboard banner has an **Unblock** button per session.
  - Blocks are in-memory: a daemon restart clears them (documented).
- **Settings.** `settings.cacheGuard`:
  - `{enabled (default on), threshold 10, window 20, minInputTokens 50000, missRatio 0.5}`.
  - All optional; JSON only for now.

## Non-goals

- Fixing the misses themselves. The causes were fixed in `7641f43`; this only guards against waste.
- Persisting blocks across restarts.
- Blocking subagents of a blocked parent (they are new sessions and start cold anyway).

## Approaches considered

| Approach | Trade-off | Verdict |
|---|---|---|
| **Per-session tracker in a new `internal/cachewatch` package**, fed by the proxy after each request (fingerprints + reported tokens) | Pure, unit-testable logic; the proxy only adds a pre-forward block check and a post-forward observe | **Chosen** |
| Global hit-rate alarm (no sessions) | Simple, but cannot tell which session is broken and cannot block selectively | Rejected (the user wants per-session blocking) |
| Detect inside the context guard only | Catches proxy-caused misses but not provider-side ones | Rejected |
