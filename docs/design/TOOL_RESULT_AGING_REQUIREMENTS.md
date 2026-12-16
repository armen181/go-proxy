# Tool-Result Aging — Integration Requirements for GoProxy

> **Status:** historical requirements (2026). Parts are implemented; the code is the reference. Verify against the code before relying on this document.

> How to port codex-router's **tool-result aging** (compaction of old, large
> tool outputs that get replayed and re-billed on every turn) into GoProxy.
> Requirements + design derived from a deep investigation of:
>
> - `duolahypercho/codex-router` `src/tool-result-aging.mjs` (171 lines),
>   `tool-result-aging-state.mjs` (179), `tool-result-retention.mjs`,
>   `scripts/measure-tool-result-aging.mjs`, `scripts/aging-benchmark.mjs`,
>   and the wiring in `router.mjs` (`ageToolResults` at router.mjs:1636).
> - GoProxy's current pipeline: `core/internal/proxy/route.go`
>   (`serveInference` :57 → `forwardWithRetry` :564 → `doForward` :674),
>   `core/internal/upstream/convert.go` (`convertMessages` :261,
>   `convertToolResultParts` :410, `toolResultOutput` :401),
>   `core/internal/config/config.go` (`Settings` :127),
>   `core/internal/store/store.go` (`RequestRecord` :71),
>   `core/internal/admin/admin.go`.
>
> **Note on current repo state:** commit `bc044a9` already landed the
> codex-router parity fixes (incremental streaming / B1, wire conversion,
> entitlement). This document builds on that tree (clean at time of writing).
>
> Status: implemented — landed in b1f1d14..482534c — see `core/internal/aging/{aging,receipt,state}.go`, `core/internal/proxy/route.go` `serveInference` hook, `store.RequestRecord` fields, admin purge endpoint, app settings/statistics surfaces. Spec body retained as reference.

---

## 1. Problem statement

In agentic sessions, every tool call's result (command output, file reads,
search results, git diffs) is **replayed in the request body on every
following turn** — and therefore **re-billed as input tokens every turn** —
long after the model has already acted on it.

Concrete cost with your setup:

- A single large `git diff` or `ls -R` output of, say, 200 KB is ~60k input
  tokens (at ~3.3 chars/token for code) **re-sent on every turn** of a
  session that may run 10-50 turns.
- On the GOAT plan ($70/month window), repeated replays of one big output can
  burn a meaningful share of the window.
- The upstream prompt-prefix cache (`StableThreadID` → `cached_tokens`)
  mitigates but does not eliminate this: the bytes are still *sent* and
  *billed*; the cache only reduces the price of the *identical prefix*. A
  conversation that changes after the big output (which is every turn) busts
  prefix continuity for the tail of the context.

**What tool-result aging does:** after the model has demonstrably acted on a
tool result, replace that result in the forwarded body with a compact
**receipt** (size, sha256, rerun instruction, head/tail preview). The original
bytes are parked to a private retention store so nothing is ever destroyed.

### Goals

1. Reduce input-token spend on tool-heavy sessions (directly extends the GOAT
   window and cuts OpenCode-account usage).
2. Never touch a result the model has not acted on yet (no correctness risk to
   the active tool loop).
3. Never touch recent results (the newest frontier stays byte-for-byte
   intact).
4. Keep every original byte in a private, bounded, TTL'd retention store
   **when enabled** (default: receipts only, matching codex-router's shipped
   behavior; retention is an opt-in `retentionTTLDays > 0`) — aging is a
   *copy* optimization, never data loss.
5. Opt-in, with explicit three-case semantics (never configured / configured
   off / configured on) — matching the vision bridge design.
6. Fully observable: per-request counters in the request log + dashboard,
   and a measurable-savings view.

### Non-goals (v1)

- Aging for **native GPT / Responses-format** turns (GoProxy only proxies
  OpenAI-compatible + Command Code gateway today; the aged format is
  chat.completions `tool` messages).
- Model-side summarization of the result (the receipt is a mechanical
  rewrite + preview, not an AI summary — no hallucination surface).
- Eviction of retained bytes into the turn (nothing reads them back; the
  rerun instruction is the recovery path).

---

