# Seamless provider failover: design

**Date:** 2026-12-15. **Status:** approved by the user (items 1–4 and 6 of the proposal; no backup models).

## Intent

Work must never stop because one account ran out of money or hit a limit. When an account answers "out of balance" or "limit reached", the proxy sends **the same request** to the next account, on the same provider or another one. It keeps the empty account out of rotation until its limit resets, then brings it back automatically. The user should never see `insufficient_balance`, quota or 429 errors while any other account can serve the request.

**Trigger:** on 2026-12-15 the only account (Open-Design `od-account`) returned
`402 insufficient_balance: … Coding Plan quota resets at 2026-12-19T18:28:22Z`, and the proxy passed it straight to the client. The user is adding a second account.

## Goals

1. **Recognize exhaustion and limits from every provider.**
   - Quota exhaustion is any of: HTTP 402; `insufficient_balance`; "quota is exhausted"; Command Code "insufficient credits"; `GoUsageLimitError`.
   - A rate limit is a 429 without quota wording.
2. **Bench the account** until the reset time. The reset time is taken from, in order:
   1. The time in the error message ("resets at <RFC3339>").
   2. The `Retry-After` header.
   3. The account's own quota reset (non-advisory).
   4. A default: 1 h for quota exhaustion, 60 s for a rate limit.
   
   The bench survives restarts (it is already persisted in `state.json`). The account comes back on its own when the time passes. The dashboard shows "benched until <time> (reason)" with a **Clear** button, for when the user tops up early.
3. **Retry the same request immediately on the next eligible account**, walking the whole list for limit and quota errors (no 2-retry cap for these). Disabled, invalid and benched accounts are never re-tried within a request.
4. **Fall back across providers for the same model**, including requests sent to a provider-specific address (`/open-design/v1`, `/opencode-go/v1`, `/commandcode/v1`).
   - The other provider receives the model under its own name. The bare id is used for OpenCode and Open-Design; the existing slug mapping is used for Command Code.
   - A "model not found / not supported" answer from a fallback provider skips that account **without** benching it.
   - Setting `crossProviderFailover` (default **on**) turns this off.
5. **When every candidate is benched or exhausted,** return one clear message with no upstream error text: `All accounts for "<model>" are out of quota or rate-limited. Next available: <account> at <time UTC> (in <duration>).` It uses HTTP 429 with `Retry-After` set to the earliest return.

## Non-goals

- Backup or substitute models (explicitly declined).
- Queuing or holding requests until an account returns.
- Changing how 5xx/524 failover works, beyond letting it skip benched accounts.

## Anti-goals (failure even if it "works")

- An exhausted account is re-hit on every request (wasted round-trips, log spam).
- An account stays benched after its limit reset.
- A client sees raw `insufficient_balance` while another account could have served.
- The fallback silently swaps to a *different* model.

## Constraints

- Backward compatible:
  - `state.json` and `config.json` load unchanged.
  - The new setting is additive (`*bool`, nil means on).
  - The all-exhausted reply keeps `type: "GoUsageLimitError"` and status 429, so existing clients still parse it.
- Open-Design quota readings are advisory and must **not** clear a bench early.
- OpenCode and Command Code usage polls are authoritative and **may** clear it, as they do today.
- Tests use `httptest` fakes only; the user's real account is exhausted until 2026-12-19.

## Approaches considered

| Approach | Trade-off | Verdict |
|---|---|---|
| **A. Classify in the proxy failover loop, and extend the router's candidate chain with an other-provider tier** | Small, local change. Reuses existing cooldown persistence, poller and router eligibility. The model-name mapping per provider already exists at forward time. | **Chosen** |
| B. Pre-check catalogs: only add other-provider accounts whose catalog lists the model | Avoids one wasted "model not found" round-trip. But it depends on catalogs, and the OpenCode catalog is currently broken (502, U1 in the hardening plan), so fallback would silently stop working. | Rejected for now; it can be layered on after the catalog work |
| C. A separate "fallback provider" setting per model | Explicit, but adds configuration the user didn't ask for, and duplicates routing rules. | Rejected |

## Design decisions (builder may not change these)

- **Classification:** `upstream.ClassifyLimit(e *Error) LimitKind`, returning `LimitNone`, `LimitRate` or `LimitQuota`. It runs after `ParseError`/`ParseCommandError` and uses status, type and message (case-insensitive).
- **Reset parsing:** `upstream.ParseResetTime(msg string) (time.Time, bool)` matches `reset(s)? (at|on) <RFC3339>`.
- **Bench reason:** stored on the account as `CooldownReason string` (`"quota exhausted"` / `"rate limited"` / `"manual"`). It is persisted, and shown with `CooldownUntil` in `/api/state` and the web UI.
- **Router:** `Candidates` for a provider-pinned model returns the pinned provider's chain, then every other enabled account in global order, when `crossProviderFailover` is on. Explicit routing rules still win. Groups still order the pinned tier.
- **Failover loop:**
  - `LimitQuota`/`LimitRate`: bench, publish an event, `continue` with no class-retry cap.
  - Model-not-found from a fallback (non-pinned-provider) account: `continue` with no bench.
  - Candidates failing `eligible-now` (disabled, invalid, or benched) are skipped, except the router's first pick.
  - When the loop runs out after limit/quota errors, write the all-exhausted message (Goal 5) instead of the raw upstream error.
- **Clear:** `POST /api/accounts/{id}/clear-cooldown` clears `CooldownUntil`, `CooldownLimit` and `CooldownReason`.

## Left to the builder

- Exact wording of the UI label and button styling, in keeping with the existing account cards.
- The internal helper names not listed above.
