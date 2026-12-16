# GoProxy as opencode's sign-in server: implementation plan (Part 1)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** opencode signs in to GoProxy (device flow) and gets GoProxy's provider config, key and usage meters natively.

**Architecture:**
- New package `internal/console` serves an OpenCode-Console-compatible subset on the proxy listener (`/console/...`, `/zen/go/v1/usage`).
- New pure package `internal/usagepool` turns per-account quota windows into pool meters and per-model budgets.
- Sign-in tokens are stored hashed on API users (`users.Registry`).
- The admin UI approves sign-ins.

**Tech Stack:** Go 1.24 stdlib `net/http`, existing packages (`users`, `accounts`, `router`, `config`, `quota`), vanilla JS web UI.

**Spec:** `docs/superpowers/specs/2026-12-16-remote-pcs-and-opencode-signin-design.md` (Part 1 and "Verified facts about opencode 2.5.1"). Recorded opencode request shapes: `core/testdata/opencode-console/requests.json`.

## Global Constraints

- Branch `feature/remote-pcs`. Module `github.com/goproxy/goproxy-core`; run Go from `core/`.
- `make check` (repo root) must pass: gofmt, vet, golangci-lint v2, `go test -race`, docs check.
- Never log tokens, keys, passwords, prompts or responses. Log ids, counts and sizes.
- JSON additions backward compatible (`omitempty` where a zero value is meaningful); an old `config.json` without the new fields must load unchanged.
- Tokens are stored only as SHA-256 hex (`users.HashToken`), never in plaintext.
- No new third-party dependencies in Part 1.
- Wire formats, exactly as opencode 2.5.1 expects (JSON bodies; times as RFC 3339 strings):
  - device code reply: `{device_code, user_code, verification_uri_complete, expires_in, interval}`
  - token reply: `{access_token, refresh_token, expires_in, org_id}`
  - token errors: HTTP 400 `{"error":"authorization_pending"|"slow_down"|"expired_token"|"access_denied"|"invalid_grant"}`
  - `/api/user`: `{id, email}`; `/api/orgs`: `[{id, name}]`
  - bad Bearer on `/console/api/*`: HTTP 401 `{"_tag":"Unauthorized"}`
  - usage: `{"usage":{"rolling":M,"weekly":M,"monthly":M}}`, where M = `{status:"ok"|"rate-limited", percent:number, resetsAt:string}`
  - budget item: `{ruleID, limitDollars, spentDollars, scope:"combined", per:"set", coverage:"models", models:[{providerID, modelID, name}], vendors:[], picked:false, shared:true, resetsAt}`
- Constants: `console.OrgID = "org_goproxy"`; user code alphabet `ABCDEFGHJKLMNPQRSTUVWXYZ23456789`, format `XXXX-XXXX`; code lifetime 600 s; poll interval 2 s; `expires_in` 315360000 (10 years); max 8 console tokens per user; device-code starts limited to 10 per minute per IP and 50 pending in total; 1 credit = 0.0001 USD.

## Review Focus

1. A revoked PC: after `ClearConsoleTokens`, its old access token gets 401 and its refresh gets `invalid_grant` straight away (Task 1, Task 4).
2. Pool meters with a benched account, mixed providers and missing allowances: red only when every account in that window is out (Task 2).
3. A model only one provider serves: its budget uses only that model's candidate accounts, never the whole pool (Task 2, Task 4).
4. A flood of `device/code` calls from one IP is refused after 10 per minute, and the pending list never grows past 50 (Task 3).
5. Phone/device admin tokens cannot list, approve or deny sign-ins, or revoke them; `/console/*` is never forwarded upstream (Task 5).

---

### Task 1: Console tokens on API users, opencode settings

**Files:**
- Modify: `core/internal/config/config.go` (User, Settings, validation)
- Modify: `core/internal/users/users.go`
- Test: `core/internal/users/console_tokens_test.go`, `core/internal/config/opencode_settings_test.go`