## 2. Reference: codex-router's design (what we port)

### 2.1 The policy (`ageToolResults`, tool-result-aging.mjs:87-171)

A result qualifies for aging **only if all** of these hold:

1. **It is a tool output** — item type `function_call_output` /
   `custom_tool_call_output` (:12).
2. **The model acted on it** — a *later* model-authored item exists in the
   input (assistant message, `function_call`, `custom_tool_call`, or
   `reasoning`) (:19-22, :106-112). The proof is computed walking the input
   backwards: `actedAfter[i]` is true if anything model-authored comes after
   index `i`. This is the **correctness guarantee** — an unacted result is
   never rewritten, because the model may still need it.
3. **It is textual** — output is a string or a list of `text` parts (:24-41).
   Binary parts are skipped.
4. **It is large** — `> 32 KiB` (`TOOL_RESULT_AGING_MIN_BYTES`, :8).
5. **It is not in the newest frontier** — the last `4` outputs
   (`TOOL_RESULT_AGING_FRONTIER`, :9) are always protected (:116). The model
   is working on those right now.
6. **It actually saves bytes** — the rewritten receipt must be smaller than
   the original (:147-149); otherwise skip.

Counters returned: `toolResultsAged`, `toolResultsEvaluated`,
`toolResultBytesBefore/After/Saved`, `toolResultBytesLargest`. A disabled
pass returns zeroed stats — "off" is distinguishable from "on and nothing
qualified" (:101-104).

### 2.2 The receipt (`resultReceipt`, :55-71)

```text
[Older tool result compacted by Codex Router after the model acted on it: 512000 bytes, sha256:<hex>.
Repeat the preceding <toolName> call with the same arguments if exact or omitted content is needed.
The original result remains in Codex; only this routed copy was compacted.]

--- beginning of original result ---
<first 1024 chars>
--- omitted middle of original result ---
<last 1024 chars>
--- end of original result ---
```

Properties:

- **Size + sha256** — the model can verify a re-run produced the same bytes.
- **Tool name** — from the matching `function_call`/`custom_tool_call`
  (`callNames`, :73-85) so the receipt says exactly which call to repeat.
- **Head/tail preview** — 1024 chars each (`PREVIEW_CODE_UNITS`, :11),
  surrogate-pair safe (:43-53). Enough context to answer "what did that do"
  without the full payload.
- **Recovery is explicit** — the model is told to re-invoke the tool if exact
  content is needed. No ambiguity, no hallucination.

### 2.3 Retention (tool-result-retention.mjs)

- Full originals are parked in `<state>/retained-tool-results/`, owner-private
  (mode 600 dir), **excluded from support bundles** — the first place the
  router persists model-visible content.
- **Bounded, not evicting**: 512 files / 512 MiB caps
  (`RETENTION_MAX_FILES` / `RETENTION_MAX_TOTAL_BYTES`); at a cap the store
  stops accepting new results and eligible results pass through *uncompacted*
  — a safe failure, never silent loss.
- **TTL 7 days default** (`RETENTION_DEFAULT_TTL_DAYS`), min 1 day, `0` =
  keep until explicit purge. Self-drains at the caps; purge is report-first
  (`--dry-run` default) and deletes only files the store's own naming
  conventions produced (`.result` / `.stage.<hash>` patterns) — never
  somebody else's files.
- The writer validates names and caps before each write; expiry runs on the
  next write, not on a timer.

### 2.4 Settings & opt-in (tool-result-aging-state.mjs)

- State file `tool-result-aging.json`: `{ version:1, enabled, nativeEnabled,
  retentionTtlDays, defaulted }`.
- **Both paths default OFF.** Compaction rewrites what the model sees
  mid-conversation — an experiment to opt into, not a default to discover.
- Three-case semantics: absent file = never configured (default applies);
  stored value = operator's answer, kept verbatim forever; malformed file =
  **off**.
- Hard env kill-switch `CODEX_ROUTER_TOOL_RESULT_AGING=0`.
- TTL semantics: absent = default (a later release may change it); stored `0`
  = "keep until I say otherwise" and a default must never overwrite that
  choice (expiry deletes bytes the model saw).

### 2.5 Measurement

