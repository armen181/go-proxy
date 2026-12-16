# Seamless Provider Failover Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** When an account is out of balance or rate-limited, the same request is sent at once to the next account (same or other provider). The account stays benched until its reset time, and clients see no `insufficient_balance` or 429 errors while any account can serve.

**Architecture:** Five pieces, all reusing the existing cooldown persistence, poller rules and router eligibility:
- Classification and reset-time parsing live in `upstream`.
- The bench (cooldown plus a reason) lives in `accounts`.
- The failover loop in `proxy` benches and continues through the whole candidate list.
- `router` appends an other-provider tier to provider-pinned chains and builds one clear "all exhausted" error.
- The web UI shows benched accounts with a Clear button.

**Tech Stack:** Go (`core/`, module `github.com/goproxy/goproxy-core`), stdlib `net/http/httptest` for tests, vanilla JS web UI (`core/internal/web/web/app.js`).

**Spec:** `docs/superpowers/specs/2026-12-15-provider-failover-design.md` (commit `c52b356`).

## Global Constraints

- Tests use `httptest` fakes only. Send no requests to `127.0.0.1:4880/4881` or to any provider; the user's real account is exhausted until 2026-12-19.
- Do not touch `~/.config/goproxy/`. Do not restart `goproxy.service` (that is Task 7, and only with the human's yes).
- Back-compat:
  - `state.json` and `config.json` load unchanged; new JSON fields are additive with `omitempty`.
  - `crossProviderFailover` is a `*bool` where nil means **on**.
  - The all-exhausted reply keeps status 429 and `type: "GoUsageLimitError"`.
- Open-Design quota readings are advisory and must never clear a bench. OpenCode and Command Code healthy polls may clear it (existing `ApplyUsage` rule).
- The model id is never swapped for a different model. Only the provider's spelling of the **same** model changes (the existing Command Code slug mapping).
- Never log keys or prompt text.
- Run commands from `core/`. The tray package needs `PKG_CONFIG_PATH=$PWD/internal/tray/pkgconfig CGO_CFLAGS=-I/tmp/ayatana-compat` for `./...`. Package-scoped runs don't.
- One commit per task, `<type>(<area>): <summary>`, ending with the session's attribution line.

## Review Focus

| Condition | Expected behaviour | Test (task) |
|---|---|---|
| Streaming request (`"stream":true`) whose first account answers 402 before any byte is sent | Client gets a normal stream from the next account | `TestStreamingRequestFailsOverOn402` (Task 4) |
| Restart while an account is benched | Still benched after restore, reason intact | `TestStateRoundTripKeepsBenchReason` (Task 2) |
| User tops up the wallet before the reset date | Clear brings the account back immediately | `TestClearCooldownEndpoint` (Task 2) |
| All exhausted with mixed reasons (A rate-limited 60 s, B quota until days away) | Message names A and A's time, not B's | `TestExhaustedErrorNamesEarliestReturn` (Task 3) |
| Benched account's time has passed | Used again without operator action | `TestBenchedAccountReturnsAfterReset` (Task 4) |

## Prerequisite

- [ ] **HUMAN:** the working tree has the uncommitted 1214 change (`core/internal/proxy/route.go`, `core/internal/proxy/open_design_test.go`). Commit it first as its own commit: `feat(open-design): serve deepseek-v4.1-flash as the 1214 build`. Then confirm a green baseline: `cd core && go test ./internal/... -count=1 2>&1 | grep -v '^ok' | grep -v 'no test files'` (expected: no output).

---

### Task 1: Recognize limits and parse reset times

**Files:**
- Modify: `core/internal/upstream/errors.go`
- Test: `core/internal/upstream/limit_classify_test.go`

**Interfaces:**
- Produces:
  ```go
  type LimitKind int
  const ( LimitNone LimitKind = iota; LimitRate; LimitQuota )
  func ClassifyLimit(e *Error) LimitKind
  func ParseResetTime(s string) (time.Time, bool)
  func IsModelNotFound(e *Error) bool
  ```
- `ClassifyLimit` returns **LimitQuota** when any of these hold:
  - `e.IsUsageLimit()`, or `e.Cause == "quota_exhausted"`, or status 402.
  - The lowercased `Type`, `Message` or `Raw` contains any of `insufficient_balance`, `insufficient balance`, `quota is exhausted`, `quota exhausted`, `insufficient credits`, `out of credits`, `usage limit`, `billing hard limit`.
- `ClassifyLimit` returns **LimitRate** for status 429 (or `e.Cause == "rate_limit"`) when none of the quota wording is present. It returns **LimitNone** otherwise.
- `ParseResetTime` matches `(?i)reset(?:s|ting)?\s+(?:at|on)\s+(\d{4}-\d{2}-\d{2}T[0-9:.]+(?:Z|[+-]\d{2}:\d{2}))` and parses with `time.RFC3339Nano`.
- `IsModelNotFound` is true for status 404, or for 400/422 when the lowercased message mentions `model` together with one of `not found`, `not supported`, `does not exist`, `unknown`, `invalid model`, `not available`.

- [ ] **Step 1: Write the failing tests**

```go
const odInsufficient = `{"error":{"type":"insufficient_balance","code":"insufficient_balance","message":"[code=insufficient_balance] Coding Plan quota is exhausted and wallet balance is insufficient. Please top up your wallet to continue now. Coding Plan quota resets at 2026-12-19T18:28:22Z; this does not replenish your wallet."}}`

func errFor(status int, body string) *Error {
    return ParseError(&http.Response{StatusCode: status, Header: http.Header{}}, []byte(body))
}

func TestClassifyLimit(t *testing.T) {
    cases := []struct{ name string; e *Error; want LimitKind }{
        {"od 402 balance", errFor(402, odInsufficient), LimitQuota},
        {"bare 402", errFor(402, `{}`), LimitQuota},
        {"go usage limit", &Error{StatusCode: 429, Type: "GoUsageLimitError"}, LimitQuota},
        {"cc credits 403", &Error{StatusCode: 403, Message: "Insufficient credits"}, LimitQuota},
        {"plain 429", errFor(429, `{"error":{"message":"Too many requests"}}`), LimitRate},
        {"500", errFor(500, `{}`), LimitNone},
        {"401", errFor(401, `{}`), LimitNone},
    }
    for _, c := range cases {
        if got := ClassifyLimit(c.e); got != c.want { t.Errorf("%s: got %v want %v", c.name, got, c.want) }
    }
}

func TestParseResetTime(t *testing.T) {
    got, ok := ParseResetTime("… Coding Plan quota resets at 2026-12-19T18:28:22Z; this does not …")
    if !ok || !got.Equal(time.Date(2026, 12, 19, 18, 28, 22, 0, time.UTC)) { t.Fatalf("got %v %v", got, ok) }
    if _, ok := ParseResetTime("no time here"); ok { t.Fatal("false positive") }
    if got, ok := ParseResetTime("limit resets on 2026-12-20T01:00:00+04:00"); !ok || got.UTC().Hour() != 21 { t.Fatalf("offset: %v %v", got, ok) }
}

func TestIsModelNotFound(t *testing.T) {
    if !IsModelNotFound(errFor(404, `{}`)) { t.Error("404") }
    if !IsModelNotFound(errFor(400, `{"error":{"message":"model deepseek-x is not supported"}}`)) { t.Error("400 unsupported") }
    if IsModelNotFound(errFor(400, `{"error":{"message":"messages: invalid tool_call_id"}}`)) { t.Error("false positive") }
}
```

- [ ] **Step 2: Run them and watch them fail**

Run: `go test ./internal/upstream -run 'TestClassifyLimit|TestParseResetTime|TestIsModelNotFound' -count=1`
Expected: FAIL, `undefined: ClassifyLimit` (and the other two names).

- [ ] **Step 3: Implement the three functions in `errors.go`** as specified in Interfaces. Compile the regex once at package level.

- [ ] **Step 4: Run again and watch them pass**

Run: the Step 2 command, then `go test ./internal/upstream -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/upstream/errors.go internal/upstream/limit_classify_test.go
git commit -m "feat(upstream): classify quota vs rate limits; parse reset times"
```

### Task 2: Bench reason, persistence, Clear endpoint

**Files:**
- Modify:
  - `core/internal/accounts/accounts.go`: `Account`, `MarkCooldown` (line 568), the `UpdatePatch.ClearCooldown` branch (line 363), the `ApplyUsage` clear branch (around line 690), `SnapshotAccount` (line 815), `SnapshotForState` (line 789), `RestoreState` (line 831).
  - `core/internal/store/store.go`: `StateAccount` (line 53).
  - `core/cmd/goproxyd/main.go`: state save (around line 215) and restore (around line 655).
  - `core/internal/admin/admin.go`: account view (around lines 241 and 278); `handleAccountItem` (line 997).
- Test: `core/internal/accounts/bench_test.go`, `core/internal/admin/clear_cooldown_test.go`

**Interfaces:**
- Produces:
  - `Account.CooldownReason string \`json:"cooldownReason,omitempty"\``. The same field is added to `SnapshotAccount` and `store.StateAccount`.
  - `func (r *Registry) MarkBenched(id string, until time.Time, limit quota.WindowName, reason string)`. It does what `MarkCooldown` does and also stores `reason`. `MarkCooldown` becomes `r.MarkBenched(id, until, limit, "")`.
  - Every path that clears `CooldownUntil` also clears `CooldownReason`: the `ClearCooldown` patch and the `ApplyUsage` healthy-poll branch.
  - `POST /api/accounts/{id}/clear-cooldown` calls `Registry.Update(id, accounts.UpdatePatch{ClearCooldown: true})`.
    - Success returns 200 `{"ok":true}`.
    - An unknown id returns 404.
    - A non-POST request returns 405 with `Allow: POST`.
    - The admin account JSON gains `"cooldownReason"`.

- [ ] **Step 1: Write the failing tests**

```go
func TestMarkBenchedStoresReason(t *testing.T)            // MarkBenched(id, now+96h, "", "quota exhausted") → Get: CooldownUntil set, CooldownReason == "quota exhausted"
func TestClearCooldownClearsReason(t *testing.T)          // after MarkBenched, Update(id, UpdatePatch{ClearCooldown:true}) → CooldownUntil zero, CooldownReason ""
func TestAdvisoryPollKeepsBench(t *testing.T)             // open-design account: MarkBenched(now+96h); ApplyUsage(id, quota.Usage{Advisory:true}) → CooldownUntil unchanged
func TestHealthyAuthoritativePollClearsBench(t *testing.T) // opencode account: MarkBenched; ApplyUsage(id, healthy non-advisory usage) → cleared, reason ""
func TestStateRoundTripKeepsBenchReason(t *testing.T)     // SnapshotForState → JSON → RestoreState on a fresh registry → until + reason preserved
// admin package (use buildAdmin):
func TestClearCooldownEndpoint(t *testing.T)              // MarkBenched → POST /api/accounts/{id}/clear-cooldown → 200; Get shows no cooldown; GET → 405; unknown id → 404
```

Use `reg.AddKnown("a", "sk-test-a", true, config.ProviderOpenDesign)` and similar to create the accounts. Check `ApplyUsage`'s exact signature in `accounts.go` before writing the calls.

- [ ] **Step 2: Run them and watch them fail**

Run: `go test ./internal/accounts ./internal/admin -run 'Bench|ClearCooldown|AdvisoryPoll|HealthyAuthoritative' -count=1`
Expected: FAIL, `undefined: MarkBenched` / `CooldownReason`.

- [ ] **Step 3: Implement** as specified. Thread `CooldownReason` through the `main.go` save and restore sites next to `CooldownUntil`.

- [ ] **Step 4: Run again and watch them pass**

Run: the Step 2 command, then `go test ./internal/accounts ./internal/admin ./internal/store ./cmd/goproxyd -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/accounts internal/store/store.go cmd/goproxyd/main.go internal/admin
git commit -m "feat(accounts): bench reason, persisted; POST clear-cooldown"
```

### Task 3: One clear "all exhausted" error

**Files:**
- Modify: `core/internal/router/router.go` (`synthesizedLimit` at line 428, its callers in `Pick` at line 360)
- Test: `core/internal/router/exhausted_test.go`

**Interfaces:**
- Produces:
  ```go
  func (r *Router) ExhaustedError(model string, candidates []string) *upstream.Error
  ```
  `synthesizedLimit` is replaced by an unexported `exhaustedError(s *snapshot, model string, candidates []string) *upstream.Error`, used by `Pick` and `ExhaustedError`.
- The "next available" time is the earliest future time among each candidate's `cooldownUntil`, and its non-advisory `quota.EarliestReset()`. The **name** of that account is included; the snapshot needs the account name, so add `name string` to the snapshot `account` struct, filled in `RebuildFull`.
- Message, exact text:
  - Known time: `All accounts for "<model>" are out of quota or rate-limited. Next available: <name> at <2006-01-02 15:04 UTC> (in <d>).` Here `<d>` is `time.Duration.Round(time.Minute).String()`.
  - No time known: `All accounts for "<model>" are out of quota or rate-limited.`
- `StatusCode` 429. `Type` `"GoUsageLimitError"`. `RetryAfterSecs` = max(60, seconds until the next available time), or 3600 when unknown.
- The `paused` and "no candidates" messages stay as they are.

- [ ] **Step 1: Write the failing tests**

```go
func TestExhaustedErrorNamesEarliestReturn(t *testing.T) {
    // registry: A (open-design) benched now+60s; B (opencode) benched now+96h; RebuildFull
    e := r.ExhaustedError("deepseek-v4.1-flash", []string{idB, idA})
    if e.StatusCode != 429 || e.Type != "GoUsageLimitError" { t.Fatal(e) }
    if !strings.Contains(e.Message, `All accounts for "deepseek-v4.1-flash" are out of quota or rate-limited`) { t.Fatal(e.Message) }
    if !strings.Contains(e.Message, "Next available: A at ") { t.Fatal(e.Message) }
    if e.RetryAfterSecs < 60 || e.RetryAfterSecs > 120 { t.Fatal(e.RetryAfterSecs) }
    if strings.Contains(strings.ToLower(e.Message), "insufficient") { t.Fatal("leaks upstream wording") }
}
func TestPickUsesExhaustedMessage(t *testing.T) // all candidates benched → Pick().Error.Message has "Next available:"
```

- [ ] **Step 2: Run them and watch them fail**

Run: `go test ./internal/router -run 'Exhausted' -count=1`
Expected: FAIL, `r.ExhaustedError undefined`.

- [ ] **Step 3: Implement** as specified.

- [ ] **Step 4: Run again and watch them pass**

Run: `go test ./internal/router ./internal/proxy -count=1`
Expected: PASS. If an existing test asserts the old "are at their usage limit" text, update its expectation to the new message, and say so in the commit body.

- [ ] **Step 5: Commit**

```bash
git add internal/router
git commit -m "feat(router): single clear all-exhausted error naming the next available account"
```

### Task 4: Failover loop benches and keeps going

**Files:**
- Modify: `core/internal/proxy/route.go` (`forwardWithRetryMethod` at line 824; the classification switch around lines 937-1001)
- Test:
  - `core/internal/proxy/failover_seamless_test.go`
  - `core/internal/proxy/fake_keyed_test.go` (test helper)

**Interfaces:**
- Consumes: `upstream.ClassifyLimit`, `upstream.ParseResetTime`, `upstream.IsModelNotFound` (Task 1); `Registry.MarkBenched` (Task 2); `Router.ExhaustedError` (Task 3).
- Produces: `func benchUntil(e *upstream.Error, a accounts.Account, kind upstream.LimitKind, now time.Time) time.Time`. It returns the first of these that is after `now`:
  1. `ParseResetTime(e.Message)`
  2. `ParseResetTime(e.Raw)`
  3. `now + RetryAfterSecs`
  4. for `LimitQuota` on a non-advisory account only, `a.Quota.EarliestReset()`
  
  If none applies: `LimitQuota` gives `now+1h` and `LimitRate` gives `now+60s`.
- Loop behaviour:
  1. For candidate index `i > 0`, skip the account unless `acct.Enabled && !acct.Invalid && !time.Now().Before(acct.CooldownUntil)`.
  2. After parsing `uerr`, set `kind := upstream.ClassifyLimit(uerr)`. If `kind != LimitNone`:
     - `MarkBenched(acctID, benchUntil(...), limit, reason)`, where:
       - `limit` = `quotaWindowName(uerr.LimitName)` for `LimitQuota`, and `""` for `LimitRate`.
       - `reason` = `"quota exhausted"` or `"rate limited"`.
     - Publish the existing account-state event (message `"<reason>: benched until <RFC3339>"`) and `Poller.Trigger(acctID)`.
     - Set `sawLimit = true` and `continue`. There is **no** `classRetries` cap for limit kinds.
     
     This replaces the `case uerr.IsUsageLimit()` branch and the 429 part of `default`.
  3. When the loop ends with `sawLimit`, or the last candidate was a limit, write `writeSynthesizedLimit(w, s.opts.Router.ExhaustedError(model, candidates))` and return 429. Never pass the raw upstream limit body through.
  4. The 5xx `classRetries` logic and the auth and plan-gate branches are unchanged, except that they also skip ineligible candidates (rule 1).

**Test helper** (`fake_keyed_test.go`):

```go
type fakeReply struct{ Status int; Body string; Header map[string]string; Stream bool }
// keyedFake serves /v1/chat/completions, picking the reply by the Bearer token; it counts hits per token.
func keyedFake(t *testing.T, replies map[string]fakeReply) (*httptest.Server, func(token string) int)
```

Use `Stream: true` to make a 200 reply emit SSE `data: {...}\n\n` chunks plus `data: [DONE]`. Build servers like `TestOpenDesignProviderRoutes` does: `accounts.NewRegistry`, `reg.AddKnown`, `router.New()`, `rtr.RebuildFull`, `New(Options{Accounts, Router, OpenDesign/Client, Live})`.

- [ ] **Step 1: Write the failing tests**

```go
func TestOpenDesign402FailsOverToNextAccount(t *testing.T) {
    // two open-design accounts od-a (sk-test-a → 402 with odInsufficient body, reset = now+96h), od-b (sk-test-b → 200)
    // POST /open-design/v1/chat/completions deepseek-v4.1-flash
    // want: 200 from od-b; body has no "insufficient"; od-a CooldownUntil within 1s of the reset in the body; CooldownReason "quota exhausted"
}
func TestBenchedAccountNotRetriedUntilReset(t *testing.T)   // after the above, 3 more requests → hits(sk-test-a) stays 1, hits(sk-test-b) == 4
func TestBenchedAccountReturnsAfterReset(t *testing.T)      // MarkBenched(od-a, time.Now().Add(-time.Second), "", "quota exhausted") (already expired) → next request is served by od-a
func TestRateLimitWalksAllCandidates(t *testing.T)          // 4 open-design accounts: three return 429 (no quota wording), the 4th 200 → client 200; each 429 account benched ~60s "rate limited"
func TestStreamingRequestFailsOverOn402(t *testing.T)       // "stream":true; od-a 402, od-b streams → client receives SSE with [DONE]
func TestAllExhaustedReturnsClearMessage(t *testing.T)      // od-a and od-b both 402 → status 429, Retry-After > 0, body contains "Next available:", no "insufficient_balance"
func TestDisabledAccountNeverTriedOnFailover(t *testing.T)  // od-a 402, od-b Enabled:false, od-c 200 → hits(b)==0, served by c
```

- [ ] **Step 2: Run them and watch them fail**

Run: `go test ./internal/proxy -run 'FailsOver|Benched|RateLimitWalks|AllExhausted|DisabledAccountNever' -count=1`
Expected: FAIL. `TestOpenDesign402FailsOverToNextAccount` gets status 402 with `insufficient_balance` in the body.

- [ ] **Step 3: Implement `benchUntil` and the loop changes** as specified.

- [ ] **Step 4: Run again and watch them pass**

Run: the Step 2 command, then `go test -race ./internal/proxy ./internal/router ./internal/accounts -count=1`
Expected: PASS, no races.

- [ ] **Step 5: Commit**

```bash
git add internal/proxy
git commit -m "feat(proxy): bench exhausted/rate-limited accounts and fail over through every candidate"
```

### Task 5: Other-provider fallback tier

**Files:**
- Modify:
  - `core/internal/router/router.go` (`Candidates` at line 207; new setter)
  - `core/internal/config/config.go` (`Settings` around line 165)
  - `core/cmd/goproxyd/main.go` (after the router is built)
  - `core/internal/admin/admin.go` (settings PUT, next to the `RebuildFull` call around line 1417)
  - `core/internal/proxy/route.go` (loop: model-not-found skip; Command Code skip for `/v1/messages`)
- Test: `core/internal/router/cross_provider_test.go`, `core/internal/proxy/cross_provider_failover_test.go`

**Interfaces:**
- Settings:
  - `Settings.CrossProviderFailover *bool \`json:"crossProviderFailover,omitempty"\``
  - `func (s Settings) CrossProviderFailoverOn() bool { return s.CrossProviderFailover == nil || *s.CrossProviderFailover }`
- Router: `func (r *Router) SetCrossProviderFailover(on bool)`, stored in an `atomic.Bool` named `crossOff` (zero value means on).
  - In `Candidates`, when `pinned && !ruled && !crossOff`, append every other account from `s.order` whose provider differs from the pinned one, after the pinned chain, in global order.
  - Groups and rules are unchanged. Unpinned flat routing already uses `s.order`, so it is unchanged.
- Wiring: `main.go` calls `rtr.SetCrossProviderFailover(cfg.Settings.CrossProviderFailoverOn())` at startup, and the admin settings PUT calls it after a successful update.
- Proxy loop:
  - If an account's provider differs from the first candidate's provider and `upstream.IsModelNotFound(uerr)`, `continue` **without** benching and without counting a retry.
  - If `path == "/v1/messages"` and the account is Command Code and it is not the first candidate, skip it before sending: the gateway converter can't carry Anthropic system or tool blocks.
- The body sent to each provider uses that provider's spelling of the model: bare id for OpenCode and Open-Design (Open-Design `deepseek-v4.1-flash` is upgraded to `-1214` by `openDesignRequest`); `mapModelToCommandSlug` for Command Code. This already happens per account; verify it with tests and don't reimplement it.

- [ ] **Step 1: Write the failing tests**

```go
// router
func TestPinnedChainAppendsOtherProviders(t *testing.T)   // accounts od1(open-design), oc1(opencode), cc1(commandcode); Candidates("open-design/deepseek-v4.1-flash") == [od1, oc1, cc1] (global order for the tail)
func TestCrossProviderOffKeepsPinnedOnly(t *testing.T)    // SetCrossProviderFailover(false) → [od1]
func TestPinnedProviderWithNoAccountsUsesOthers(t *testing.T) // no opencode accounts; Candidates("opencode-go/deepseek-v4.1-flash") == [od1, cc1]; Pick succeeds
// proxy
func TestPinnedOpenDesignFailsOverToOpenCode(t *testing.T)   // od1 → 402; OpenCode fake (Options.Client = upstream.New(ocSrv.URL)) → 200; client 200; OC fake saw model "deepseek-v4.1-flash"
func TestFallbackToCommandCodeUsesSlug(t *testing.T)        // od1 402, CC gateway fake (reuse the fake in command_test.go:139) → 200; gateway body model == "deepseek/deepseek-v4.1-flash"
func TestFallbackModelNotFoundSkipsWithoutBench(t *testing.T) // od1 → 402; oc1 → 404 "model not found"; cc1 → 200 → client 200; oc1 CooldownUntil stays zero (not benched)
func TestMessagesNotSentToCommandCodeFallback(t *testing.T) // /open-design/v1/messages; od1 402; cc1 only other → CC hits 0; client gets the clear 429
```

- [ ] **Step 2: Run them and watch them fail**

Run: `go test ./internal/router ./internal/proxy -run 'Pinned|CrossProvider|FallbackTo|FallbackModel|MessagesNotSent' -count=1`
Expected: FAIL. The router tests get only `[od1]`, and the proxy tests get the clear 429 instead of 200.

- [ ] **Step 3: Implement** as specified.

- [ ] **Step 4: Run again and watch them pass**

Run: the Step 2 command, then `go test -race ./internal/... -count=1`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/router internal/config/config.go cmd/goproxyd/main.go internal/admin internal/proxy
git commit -m "feat(router): fall back to other providers for the same model (crossProviderFailover, default on)"
```

### Task 6: Dashboard shows benched accounts with Clear

**Files:**
- Modify: `core/internal/web/web/app.js` (`accountCard` at line 815, plus the click handlers near lines 986-1000), `core/internal/web/web/styles.css`
- Test: `core/internal/admin/clear_cooldown_test.go` (Task 2) covers the endpoint. The UI is checked by syntax plus a manual step.

**Interfaces:**
- Consumes: the account JSON fields `cooldownUntil` and `cooldownReason`, and `POST /api/accounts/{id}/clear-cooldown` (Task 2).
- When `a.cooldownUntil` is in the future, `accountCard` renders this after the key line, then appends a Clear button:
  ```html
  <div class="bench-line">Benched until <local "YYYY-MM-DD HH:mm"> · <reason or "limit"> · back in <FMT.countdown(a.cooldownUntil)></div>
  ```
  ```html
  <button class="btn btn-ghost btn-sm" data-action="acct-clear-cooldown" data-aid="<id>">Clear</button>
  ```
- All values go through `escapeHtml`.
- The click handler POSTs with the existing `api.js` request helper, then refreshes state the way other account actions do. Card-level click handlers already ignore clicks on `[data-action]`.

- [ ] **Step 1:** add the rendering and the handler.
- [ ] **Step 2: Check the syntax**

Run: `node --check internal/web/web/app.js` (skip if node is missing).
Expected: no output. Then run `go test ./internal/web ./internal/admin -count=1`. Expected: PASS.

- [ ] **Step 3: Commit**

```bash
git add internal/web/web/app.js internal/web/web/styles.css
git commit -m "feat(web): show benched accounts with reset time and Clear button"
```

### Task 7: Full verification and deploy (HUMAN approval)

- [ ] **Step 1: Run the full suite**

Run: `cd core && PKG_CONFIG_PATH=$PWD/internal/tray/pkgconfig CGO_CFLAGS=-I/tmp/ayatana-compat go vet ./... && go test -race -count=1 ./internal/... ./cmd/goproxyd`
Expected: PASS. Report any failure by name.

- [ ] **Step 2: HUMAN, deploy**

Ask the human before running `./goproxy.sh build && systemctl --user restart goproxy.service`.

- [ ] **Step 3: Live check** (with the human's yes; one tiny request)

While the only account is exhausted, a request to `/open-design/v1/chat/completions` should return 429 with `Next available: od-account at 2026-12-19 18:28 UTC`, and no `insufficient_balance` text. Once the second account is added, the same request should return 200 from it.