**Interfaces:**
- Produces (config):
  ```go
  type ConsoleToken struct {
      AccessHash  string `json:"accessHash"`
      RefreshHash string `json:"refreshHash"`
      CreatedAt   string `json:"createdAt"`        // RFC 3339 UTC
      Label       string `json:"label,omitempty"`  // e.g. "192.168.5.20" or a PC name
  }
  // config.User gains: ConsoleTokens []ConsoleToken `json:"consoleTokens,omitempty"`
  type OpencodeSettings struct {
      PublicURL     string   `json:"publicURL,omitempty"`     // "http://host:port", no path; empty = derive from the request Host
      ProviderID    string   `json:"providerID,omitempty"`    // default "goproxy"
      WorkspaceName string   `json:"workspaceName,omitempty"` // default "GoProxy"
      Models        []string `json:"models,omitempty"`        // ids marked "Show in opencode"
      ModelsSet     bool     `json:"modelsSet,omitempty"`     // true once Models was chosen (even empty)
  }
  // config.Settings gains: Opencode OpencodeSettings `json:"opencode"`
  func (o OpencodeSettings) Resolved() OpencodeSettings // fills ProviderID/WorkspaceName defaults
  ```
  Validation (in the existing settings validation path):
  - `ProviderID` matches `^[a-z0-9][a-z0-9-]{0,31}$` and is not `opencode` or `opencode-go`.
  - `PublicURL` is empty, or an `http`/`https` URL with a host and no path other than `/`. A trailing `/` is stripped.
  - `WorkspaceName` is at most 64 characters.
  - `Models` has at most 500 ids.
- Produces (users):
  ```go
  const MaxConsoleTokens = 8
  var ErrInvalidGrant = errors.New("invalid_grant")
  func (r *Registry) AddConsoleToken(id, label string) (access, refresh string, err error)
  func (r *Registry) RefreshConsoleToken(refresh string) (access, newRefresh, userID string, err error)
  func (r *Registry) ClearConsoleTokens(id string) error
  func (r *Registry) ConsoleTokenCount(id string) int
  func (r *Registry) FindByName(name string) (User, bool)
  ```
  Behaviour:
  - `ByToken` accepts the user's main token or any console access token. A disabled user gets nothing.
  - `AddConsoleToken` appends a token and keeps only the newest 8.
  - `RefreshConsoleToken` adds a new pair; the old pairs stay valid. An unknown refresh token or a disabled user returns `ErrInvalidGrant`.
  - Every change calls the existing change hook, so the config is persisted. `ConfigUsers` and `ApplyConfig` round-trip `ConsoleTokens`. `Delete` drops the user's console tokens from the index.
  - Tokens come from the existing `GenerateToken`.

- [ ] **Step 1: Write the failing tests**
  ```go
  func TestConsoleTokenAuthenticates(t *testing.T)            // AddConsoleToken → ByToken(access)==id; main token still works
  func TestRefreshKeepsOldTokensValid(t *testing.T)           // refresh → new access works AND old access still works
  func TestConsoleTokensCappedAtEight(t *testing.T)           // 10 adds → ConsoleTokenCount==8; the 2 oldest access tokens no longer authenticate
  func TestClearConsoleTokensRevokes(t *testing.T)            // clear → ByToken(access)=="" and RefreshConsoleToken → ErrInvalidGrant
  func TestRefreshUnknownIsInvalidGrant(t *testing.T)
  func TestDisabledUserConsoleTokenRejected(t *testing.T)
  func TestConsoleTokensSurviveConfigRoundTrip(t *testing.T)  // ConfigUsers → new Registry.ApplyConfig → ByToken works; JSON has hashes only, never the plaintext
  func TestOpencodeSettingsDefaultsAndValidation(t *testing.T) // Resolved(); rejects "opencode", "Bad_ID", "ftp://x", "http://h/p"; strips trailing "/"
  func TestOldConfigWithoutOpencodeLoads(t *testing.T)        // a config JSON without settings.opencode and users[].consoleTokens loads; zero values
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/users/ ./internal/config/ -run 'Console|Opencode|OldConfigWithoutOpencode' -count=1`. Expected: FAIL (undefined).
- [ ] **Step 3: Implement** the interfaces above. Keep the token index in sync on every add, clear, delete and apply.
- [ ] **Step 4: Run** the same command. Expected: PASS. Then `go test -race ./internal/users/ ./internal/config/`: PASS.
- [ ] **Step 5: Commit** `feat(users): hashed opencode sign-in tokens on API users; opencode settings`.