- `scripts/measure-tool-result-aging.mjs` — replays a real rollout
  (`ROLLOUT.jsonl`) through `ageToolResults` and reports bytes/tokens before
  vs after (chars-per-token 3.3 heuristic), reduction %, and the per-pass
  stats. Zero provider quota spent.
- `scripts/aging-benchmark.mjs` — reports *actual* savings from
  `usage-events.jsonl` events (`toolResultsAged`, `toolResultBytesSaved`).

### 2.6 Where it runs in codex-router

`ageToolResults(normalized, { enabled: toolResultAgingEnabled() })` runs
inside the request builder (router.mjs:1636, inside `summarize` :1624 and
the normal turn path) — i.e. **on the input array before forwarding**, with
the aged input then bridged (vision) and serialized.

---

## 3. GoProxy integration design

### 3.1 The message shape we operate on

GoProxy's request body is **OpenAI chat.completions JSON**. Tool interaction
arrives as:

- **assistant** messages with `tool_calls: [{ id, type:"function",
  function:{name, arguments} }]` (parse shape in convert.go:105-114).
- **tool** messages with `tool_call_id` + `content` (string, or a parts array
  `[{type:"text", text}, ...]`) — `openAIMessage` :102-103,
  `convertToolResultParts` :410-441.

The body is read fully in `serveInference` (route.go:57: `io.ReadAll`,
32 MB cap) before forwarding. **This is the ideal, and only, place to
rewrite** — the whole conversation history is in one JSON document.

### 3.2 Integration point (single hook)

```
routeInference (route.go:35)
  └─ serveInference (route.go:57)
       ├─ body = io.ReadAll(...)                            ← full chat.completions body
       ├─ routeModel, model, body := extractModel(body)
       ├─ ... user budget / rate-limit / model-access checks ...   (original body)
       ├─ [NEW] body, ageStats := s.toolAging().MaybeAge(routeModel, body)
       │          └─ rewrites old tool-message contents in place
       ├─ [NEW] vision bridge (future; order: aging BEFORE bridge — aged
       │          receipts are text, so bridge sees smaller payloads)
       ├─ pick := Router.Pick(routeModel)
       ├─ forwardWithRetry(ctx, w, body, ...)               ← forward the AGED body
       └─ store + SSE event (rec.AgeStats = ageStats when aged)
```

**Single insertion point** in `serveInference` between the user checks and
`forwardWithRetry`. Properties:

- The user checks (budget/rate-limit/model-access) keep running on the
  **original** body — a 403 must not be preceded by work, and aging is pure
  request rewriting, not billing.
- The aged body flows through the existing retry/failover machinery
  unchanged; a failover retry reuses the aged body (aging runs once per
  request, not once per candidate).
- The response cache key (`cacheKey`, cache.go:121) is computed on the
  **aged** body — two turns that differ only in already-aged history still
  differ (the receipts carry per-result sha256 + previews), so cache
  correctness is preserved. (Cache-relevant only when `responseCache` is on
  and the request is non-streaming.)
- **Order vs vision bridge**: aging first, bridge second. Aged tool results
  are plain text receipts — the bridge's `hasImage` scan sees fewer/cleaner
  bytes. The two features are independent; this document is aging-only, but
  the hook order is specified so both can coexist.

### 3.3 The aging algorithm for chat.completions shape

Port `ageToolResults` with the shape adapted from codex-router's Responses
items to OpenAI messages:

```
ageMessages(messages []openAIMessage) ([]openAIMessage, AgeStats):
  1. Compute "actedAfter" for each message index:
     walk backwards; mark actedAfter[i]=true if any LATER message
     is assistant (has tool_calls OR non-empty content).
     (OpenAI equivalent of codex's modelActed: an assistant message is
     always model-authored; "the model acted on the tool result" is
     satisfied by a later assistant message, which in chat.completions is
     exactly the turn that follows the tool result.)
  2. Find candidate tool messages: role == "tool".
  3. Protect the LAST `frontier` (4) tool messages by index.
  4. For each non-protected candidate:
       - text := extractToolResultText(m)      // string content, or join
                                                // [{type:"text",text}] parts
       - if text == "" → skip (non-textual / empty)
       - size := len(bytes)
       - if size <= minBytes (32 KiB) → skip
       - if !actedAfter[i] → skip               // model never saw it
       - receipt := buildReceipt(text, toolNameFor(m))
       - if len(receipt) >= size → skip         // no savings
       - replace m.Content with receipt (string form); keep
         tool_call_id intact (the pairing with the assistant tool_call
         must not break — the gateway matches results by toolCallId)
       - tally stats
  5. Return (messages, stats)
```