### Task 2: Pool meters and per-model budgets (`internal/usagepool`)

**Files:**
- Create: `core/internal/usagepool/usagepool.go`
- Test: `core/internal/usagepool/usagepool_test.go`
- Modify: `core/internal/admin/provider_limits.go` (use `usagepool.DefaultAllowances`; delete the local map)

**Interfaces:**
- Produces:
  ```go
  type Slot int
  const (Rolling Slot = iota; Weekly; Monthly)
  func (s Slot) Duration() time.Duration // 5h, 7*24h, 30*24h
  type Window struct { AllowanceUSD, UsedUSD float64; ResetsAt time.Time; Limited bool }
  type AccountWindows struct { ID string; Windows map[Slot]Window }
  type Meter struct { Percent float64; Limited bool; ResetsAt time.Time; Present bool }
  type Meters struct { Rolling, Weekly, Monthly Meter }
  func (m Meters) Any() bool // true if any meter is Present
  type ModelBudget struct { LimitUSD, SpentUSD float64; ResetsAt time.Time; Slot Slot; OK bool }
  const CreditUSD = 0.0001
  var DefaultAllowances = map[config.ProviderKind][3]float64{ /* moved verbatim from admin */ }
  func FromAccount(a accounts.Account, now time.Time) AccountWindows
  func Pool(accts []AccountWindows) Meters
  func ForAccounts(accts []AccountWindows) ModelBudget
  ```
  `FromAccount` rules:
  - A disabled account returns no windows.
  - OpenCode Go and Command Code use `a.Quota.Rolling`, `Weekly` and `Monthly`.
    - Skip a window whose `Status==""`, `Percent==0` and `ResetsAt` is zero.
    - Allowance is `Window.Allowance` when greater than 0. Otherwise use `DefaultAllowances[provider][i]`, falling back to the OpenCode row.
    - Used = Percent/100 × Allowance.
    - Limited when `Status=="rate-limited"` or `Percent>=100`.
  - Open-Design uses `a.Quota.Control.Windows`.
    - `DurationSeconds` 18000 maps to Rolling, 604800 to Weekly, and 2419200 or more to Monthly. Skip anything else.
    - Allowance = `LimitCredits*CreditUSD`; Used = `UsedCredits*CreditUSD`.
    - Limited when `LimitCredits>0 && UsedCredits>=LimitCredits`.
  - Benched (`a.CooldownUntil.After(now)`): every window becomes `Limited=true` with `UsedUSD=AllowanceUSD`.

  `Pool`, per slot, over accounts that have the slot:
  - `Percent` = clamp(ΣUsed / ΣAllowance × 100, 0, 100), rounded to 1 decimal place.
  - `Limited` = all of those accounts are limited.
  - `ResetsAt` = the smallest non-zero ResetsAt among them.
  - `Present` = at least one account has the slot.

  `ForAccounts`:
  - For each present slot, left = Σ max(0, Allowance − Used).
  - Pick the slot with the least left. On a tie, Rolling wins over Weekly, which wins over Monthly.
  - `LimitUSD` = ΣAllowance; `SpentUSD` = min(ΣUsed, LimitUSD); `ResetsAt` = the min in that slot.
  - `OK=false` when no slot is present.

- [ ] **Step 1: Write the failing tests** (table-driven):
  ```go
  func TestFromAccountOpenCodeDefaultsAllowance(t *testing.T) // Allowance 0 → DefaultAllowances row; Used = pct*allow
  func TestFromAccountOpenDesignCredits(t *testing.T)         // 18000s window, 50000/100000 credits → Allowance 10.0, Used 5.0
  func TestFromAccountBenchedIsFullyUsed(t *testing.T)
  func TestFromAccountDisabledHasNoWindows(t *testing.T)
  func TestPoolMixedProviders(t *testing.T)                   // Go 12$@50% + CC 14$@0% → rolling 23.1% (6/26), not limited
  func TestPoolLimitedOnlyWhenAllOut(t *testing.T)            // one limited + one free → Limited false; both limited → true, ResetsAt = earliest
  func TestPoolSlotNobodyHasIsNotPresent(t *testing.T)
  func TestForAccountsPicksTightestSlot(t *testing.T)         // weekly has less $ left than rolling → Slot==Weekly
  func TestForAccountsOnlyGivenAccounts(t *testing.T)         // budget from [A] ignores B (Review Focus 3)
  func TestForAccountsNoWindows(t *testing.T)                 // OK false
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/usagepool/ -count=1`. Expected: FAIL (package or functions missing).
- [ ] **Step 3: Implement.** Move `defaultAllowances` from `internal/admin/provider_limits.go` to `usagepool.DefaultAllowances`, and make admin use it, keeping admin behaviour identical.
- [ ] **Step 4: Run** `go test -race ./internal/usagepool/ ./internal/admin/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(usagepool): pool meters and per-model budgets from account windows`.

### Task 3: Device sign-in store (`internal/console/devices.go`)

**Files:**
- Create: `core/internal/console/devices.go`
- Test: `core/internal/console/devices_test.go`

**Interfaces:**
- Produces:
  ```go
  type IssueFunc func(userID, label string) (access, refresh string, err error)
  type Pending struct { UserCode, IP, UserAgent string; Created, Expires time.Time }
  type PollStatus string // "pending" | "slow_down" | "approved" | "denied" | "expired"
  type PollResult struct { Status PollStatus; Access, Refresh string }
  var ErrRateLimited, ErrNotFound = errors.New("rate limited"), errors.New("not found")
  func NewDeviceStore(issue IssueFunc, now func() time.Time) *DeviceStore
  func (d *DeviceStore) Start(ip, userAgent string) (deviceCode, userCode string, err error)
  func (d *DeviceStore) Poll(deviceCode string) PollResult
  func (d *DeviceStore) Approve(userCode, userID, label string) error
  func (d *DeviceStore) Deny(userCode string) error
  func (d *DeviceStore) List() []Pending          // non-expired, oldest first
  func (d *DeviceStore) OnStart(fn func(Pending)) // optional hook (admin publishes an event)
  ```
  Rules:
  - The device code is 32 random bytes, hex-encoded. The user code follows the Global Constraints alphabet and format.
  - Codes are valid for 600 s and the poll interval is 2 s. Polling again within 2 s of the previous poll gives `slow_down`.
  - An approved result is returned once and the entry is deleted, so the next poll gives `expired`.
  - Unknown or expired codes give `expired`.
  - `Approve` calls `issue` once, then stores the tokens for the next poll.
  - Starts are limited to 10 per IP per rolling minute (`ErrRateLimited`) and 50 pending in total (also `ErrRateLimited`). Expired entries are pruned on every call.
  - Safe for concurrent use.