**Critical shape detail — keep `tool_call_id`:** GoProxy's converter pairs a
`tool-result` part with its `toolCallId` (convert.go:421-437) and the gateway
requires it. The rewrite replaces **only `content`**, never
`tool_call_id`/`role`.

**Tool name for the receipt:** derive from the matching assistant `tool_calls`
entry by id (the `toolNames` map already built in `convertMessages`,
convert.go:264-267) — the receipt says "Repeat the preceding `<name>` call".

**Frontier semantics in chat.completions:** the last N `tool` messages (not
all messages). This matches "the outputs the model is working on right now".

### 3.4 New Go module: `core/internal/aging/`

| File | Purpose |
|---|---|
| `aging.go` | `AgeMessages([]openAIMessage) ([]openAIMessage, Stats)` — the policy (3.3) |
| `receipt.go` | `BuildReceipt(text, toolName) string` — size/sha256/preview format (2.2) |
| `retention.go` | retention store: write original, caps (512/512MiB), TTL, purge (2.3) |
| `settings.go` | three-case settings read/write (2.4) |
| `aging_test.go` | unit tests |

Dependencies: `crypto/sha256`, `encoding/json`, `os`, `path/filepath` —
all stdlib; no new deps.

### 3.5 Config & settings (config.go)

Extend `config.Settings` (config.go:127) — pointer + omitempty, like
`Notifications`:

```go
// ToolResultAging enables compacting old, large tool results in the
// forwarded body after the model has acted on them (default unset/off).
ToolResultAging *ToolResultAgingSettings `json:"toolResultAging,omitempty"`
```

```go
type ToolResultAgingSettings struct {
    Enabled bool `json:"enabled"`
    // MinBytes is the size floor for aging (default 32 KiB; 0 → default).
    MinBytes int `json:"minBytes,omitempty"`
    // Frontier is the number of newest tool results always left intact
    // (default 4; 0 → default).
    Frontier int `json:"frontier,omitempty"`
    // RetentionTTLDays is how long original bytes are kept
    // (default 7; 0 = keep until explicit purge).
    RetentionTTLDays int `json:"retentionTTLDays,omitempty"`
}
```

`Normalize()` / `Validate()` (config.go:458+) clamp `MinBytes`/`Frontier`/
`RetentionTTLDays` to sane ranges (mirror the retention bounds: 1..365 days
or 0).

### 3.6 Retention store location + I/O budget

`<data-dir>/retained-tool-results/` (the same dir as `requests.log`), mode
`0700`, files `0600`:

```
<data-dir>/retained-tool-results/
  .retention-key
  <base62-43>.result          ← one original tool result
  .<name>.stage.<32-hex>      ← atomic write staging (tmp + rename)
```

File naming follows codex-router (`RESULT_FILE_PATTERN`); purge only touches
names matching the store's own patterns.

#### I/O budget — zero writes in the default mode

**Default mode (receipts only): the aging pass performs ZERO disk writes.**
It is a pure in-memory rewrite of the request body (`io.ReadAll` already read
it) — the receipt replaces the `tool` message content, the counters go into
`RequestRecord`, and nothing touches disk beyond the existing ~300-byte
`requests.log` append that already happens today (`finish()`, route.go:1362).

When **file retention is enabled** (`retentionTTLDays > 0`), a write happens
only under all of these conditions:

1. The request actually contains a qualifying result: > 32 KiB, textual,
   older than the frontier, already acted on by the model.
2. The rewrite **saves bytes** (receipt smaller than original — the policy
   already checks this at 3.3 step 4).
3. **Hash-deduped**: an in-memory `map[string]struct{}` of sha256 hashes
   (`seen`, ≤512 entries, ~tens of KiB) answers "have I aged these exact
   bytes?" before any disk I/O. A result whose hash is already known is
   **not written again** — the same big output replayed across turns costs
   exactly one write on disk, ever, not one per turn.

Realistic profile (retention enabled):

| Situation | Retention writes |
|---|---|
| Text-only request, no tool calls | **0** |
| Tool loop, results < 32 KiB | **0** |
| Tool loop, one 200 KiB result, first occurrence | **1** write (~200 KiB) |
| Same session, same 200 KiB result replayed 30 turns | **0** (hash-hit, already stored) |
| Fresh session, same bytes | **0** (hash-hit across sessions) |
| 5 different large results in one turn | **5** writes |

The write itself is a single `WriteFile` to a staging file + `Rename`
(atomic), ~ms.

**Memory:** the hash set is ≤512 entries (~tens of KiB), guarded by a
`sync.Mutex`. No result content is held in memory; each write streams the
bytes it already has in the request body (transient per request).

**Failure mode:** if a retention write fails (disk full, perm error), the
aging pass **logs and proceeds without the receipt** (the request is
forwarded unchanged — never failed, never partially rewritten). A write
failure must not degrade the turn; the only cost is "did not save bytes this
time."

#### Why not an in-memory database (H2/SQLite)? — codex-router uses NONE

**Verified against codex-router's committed code: it has no database of any
kind.** `package.json` dependencies are only `proper-lockfile` (file locking)
and `undici` (HTTP client). All state is plain in-memory JS structures plus
JSON files on disk:

- `tool-result-aging.mjs` — **stateless pure function**: `ageToolResults`
  takes the input array, returns the rewritten array + counters. No state,
  no storage, no DB.
- `usage-events.mjs` — in-memory `let lineCache = { key, lines }` (a small
  cache keyed on file size/mtime to avoid rescanning a growing JSONL);
  persistence is the append-only JSONL file.
- `vision-bridge.mjs` — `new Map()` for the evidence cache (bounded by
  entry count + bytes, LRU eviction) + `visionReadsInFlight = new Map()` for
  in-flight dedup.
- `rate-limit-state.mjs` — read the JSON file (`readDocument`), mutate a
  plain object, write it back atomically.

**GoProxy should do the same — Go stdlib only, no JVM, no SQLite, no extra
dependencies.** The aging feature's entire state is:

```go
// in-memory, package-level (or on the Server struct):
type agingState struct {
    mu     sync.Mutex
    // seen hashes of already-aged results (dedup: same bytes across turns
    // are never re-processed / re-written).
    seen map[string]struct{}   // sha256 hex → struct{}  (≤512 entries)
    // totals for the dashboard (counters, derived from requests.log too).
}
```

Loaded once at startup from the retention dir's file names (which encode the
hash) or from `requests.log` aging counters; held in a `map[string]struct{}`
guarded by a `sync.Mutex`; persisted (when retention is enabled) as flat
`.result` files via atomic write + rename. **That is the whole storage
design — identical in spirit to codex-router: plain in-memory maps + flat
files, Go stdlib only.**

#### Retention of originals is OPTIONAL (default OFF) — matching codex-router's real behavior

Deep investigation of codex-router's committed code: `ageToolResults`
(tool-result-aging.mjs:87) is a **pure in-memory rewrite** — it takes no
storage path, writes nothing, and returns only the rewritten input + counters
(grep for `writeFileSync` in the aging module: none). The retention module
(`tool-result-retention.mjs`) contains **only readers, purgers, and expirers**
(`retainedToolResultsUsage`, `purgeRetainedToolResults`,
`expireRetainedToolResults`) — **no writer exists anywhere in the request
path**; the `.retained-tool-results/` directory is never populated by the
hot path. The receipt's recovery story is the **"repeat the call"**
instruction, not a stored file.

So GoProxy should match the shipped behavior:
- **Default: receipts only, no originals persisted.** The receipt (size,
  sha256, tool name, head/tail preview, "repeat the call") is the entire
  feature. Zero disk writes, zero retention concerns, hash-dedup is just the
  in-memory set.