- [ ] **Step 1: Write the failing tests** with a fake clock:
  ```go
  func TestDeviceFlowPendingThenApproved(t *testing.T)   // pending → Approve → approved once (tokens from issue) → expired
  func TestDevicePollTooFastIsSlowDown(t *testing.T)
  func TestDeviceDenied(t *testing.T)
  func TestDeviceCodeExpiresAfterTenMinutes(t *testing.T)
  func TestDeviceStartRateLimitedPerIP(t *testing.T)     // 11th start from one IP within 60s → ErrRateLimited; other IP fine (Review Focus 4)
  func TestDevicePendingCappedAtFifty(t *testing.T)
  func TestUserCodeFormat(t *testing.T)                   // regexp ^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$
  func TestApproveUnknownCode(t *testing.T)               // ErrNotFound
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/console/ -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/console/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(console): device sign-in store`.

### Task 4: Console HTTP handler (`internal/console/handler.go`)

**Files:**
- Create: `core/internal/console/handler.go`, `core/internal/console/document.go`
- Test: `core/internal/console/handler_test.go`, `core/internal/console/document_test.go`

**Interfaces:**
- Consumes:
  - Task 1: `users.Registry` (`ByToken`, `Get`, `RefreshConsoleToken`, `ErrInvalidGrant`) and `config.OpencodeSettings`.
  - Task 2: `usagepool.FromAccount`, `Pool`, `ForAccounts`.
  - Task 3: `DeviceStore`.
- Produces:
  ```go
  const OrgID = "org_goproxy"
  type Model struct {
      ID, Name string
      Context, Output int
      InputUSD, OutputUSD, CacheReadUSD, CacheWriteUSD float64 // per 1M tokens
      Tools, Vision bool
      Efforts []string
  }
  type Deps struct {
      Users      *users.Registry
      Devices    *DeviceStore
      Settings   func() config.OpencodeSettings          // already Resolved()
      Models     func(ctx context.Context) []Model        // full list; the handler applies the Show-in-opencode filter
      Accounts   func() []accounts.Account
      Candidates func(model string) []string               // router.Candidates: account IDs
      AdminURL   func(r *http.Request) string               // e.g. "http://192.168.5.144:4881"
      Now        func() time.Time
      Log        func(format string, args ...any)          // may be nil
  }
  func NewHandler(d Deps) http.Handler
  func ConfigDocument(s config.OpencodeSettings, baseURL string, models []Model) map[string]any
  func FilterModels(s config.OpencodeSettings, all []Model) []Model // ModelsSet → only ids in s.Models (catalog order); else all
  ```
  Routes (anything else under `/console/` gets 404 `{"error":"not found"}`):
  - `POST /console/auth/device/code` (JSON or form body; `client_id` ignored).
    - Calls `Devices.Start(clientIP, User-Agent)`. On `ErrRateLimited`: 429 `{"error":"slow_down"}`.
    - Reply: `verification_uri_complete = AdminURL(r)+"/#opencode-approve?code="+userCode`, `expires_in` 600, `interval` 2.
  - `POST /console/auth/device/token`
    - grant `urn:ietf:params:oauth:grant-type:device_code`: poll result mapped to the token reply or a 400 error.
    - grant `refresh_token`: `Users.RefreshConsoleToken`. On `ErrInvalidGrant`: 400 `{"error":"invalid_grant"}`.
    - The `org_id` in the reply is always `OrgID`.
  - `GET /console/api/user` returns `{id:userID, email: <user name lowercased, non [a-z0-9.-] → "-">+"@goproxy.local"}`.
  - `GET /console/api/orgs` returns `[{id:OrgID, name:Settings().WorkspaceName}]`.
  - `GET /console/api/v2/config` returns `ConfigDocument(Settings(), baseURL, FilterModels(...))`. `baseURL` = `Settings().PublicURL` when set, else `"http://"+r.Host`.
  - `GET /console/api/policies/current-budgets`: one item per filtered model with `InputUSD>0 || OutputUSD>0`.
    - Its accounts are the `Accounts()` entries whose ID is in `Candidates(id)`, run through `FromAccount`, then `ForAccounts`. Skip the model when `!OK`.
    - `ruleID` = `"goproxy:"+id`; `models[0].providerID` = `Settings().ProviderID`.
    - A zero ResetsAt becomes now + 5h.
  - `GET /zen/go/v1/usage`: `Pool` over all accounts.
    - If `!Any()`: 403 `{"error":"no usage windows"}`.
    - A missing meter becomes `{status:"ok", percent:0, resetsAt:now+slot.Duration()}`.
    - A limited meter has status `rate-limited`.
  - `GET /console/{org}/activity/overview`: 302 to `AdminURL(r)+"/#statistics"`, without auth.
  - Auth for `/console/api/*` and `/zen/go/v1/usage`: `Authorization: Bearer` passed to `Users.ByToken`.
    - On failure, `/console/api/*` returns 401 `{"_tag":"Unauthorized"}`, and the usage route returns 401 `{"error":"unauthorized"}`.

  `ConfigDocument` shape:
  ```json
  {"providers": {"<ProviderID>": {"name": "<WorkspaceName>", "package": "@ai-sdk/openai-compatible",
     "settings": {"baseURL": "<baseURL>/v1"},
     "models": {"<id>": {"name": "...", "limit": {"context": N, "output": N},
        "cost": {"input": x, "output": y, "cache": {"read": r, "write": w}},
        "capabilities": {"tools": true, "input": ["text"] | ["text","image"], "output": ["text"]},
        "variants": [{"id": "<effort>", "settings": {"reasoningEffort": "<effort>"}}]}}}},
   "policies": [{"action": "provider.use", "resource": "opencode", "effect": "deny"},
                {"action": "provider.use", "resource": "opencode-go", "effect": "deny"}]}
  ```
  - Omit `limit` keys that are 0.
  - Omit `variants` when there are no efforts.
  - Omit `cost` when every price is 0.