- **Optional `retentionTTLDays` > 0** enables storing originals as flat files
  (one per distinct hash, 512/512 MiB caps, 7-day default TTL, report-first
  purge) for forensic recovery — implemented behind the same in-memory hash
  set so a replay never re-writes.

### 3.7 Request logging & observability

Extend `store.RequestRecord` (store.go:71) with:

```go
// ToolResultsAged is the count of tool results compacted in this request.
ToolResultsAged int `json:"toolResultsAged,omitempty"`
// ToolResultBytesSaved is the estimated input bytes removed from the body.
ToolResultBytesSaved int64 `json:"toolResultBytesSaved,omitempty"`
```

- These ride the existing `requests.log` JSONL + SSE `request.done` event,
  so the dashboard and Statistics tab can render them with **zero new
  plumbing**.
- The aged **receipt** is part of the forwarded body → with `captureBodies`
  on it is captured like any other body (consistent with existing behavior).
  The retention store holds the originals privately — and is **excluded from
  any future support-bundle/export** (mirror codex-router).

### 3.8 Admin API surface (admin.go)

- `GET /api/state` → add a `toolResultAging` block to the settings map
  (admin.go:229): resolved settings + last-known stats (aged count, bytes
  saved, retention dir size).
- `GET/PUT /api/settings` already serializes `config.Settings` — the block
  rides along for free.
- New (small): `POST /api/actions/aging/purge` — purge retained originals
  (report-first response, or `?yes=1` to actually purge). Mirrors
  codex-router's report-first purge.

### 3.9 Desktop app surface (app/)

- **Settings tab**: enable toggle (default off), min-bytes / frontier /
  retention-TTL fields (advanced), "purge retained originals" action,
  "savings so far" summary line.
- **Statistics tab**: per-day `toolResultsAged` + `toolResultBytesSaved`
  aggregates from `requests.log` (the stats builder already aggregates
  RequestRecords — add two fields to `BuildStats`).
- **Dashboard live line** (optional): show bytes-saved tick per request.

### 3.10 Privacy & safety notes

- Retention originals are **command/tool output** — the same class as
  request bodies. They are stored owner-private, excluded from exports, and
  TTL'd. This is a new persistent *content* store (the first for GoProxy
  beyond opt-in `captureBodies`) — the settings must say so in the UI.
- The receipt itself contains the first/last 1 KiB of the original — a
  deliberate, small leak by design (it is what makes the preview useful).
  Document it.

---

## 4. Requirements checklist (acceptance criteria)

### R1 — Core aging behavior
- [ ] **R1.1** A request body containing a `tool` message whose result is
      > 32 KiB, textual, and followed by a later assistant message is
      rewritten: `content` becomes the receipt; `role`/`tool_call_id` intact.
- [ ] **R1.2** A result with no later assistant message is never touched.
- [ ] **R1.3** The last 4 tool messages are never touched.
- [ ] **R1.4** A result ≤ 32 KiB is never touched.
- [ ] **R1.5** Non-textual results (binary parts, empty content) are skipped.
- [ ] **R1.6** A rewrite that would not save bytes is skipped.
- [ ] **R1.7** No-image/streaming requests behave identically otherwise;
      streaming requests are aged in the request body before forwarding (the
      body rewrite is independent of response streaming).

### R2 — Receipt format
- [ ] **R2.1** Receipt contains: byte size, sha256 hex, tool name (when
      derivable), "repeat the call" recovery instruction.
- [ ] **R2.2** Receipt contains head (1024 chars) and tail (1024 chars) of
      the original, with `--- beginning/omitted middle/end ---` markers.
- [ ] **R2.3** Head/tail splitting is UTF-8 surrogate-safe (never splits a
      multi-byte rune).
- [ ] **R2.4** Receipt is deterministic: identical input → identical receipt
      (testable).

### R3 — Retention (optional, default OFF) + in-memory dedup
- [ ] **R3.0** **Default = receipts only, no originals persisted** (matches
      codex-router's shipped behavior — `ageToolResults` is a pure in-memory
      rewrite with no storage path). File retention engages only when
      `retentionTTLDays > 0`.
- [ ] **R3.1** When retention is on, every aged original is written to
      `<data-dir>/retained-tool-results/` before the request is forwarded
      (write-then-forward; a retention write failure logs and proceeds —
      aging must never fail a turn).
- [ ] **R3.2** Store dir mode 0700; files mode 0600; atomic write via
      `.stage.<hash>` + rename.
- [ ] **R3.3** Caps: 512 files / 512 MiB; at cap, stop accepting (eligible
      results pass uncompacted) — never evict silently.
- [ ] **R3.4** TTL 7 days default; `0` = keep until purge; expiry runs on
      next write; min 1 day clamp.
- [ ] **R3.5** Purge is report-first; `?yes=1` deletes only files matching
      the store's own naming patterns.
- [ ] **R3.6** **In-memory hash-dedup (no database)**: a
      `map[string]struct{}` of sha256 digests (≤512 entries, ~tens of KiB)
      guarded by a `sync.Mutex` is checked before any disk I/O. A result
      whose hash is already known is never written or re-processed — the same
      large output replayed across turns costs exactly one disk write ever
      (when retention is on), not one per turn (verified by an integration
      test: 30 turns replaying the same result → 1 retention file). **No
      SQLite/H2/DB, Go stdlib only** — see the "why not a database" note in
      3.6.
- [ ] **R3.7** **Zero I/O when nothing qualifies**: text-only requests, small
      results (< minBytes), and already-aged receipts add no reads or writes
      to the retention store.
- [ ] **R3.8** Retention write failure (disk full / perm) logs and proceeds
      with the request **unaged and unchanged** — never fails the turn, never
      partially rewrites the body.

### R4 — Settings & semantics
- [ ] **R4.1** Default OFF. Absent config field = unset (default); stored
      `enabled:false` is authoritative forever; malformed = off.
- [ ] **R4.2** Config validated on load; out-of-range values clamped.
- [ ] **R4.3** Settings change applies without daemon restart (live config,
      like other settings PUTs).

### R5 — Observability
- [ ] **R5.1** `RequestRecord` carries `toolResultsAged` and
      `toolResultBytesSaved`; they appear in `requests.log` and SSE
      `request.done`.
- [ ] **R5.2** `GET /api/state` exposes the resolved settings + aggregate
      stats (aged count, bytes saved, retention dir size).
- [ ] **R5.3** The Statistics tab shows per-day aging aggregates.
- [ ] **R5.4** Retention originals are excluded from any export/support
      bundle.

### R6 — Tests
- [ ] **R6.1** Unit: actedAfter computation (assistant-after-tool proof),
      frontier protection, min-bytes floor, non-textual skip, no-savings
      skip, receipt format + determinism + surrogate safety.
- [ ] **R6.2** Unit: retention caps, TTL expiry, purge patterns, atomic
      write.
- [ ] **R6.3** Integration (httptest, proxy_test.go style): a multi-turn
      tool body is aged → upstream receives receipt; the SAME body unaged
      when disabled; `tool_call_id` preserved; failover retry reuses the aged
      body (single aging pass).
- [ ] **R6.4** Config round-trip (config_test.go style): absent → default,
      stored → verbatim, clamp.
- [ ] **R6.5** Widget tests: settings toggle + statistics aggregates.

### R7 — Measurement / benchmark tooling (optional but recommended)
- [ ] **R7.1** A `core/cmd/measure-aging` (or test-only helper) that replays
      a captured `requests.log`/bodies log through `AgeMessages` and reports
      bytes/tokens saved + reduction % — the exact analog of codex-router's
      `measure-tool-result-aging.mjs`.
- [ ] **R7.2** Aggregated savings surfaced in the app (Statistics).

---

## 5. File-by-file change plan