- [ ] **Step 1: Write the failing tests** (httptest, fake `users.Registry` with one user, fake accounts and candidates):
  ```go
  func TestReplayRecordedOpencodeSignIn(t *testing.T)        // drive core/testdata/opencode-console/requests.json in order:
                                                              // code → token(pending) → approve via Devices → token(ok) → user → orgs → config → budgets → usage; assert shapes
  func TestTokenRefreshAndRevoke(t *testing.T)               // refresh ok; ClearConsoleTokens → refresh 400 invalid_grant, /console/api/user 401 {"_tag":"Unauthorized"} (Review Focus 1)
  func TestDeviceCodeRateLimitedIs429(t *testing.T)
  func TestUsage403WithoutWindows(t *testing.T)
  func TestUsageLimitedMeter(t *testing.T)                   // both accounts limited → "rate-limited"
  func TestBudgetsUseModelCandidatesOnly(t *testing.T)       // model X candidates [A] → limit from A only (Review Focus 3)
  func TestBudgetsSkipFreeModels(t *testing.T)
  func TestConfigBaseURLFromHostOrPublicURL(t *testing.T)
  func TestActivityOverviewRedirects(t *testing.T)
  func TestUnknownConsolePath404(t *testing.T)
  func TestConfigDocumentGolden(t *testing.T)                // compare to core/internal/console/testdata/config_document.golden.json (explicit input ["text"] vs ["text","image"]; variants; omitted zero fields)
  func TestFilterModels(t *testing.T)                        // ModelsSet false → all; true+empty → none; order follows catalog
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/console/ -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Use the client IP from `r.RemoteAddr` only; never trust `X-Forwarded-For`.
- [ ] **Step 4: Run** `go test -race ./internal/console/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(console): OpenCode-Console-compatible sign-in, config and usage routes`.

### Task 5: Wiring, model list, admin approval API

**Files:**
- Modify:
  - `core/internal/proxy/proxy.go`: `Options.Console http.Handler`; mount `/console/` and `/zen/go/v1/usage` when it is not nil
  - `core/internal/proxy/opencode_models.go` (new)
  - `core/cmd/goproxyd/main.go`
  - `core/internal/admin/admin.go`, `core/internal/admin/opencode_signins.go` (new), `core/internal/admin/users.go`
  - `core/internal/admin/openapi.json`, `core/internal/admin/testdata/state_keys.golden` (only if `/api/state` gains keys)
- Test:
  - `core/internal/proxy/opencode_models_test.go`
  - `core/internal/admin/opencode_signins_test.go`
  - `core/internal/proxy/console_mount_test.go`

**Interfaces:**
- Consumes: Tasks 1–4.
- Produces:
  ```go
  // proxy
  func (s *Server) OpencodeModels(ctx context.Context) []console.Model
  ```
  `OpencodeModels` builds the list in this order:
  1. OpenCode catalog (`s.opts.Client.Models`):
     - bare ids, skipping ids that contain `embed`;
     - `Context`/`Output` and `Efforts` from `config.FactsFor(config.ProviderOpenCode, id)`;
     - `Vision` from `config.VisionCapable`;
     - name from the facts or catalog display name when known, else the id;
     - prices from the same lookup the Models page uses for that provider, 0 if unknown.
  2. Command Code catalog (`s.opts.Command.CommandCatalog()`):
     - ids `commandcode/<slug>`, using the entry's name and prices.
  3. Open-Design catalog (`s.openDesignModels`):
     - ids `open-design/<id>`, using its facts and prices.
  - `Tools` is true for all.
  - Catalog errors leave that block out, and are logged as a count only.

  The admin API is web login or operator admin token only. **Device (phone) tokens get 403** from a new `authWeb` middleware.
  - `GET /api/opencode/signins` returns `{pending:[{userCode, ip, userAgent, created, expires}], users:[{id, name, consoleSignins}]}`.
  - `POST /api/opencode/signins/approve` `{userCode, userID?, newUserName?}` (exactly one of the two):
    - creates the user (enabled, no limits) if `newUserName` is set;
    - then calls `Devices.Approve(userCode, id, ip)` and replies `{userID}`;
    - returns 404 on an unknown code.
  - `POST /api/opencode/signins/deny` `{userCode}`.
  - `POST /api/users/{id}/console-revoke` calls `ClearConsoleTokens`.
  - `GET /api/opencode/connect` returns `{server, command}`:
    - `server` = (PublicURL or `"http://"+<request host name>+":"+<proxy port>`) + `"/console"`;
    - `command` = `opencode auth login opencode --method device --answer server=<server>`.
  - The user JSON in `/api/users` gains `consoleSignins` (count).
  - `settings.opencode` is readable and patchable through the existing settings API, validated by Task 1.
  - `Devices.OnStart` publishes the SSE event `opencode.signin.pending` (`{userCode, ip}`) on the admin event bus.

  In `main.go`:
  - build `DeviceStore` with `issue = users.AddConsoleToken`;
  - build `console.NewHandler` with `Candidates = router.Candidates`, `Accounts` = an accounts registry snapshot, `Models = proxyServer.OpencodeModels`, and `AdminURL` = the request host name plus the admin listener port (`http`);
  - pass the handler in `proxy.Options.Console`. If this creates a construction cycle, set it with a setter.
- [ ] **Step 1: Write the failing tests**
  ```go
  func TestConsoleRoutesMountedOnProxy(t *testing.T)         // GET /console/api/orgs without auth → 401 {"_tag":"Unauthorized"}; with Console nil → 404; never reaches upstream fake
  func TestOpencodeModelsOrderAndIds(t *testing.T)           // bare, commandcode/…, open-design/…; embeddings skipped; efforts from facts
  func TestApproveCreatesUserAndTokenWorks(t *testing.T)     // start → approve newUserName → poll approved → token authorizes /v1/models
  func TestSigninEndpointsRejectDeviceTokens(t *testing.T)   // device token → 403 on list/approve/deny/revoke (Review Focus 5)
  func TestConsoleRevokeEndpoint(t *testing.T)
  func TestConnectCommand(t *testing.T)                      // PublicURL set vs derived
  func TestSettingsOpencodePatchValidated(t *testing.T)      // providerID "opencode" → 400
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/proxy/ ./internal/admin/ -run 'Console|Opencode|Signin|ConnectCommand' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Add every new admin route to `openapi.json`. If `/api/state` exposes settings, update `state_keys.golden` for the `opencode` keys only.
- [ ] **Step 4: Run** `cd .. && make check`. Expected: exit 0.
- [ ] **Step 5: Commit** `feat: serve opencode sign-in on the proxy; admin approval API`.

### Task 6: Web UI

**Files:**
- Modify: `core/internal/web/web/app.js`, `api.js`, `index.html`, `styles.css`
- Test: `core/internal/admin/webui_e2e_test.go` (extend, following its existing pattern)

**Interfaces:**
- Consumes: the Task 5 admin API and the SSE event.
- Produces:
  - **Approve view** at `#opencode-approve?code=XXXX-XXXX`, reachable after login:
    - lists pending sign-ins, with the matching code highlighted;
    - for each, shows the code, IP, client and age;
    - has a user picker: existing users, plus "New user: opencode on <ip>", which is the default unless a user with that exact name exists;
    - Approve and Deny buttons;
    - a success message: "Approved. opencode on that PC is now signed in to GoProxy."
  - **Settings → "opencode" card:**
    - fields: "Address opencode uses to reach GoProxy" (`publicURL`, placeholder = the derived address), "Provider name in opencode" (`providerID`), "Workspace name" (`workspaceName`);
    - a "Connect opencode by hand" box showing the `GET /api/opencode/connect` command with a Copy button;
    - the pending sign-ins count, linking to the approve view.
  - **Models page:**
    - a "Show in opencode" checkbox per model row, using the same ids as `OpencodeModels`;
    - while `modelsSet` is false, every box is checked;
    - the first change saves `modelsSet:true` with the full checked list.
  - **Users page:** an "opencode sign-ins: N" line and a "Revoke" button when N > 0.
  - **Toast** on `opencode.signin.pending`: "opencode on <ip> wants to sign in", with a link to the approve view.
  - Phone-width layout follows the existing mobile rules.