| File | Change |
|---|---|
| `core/internal/aging/aging.go` | **new** — `AgeMessages`, actedAfter, frontier, policy; **pure function, no I/O** |
| `core/internal/aging/receipt.go` | **new** — receipt format + sha256 + previews; pure function |
| `core/internal/aging/state.go` | **new** — in-memory `map[string]struct{}` seen-hashes + `sync.Mutex` (Go stdlib only); optional retention file write/caps/TTL/purge (same package, behind `retentionTTLDays > 0`) |
| `core/internal/aging/settings.go` | **new** — three-case settings read/write |
| `core/internal/aging/aging_test.go` | **new** — unit tests (R6) |
| `core/internal/config/config.go` | `Settings.ToolResultAging *ToolResultAgingSettings`; Normalize/Validate clamp |
| `core/internal/proxy/route.go` | `serveInference`: call `MaybeAge` after user checks, before `forwardWithRetry`; thread stats into `RequestRecord` |
| `core/internal/proxy/proxy.go` | `Options`: aging resolver wired; expose to admin |
| `core/internal/store/store.go` | `RequestRecord`: `ToolResultsAged`, `ToolResultBytesSaved`; `BuildStats` aggregates |
| `core/internal/admin/admin.go` | `/api/state` block; `POST /api/actions/aging/purge` (only when retention enabled) |
| `app/lib/core/models.dart` | aging settings + stats fields |
| `app/lib/features/settings/*` | toggle + advanced fields + purge action |
| `app/lib/features/statistics/*` | per-day aging aggregates |
| `BUGS.md` | note feature; reference this doc |

**Dependencies: none added.** All `core/internal/aging` uses only the Go
standard library (`crypto/sha256`, `encoding/json`, `os`,
`path/filepath`, `sync`). No JVM, no SQLite, no external packages — matching
codex-router's zero-database design.

---

## 6. Sequencing

1. **Phase A (policy + receipt)**: `aging.go` + `receipt.go` + unit tests.
   Pure function on the message array — no I/O, no config. (R1, R2, R6.1.)
2. **Phase B (hook)**: wire `MaybeAge` into `serveInference` (disabled by
   default → no-op). (R1.7.)
3. **Phase C (retention + settings)**: `retention.go` + `settings.go` +
   config block + validation. (R3, R4.)
4. **Phase D (observability)**: `RequestRecord` fields, `BuildStats`,
   admin `/api/state` + purge action. (R5.)
5. **Phase E (app + measurement)**: app settings/stats UI + benchmark tool.
   (R5.3, R7.)
6. **Phase F (hardening)**: full integration tests (R6.3-R6.5), docs.

Phases A-B are independently shippable and are the entire value; C-F layer
safety, control, and visibility on top.

---

## 7. Open questions (for the implementer/owner)

1. **Default ON or OFF?** codex-router ships OFF. Recommendation: **OFF** —
   it rewrites what the model sees and GoProxy is a billing tool, so opt-in
   with a visible savings meter is the honest shape. Confirm.
2. **Where the "acted on it" proof lives in chat.completions**: an OpenAI
   `assistant` message after a `tool` message is the direct analog of
   codex-router's model-acted proof. Edge: opencode sometimes sends the tool
   result in the *same* message batch as the assistant tool_calls (parallel
   tool loop). The backward-walk handles this: only a LATER assistant message
   proves action. Confirm this matches your real opencode traffic (can be
   verified from `captureBodies` logs once enabled).
3. **Frontier in chat.completions**: last 4 `tool` messages. In a parallel
   tool loop, a single assistant message may follow many tool messages —
   those are the frontier. Confirm 4 is right for your agent patterns.
4. **Retention store policy**: codex-router documents 512/512 MiB, 7-day TTL,
   report-first purge — **but its committed code never writes the store**
   (`ageToolResults` is a pure in-memory rewrite; `tool-result-retention.mjs`
   has only readers/purgers/expirers). **Resolved:** GoProxy matches the
   shipped behavior — **receipts only by default (zero disk writes)**, with
   file retention as an optional opt-in behind `retentionTTLDays > 0`, and an
   in-memory sha256 set (no database) for dedup. See 3.6.
6. **Hot-path I/O budget** (resolved in 3.6): no retention I/O for requests
   with no qualifying results; one write per *distinct* large result **only
   when file retention is enabled**; the existing `requests.log` append
   (~300 B/request) is unchanged. The aging pass itself is a pure in-memory
   body rewrite and adds no disk I/O to the request path.
5. **Estimate divisor**: 3.3 chars/token for code (codex-router's measured
   figure) vs 4.0 (the "standard"). The savings display should state which;
   the *actual* billing truth is the upstream `usage` percent, and aging is a
   heuristic optimizer. Confirm the display wording.