- [ ] **Step 1:** Extend the e2e test: the approve view lists a pending sign-in and approving it calls the API; the Models checkbox state round-trips. Run it. Expected: FAIL.
- [ ] **Step 2:** Implement.
- [ ] **Step 3: Run** `make check`. Expected: exit 0.
- [ ] **Step 4: Commit** `feat(web): approve opencode sign-ins, opencode settings, Show in opencode`.

### Task 7: Docs

**Files:**
- Modify: `docs/runbook.md`, `docs/API.md`, `AGENTS.md`, `SECURITY.md`, `CHANGELOG.md`

- [ ] **Step 1:** Write the following:
  - **Runbook, "Connect opencode to GoProxy":**
    - the command;
    - approving in the web UI;
    - what the owner should then remove from opencode's config;
    - revoking;
    - the manual check with an isolated opencode profile, which needs its own HOME and its own `opencode service set port`.
  - **API.md:** the sign-in endpoints, marked "web login only, not device tokens".
  - **AGENTS.md:** add `/console/*` and `/zen/go/v1/usage` to the proxy endpoint list, and `internal/console` and `internal/usagepool` to the layout table.
  - **SECURITY.md:** the device approval model, and the fact that tokens are stored hashed.
  - **CHANGELOG.md:** the user-visible lines.
- [ ] **Step 2: Run** `make check`. Expected: exit 0 (docs-check included).
- [ ] **Step 3: Commit** `docs: opencode sign-in through GoProxy`.
