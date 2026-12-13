# GoProxy — opencodex Parity Requirements (Core + Monitoring)

Status: requirements draft, 2026-10-02.
Source of truth for the "other side": `lidge-jun/opencodex` main @ `ef0297f8` (fetched 2026-10-02),
snapshot under `$COMMANDCODE_SCRATCHPAD/ocx/` during the analysis session.
Scope: Go core (`core/`), embedded web UI (`core/internal/web/`), admin API, optional tray.
Note: this checkout is the **web-only + optional tray** build (commit `2cc4c3a`); there is no
`app/` Flutter directory. UI requirements therefore target the embedded web dashboard. If a
Flutter app exists elsewhere (other repo/branch), mirror Section 7 there.

Legend: **MUST** = required for parity · **SHOULD** = parity unless a recorded decision rejects it
· **MAY** = optional/strategic · **P0/P1/P2** = suggested phase.
Status: **MISSING** (not implemented) · **PARTIAL** (some behavior exists) · **PRESENT-DIFF**
(implemented but semantics differ from opencodex).

Evidence conventions: `ocx:` = opencodex source path/line in the snapshot; `GP:` = go-proxy file.
opencodex discussion references are PR/issue numbers.

## 0. Implementation progress

Updated 2026-10-02. Batch 1 landed in `core/` (all `go test ./internal/...` green):

| Req | Status | What landed |
|---|---|---|
| R-CC-1 | DONE | Tool-result images flatten to one text output with `[image]` markers and ride a buffered user carrier after the turn's tool results (`convert.go`: `toolResultText`, `toolResultImageParts`, `convertMessages`). |
| R-CC-2 | DONE | The chat sanitizer now synthesizes explicit `error-text` tool results for unanswered declared calls and carries orphan tool outcomes as user messages instead of dropping either (`route.go`: `synthesizedToolResult`, `sanitizeChatMessages`). |
| R-CC-5 | DONE | Over-limit (>64 char) tool names are aliased deterministically (`prefix_sha256`) across declarations, history calls and results; the wire→client restore map is attached to the built request and applied by `CommandStreamConverter` (`convert.go`, `command.go`). |
| R-CC-6 | DONE | Assistant `reasoning_content` is emitted as a `reasoning` wire part (`convertAssistantParts` in `convert.go`). |
| R-CC-7 | DONE (partial) | `x-taste-learning: false` and `x-co-flag: false` added to `NewGenerateRequest`. `x-project-slug` intentionally skipped: the proxy has no workspace cwd (see open question 1). |
| R-CC-10 | VERIFIED | Legacy short ids (`deepseek-v4-flash`, `kimi-k3`, `glm-5.3`, `glm-5.2`) resolve through `MapModelToSlug`; pinned by test. |
| R-CC-11 (new) | DONE | Responses-protocol models (luna / grok / muse) routed to a Command Code account are now translated per account (`translateCCResponsesBody`, live + mirror paths) and the NDJSON reply is converted back to the responses shape — previously the gateway envelope was built from a responses body with no `messages`, sending an empty history. |
| R-ZEN-1 | DONE | `x-opencode-session` prefers client conversation identity (`x-codex-parent-thread-id` + `thread-id`/`x-thread-id`/`x-session-id`), falls back to the content-derived hash; domain-separated (`goproxy/opencode-go/session/v2`) and stable across turns/retries (`route.go`: `openCodeSessionIDFor`). |
| R-REL-3 | DONE | Gateway `finishReason:"error"` surfaces as an error event with usage retained; `pause_turn` is unfinished; `finish-step` is an accepted terminal (`convert.go`: `emitEvent`). |
| R-REL-2 | PARTIAL | `upstream.Error` gains a `Cause` (`rate_limit` \| `quota_exhausted`), classified in `ParseError`/`ParseCommandError`; not yet wired into cooldown policy, metrics or records (R-MON-3/4). |
| R-MON-11 (new) | DONE | Canonical token/cache accounting (opencodex algorithm): `Input` is the full prompt side including cache; `Cached`/`CacheWrite` are subsets; `Total` = Input+Output (never re-adds cache); usage carries `Reported`; cache telemetry provenance `observed`/`synthesized`/`unknown`; hit rate averaged over observed rows only (null otherwise); cost prices fresh/cache buckets separately (no double charge); stats + Prometheus expose the cache decomposition and provenance counters (`store.Tokens`, `proxy/usage.go`, `store/stats.go`, `proxy/cost.go`, `admin/metrics.go`). |
| R-UI-6 (new) | DONE | KPI cards all open detail dialogs (requests log, token accounting, cache efficiency + telemetry coverage, latency); model detail holds every configuration property with copy buttons (both provider-scoped ids, base URL, API key, opencode snippet, OpenAI-compatible curl snippet); Models table column renamed to Routing. |
| R-API-1 (new) | DONE | `GET /v1/models` serves the merged catalog — upstream OpenCode entries plus every Command Code GOAT model under the deterministic `commandcode/<slug>` id with name/vision/context/output/pricing facts — so OpenAI-compatible agents can auto-discover and configure. |
| R-API-3 (new) | DONE | Provider-scoped base URLs: `/opencode-go/v1/*` and `/commandcode/v1/*` serve their own model list (bare ids) and the three inference paths with routing pinned by the path; no-`/v1` aliases included; per-model `context_length`/`max_output_tokens`/`vision`/`pricing` exposed on every list; skill doc teaches both surfaces. |
| R-API-2 (new) | DONE | Agent skills API on the proxy port: `GET /skills` (machine-readable index), `GET /skill.md` (generated Agent Skill: discovery, auth, model-id rules, endpoint map, error semantics, config recipes), `GET /llms.txt`; plus per-model context/output/vision facts surfaced in `/api/state` and the model detail tabs. |
| — | DONE | Fixed the `TestE2EDualProviderFullJourney` cooldown race: the test now observes the `MarkCooldown` notification instead of racing the 1s poller's healthy-poll retirement. |

Next batch (unchanged): R-REL-1 same-key 429 wait, R-MON-3/4 failure vocabulary + metrics,
R-CC-3 MiMo filter, R-CC-4 effort ladders, R-Q-2/Q-7 quota failure codes, R-ZEN-3 verification.

---

## 1. Gap matrix (summary)

| # | Area | opencodex behavior | go-proxy today | Status | Phase |
|---|---|---|---|---|---|
| 1 | CC: tool-result images | Buffered user image carriers + `[image]` text marker; keeps result adjacency (`command-code.ts:121-151`) | Tool-result parts keep only `text`; image parts silently dropped (`convert.go:convertToolResultParts`) | DONE | P0 |
| 2 | CC: tool pairing | Synthesizes `error-text` result for every unanswered declared call; orphan results become user carriers (`command-code.ts:78-167`, #1411) | Sanitizer **drops** uncovered calls and orphan tool outputs (`route.go:2699-2806`) | DONE | P0 |
| 3 | CC: MiMo markup | `<tool_call>` text echo buffered + restored only for `xiaomi/mimo-*` on clean finish (`command-code-tool-text.ts`, #5611) | No filter; markup leaks as content | MISSING | P1 |
| 4 | CC: reasoning effort | Per-model ladders + wire maps + live profile refresh + 400/422 repair retry (`command-code-efforts.ts`, adapter `supportedCommandCodeEffort`) | Blind `reasoning_effort` passthrough (`convert.go:242-243`) | MISSING | P1 |
| 5 | CC: tool-name bound | Global 64-char bound with sha256 aliases + restore maps (`types/tools.ts`, #4679/#4715/#4774) | No length handling; strict gateways 400 on >64-char names | DONE | P0 |
| 6 | CC: reasoning wire part | Assistant `thinking` → `{type:"reasoning",text}` (`command-code.ts:111`) | Assistant reasoning/thinking discarded | DONE | P1 |
| 7 | CC: headers | `x-taste-learning:false`, `x-co-flag:false`, `x-project-slug`; configurable version (`command-code.ts:633-643`) | Missing those headers; version hard-coded `1.14.1` | DONE* | P0 |
| 8 | CC: project context | Opt-in `projectContext:"on"` fills `memory`/`taste`/`skills` with bounded local reads (#6190) | Always null (`convert.go` gatewayBody) | MISSING | P2 |
| 9 | CC: Provider API mode | Key preset at `/provider/v1` (OpenAI Chat), `claude-*`→Anthropic pin, seed fallback, `apiKeyValidation:"unknown"` (#923/#5611) | Only `/alpha/generate`; `/provider/v1/models` used for entitlement probe | PARTIAL | P2 |
| 10 | CC: OAuth login | Browser flow + local `~/.commandcode/auth.json` import + paste fallback (`oauth/command-code.ts`) | External keys only (`cmd login` / env) | MISSING | P2 |
| 11 | ZEN: session identity | Client lane precedence (parent/thread/session) + per-request UUID fallback; wire-scoped hash (`opencode-go-transport.ts:16-25`, `request-log-conversation.ts:224-253`) | Content-derived hash `goproxy-<32hex>` (`route.go:1026-1067`) | DONE | P0 |
| 12 | ZEN: additional_tools | Promotes current-turn `additional_tools` input items into `tools`; drops replayed wrappers (`opencode-go-additional-tools.ts`) | Not handled | MISSING | P1 |
| 13 | ZEN: EOF tolerance | Accepts clean EOF after complete function call without `finish_reason`/`[DONE]` (#2260) | Unknown/untested | PARTIAL | P0 |
| 14 | ZEN: stateless responses | Never pairs `previous_response_id` with encrypted reasoning (#3838) | Unknown/untested | PARTIAL | P1 |
| 15 | ZEN: terminal repair | Muse Spark contributor: 5 s grace before terminal synthesis | None | MISSING | P1 |
| 16 | ZEN: wire defaults | Exact-model map: luna/grok 4.6/4.7/muse contributors→Responses; MiniMax/Qwen Plus/Max→Anthropic Messages | Single generic per-path routing | MISSING | P1 |
| 17 | ZEN: reasoning knobs | Thinking toggle (mimo/glm), thinking budget (qwen), DeepSeek/Kimi maps, defaults (`entries-core.ts:887-946`, `model-seeds.ts`) | None; passes client effort through | MISSING | P1 |
| 18 | ZEN: capability tables | context windows, modalities, noVision sidecar, temp/top_p/penalty locks, autoToolChoiceOnly, reasoning replay, noJsonSchema downgrade | Docs-scraped prices/models only | MISSING | P1 |
| 19 | ZEN: discovery drift | Live `/v1/models` existence + exact-id facts; append official rows when discovery omits them (`zen-131`) | `/v1/models` used for free models; no metadata append | PARTIAL | P2 |
| 20 | ZEN: 429 enrichment | ~15–20 RPM hint, synthetic 15 s Retry-After, free-tier `MissingSessionID` enrichment (zen/free rows only) | Not present | MISSING | P1 |
| 21 | REL: 429 same-key wait | Key-auth canonical endpoints: 6 sends / 10 s / 60 s cap, `Retry-After` honored; explicit config wins; OAuth never replayed (#5180/#6066) | Failover/cooldown only; no same-key replay policy | MISSING | P0 |
| 22 | REL: failure vocabulary | Closed `failureStage`/`failureCause` vocab shared by log, metrics, UI (`request-failure-model.ts`) | Ad-hoc `Error` string on records | PARTIAL | P0 |
| 23 | REL: attempt accounting | `logicalRequestId` + per-attempt `sendCount`/`recoveryKinds`/`recoveryWithheld`/`spend` (`log.ts:134-227,299-408`) | One row per request; retries not recorded | MISSING | P1 |
| 24 | QUOTA: unified shape | `ProviderQuota` windows + `customWindows` + `creditsUsd` + scope/`QUOTA_FAILURE_CODES` (`quota-types.ts`) | Per-provider ad-hoc windows; codes absent | PARTIAL | P1 |
| 25 | QUOTA: disk cache | `provider-account-quota-cache.json`, 6 h max age, debounced atomic write, percent+reset only (`account-quota-disk.ts`) | Account quotas persist in `state.json` (no age policy, all fields) | PRESENT-DIFF | P1 |
| 26 | QUOTA: routing evidence | Separate 30-min `available/exhausted/unknown` projection (`quota-types.ts:11-16`) | Router reads live quota directly; no staleness bound | PRESENT-DIFF | P1 |
| 27 | QUOTA: CC specifics | orgId scoping, `since=currentPeriodStart`, purchased-credit rollover, epoch-zero sentinels (`vendor-probes-key.ts:1086-1165`, #1871) | orgId/period scoping absent; period-end mapping present | PARTIAL | P1 |
| 28 | QUOTA: reset/low-quota events | Reset observer + bounded low-quota event ring (`low-quota-events.ts`) | Notifications exist (switch/limited); no event ring | PARTIAL | P2 |
| 29 | MON: durable ledger | Append-only `usage.jsonl` (caps: 500k entries / 64 MB reads) (`log.ts:1111-1160,1442-1460`) | `requests.log` 5 MB ring + 30 d retention | PRESENT-DIFF | P1 |
| 30 | MON: filters | provider/model/account/conversation/status/protocolMode/tail/offset/limit (`request-log-filter.ts`) | `?n=` tail only | MISSING | P1 |
| 31 | MON: metrics | protocol×result counts, physical sends, recovery classes, failure causes, duration+TTFT histograms (`request-metrics.ts`) | model/provider/status, tokens, errors, latency histogram | PARTIAL | P0 |
| 32 | MON: usage aggregation | range/surface/provider/model/account/day + priced/unpriced/unmetered (`summary.ts`, `usage-report.ts`) | `stats` + timeseries per user/model; no per-day/account, no priced split | PARTIAL | P1 |
| 33 | MON: UI Usage page | cards, heatmap/day bars, provider/model tables, filters (`gui-Usage.tsx`) | Web UI exists; verify coverage vs Section 7 | PARTIAL | P1 |
| 34 | MON: conversation id | Best-effort chat/session grouping (#330) | Absent | MISSING | P2 |
| 35 | MON: redaction | Bounded error strings, closed vocab, no prompts in ledger | M4 redaction exists (opt-in); requests log content-free | PARTIAL | P1 |

---

## 2. Command Code core requirements

### R-CC-1 — Tool-result images MUST survive into the forwarded body (P0)
- **Why:** opencodex found the same 502/failure class twice (#1383/#1411); images returned inside
  tool results cannot live in the text-only `tool-result.output`, so they ride a follow-up **user**
  message; text gets an `[image]` marker per image part in content order.
- **Evidence:** `ocx:src/adapters/command-code.ts:121-151`; commits `aca275265`, `fc1c729ec1`.
- **Current:** `GP:convert.go` `convertToolResultParts` reads only `text`; image parts are dropped.
- **Implement:** in `convertToolResultParts`/`convertMessages` emit the text output as today, collect
  image parts, and append a buffered user carrier **only after all results of the declaring
  assistant turn are emitted** (adjacency invariant). Reuse the existing `gatewayPart{Type:"image"}`
  encoding and `mediaTypeForImage`.
- **Acceptance:** unit test: tool result with image part → forwarded body contains `tool-result`
  (text) followed by a `user` message whose content contains the `image` part; no image bytes lost;
  no user message inserted between an assistant tool-call and its results.

### R-CC-2 — Tool-result pairing invariant MUST synthesize, not drop (P0)
- **Why:** the gateway rejects unpaired assistant calls with `Tool result is missing for tool call
  <id>` (502, #1383). opencodex keeps the outcome visible: an unmatched declared call gets an
  explicit `error-text` result; a result with no declared call degrades to a user carrier.
- **Evidence:** `ocx:command-code.ts:64-167`; go-proxy sanitizer `GP:route.go:2683-2806` (drops).
- **Implement:** replace drop-semantics on the Command Code forward path with the opencodex pairing
  builder (or add it in `convertMessages`): track pending calls per assistant turn; on turn close
  synthesize `{type:"tool-result", toolCallId, toolName, output:{type:"error-text", value:"[goproxy] no tool result was recorded for this tool call; execution status unknown."}}`;
  orphan results → `user` message `[tool result without adjacent tool call: <name> (<id>)]\n<text>`
  (images included).
- **Acceptance:** golden tests for (a) unanswered call, (b) orphan result, (c) parallel calls with
  partial results, (d) interrupted turn; none of the cases may produce a standalone `tool` message
  or leave an unpaired call.

### R-CC-3 — MiMo text-form tool calls MUST be filtered/restored (P1)
- **Why:** `xiaomi/mimo-*` on `/alpha/generate` echoes `<tool_call>` markup as text; users see raw
  markup or the call is lost (#5611). opencodex buffers up to 64 KiB, suppresses exact native-call
  duplicates, and restores only complete, schema-valid calls for declared tools on a clean finish.
- **Evidence:** `ocx:src/adapters/command-code-tool-text.ts`, `command-code-restored-schema.ts`.
- **Implement:** port the filter as `core/internal/upstream/mimo_tool_text.go`, activated only when
  the mapped model matches `^xiaomi/mimo-`; release buffered text on error/truncation/unfinished
  streams; never restore a call whose name is not declared.
- **Acceptance:** fixture tests: duplicated markup suppressed; declared-tool markup restored as a
  native tool call when the whole block parses; malformed/partial markup released as text;
  non-MiMo models untouched.

### R-CC-4 — Reasoning-effort ladders and repair for Command Code (P1)
- **Why:** the gateway accepts per-model effort sets; shipping a ladder narrower than the API
  rejects valid configs, shipping one wider causes 400s (#5096/#5017). opencodex validates the
  requested effort against a per-model table, aliases `xhigh`/`ultra`→`max` only where documented,
  and on a 400/422 effort rejection refreshes the model's profile and retries once **without** the
  effort.
- **Evidence:** `ocx:src/providers/command-code-efforts.ts`; adapter `supportedCommandCodeEffort` +
  `fetchResponse` repair; #5096, #5952.
- **Implement:** new `core/internal/upstream/command_efforts.go` holding the ladder table (port from
  snapshot; keys are the exact gateway slugs, case-sensitive) plus:
  - requested effort absent/`none` → omit;
  - unsupported → omit (do not send) and record a `reasoningLog`-equivalent in the request log;
  - 400/422 whose body matches `reasoning[_ -]?effort|unsupported effort|invalid effort` → retry
    once without `reasoning_effort` (only if the retry budget allows).
- **Acceptance:** table-driven tests per model; repair test with a 422 fixture; no repair loop
  beyond one retry.

### R-CC-5 — Global 64-char tool-name bound with reversible aliases (P0)
- **Why:** chat-completions function names are capped at 64 chars; Codex Desktop MCP names
  (`mcp__codex_apps__…`, 67 chars) 400 the whole request at strict gateways (#4679). opencodex
  bounds names at the name-producing function and keeps restore maps so history, tool_choice and
  the undeclared-tool guard all agree.
- **Evidence:** `ocx:src/types/tools.ts` (#4715 landed via #4774 at `6151ff42bd`); design notes in
  `ocx:cc_issue_4715_comments.txt`.
- **Implement:** in the proxy/sanitizer layer (wherever request tool declarations are produced for
  Command Code): if the flattened wire name length > 64, emit `longest-safe-prefix + "_" +
  sha256(nativeIdentity)[:12]`; reserve claimed names once per parsed request to avoid passthrough
  collisions; restore on echo (history replay, tool_choice resolution, undeclared-name guard).
  Cap the alias registry (opencodex uses 8192) and make aliases deterministic across restarts.
- **Acceptance:** names ≤64 byte-identical; >64 deterministic across processes; round-trip
  restores `{namespace, name}`; two orders of declaration produce the same map; collision test with
  an existing 64-char passthrough name.

### R-CC-6 — Assistant thinking MUST be emitted as `reasoning` wire parts (P1)
- **Why:** the `/alpha/generate` ModelMessage schema has a `reasoning` part; dropping thinking
  breaks DeepSeek-style replay expectations and loses the distinction between text and thought.
- **Evidence:** `ocx:command-code.ts:111`.
- **Implement:** extend `openAIMessage` parsing to carry `reasoning_content` (chat) and
  `reasoning`/`thinking` parts (responses→chat translation output), and emit
  `gatewayPart{Type:"reasoning", Text: …}` in `convertAssistantParts`.
- **Acceptance:** assistant message with reasoning round-trips into a `reasoning` part; plain text
  unchanged.

### R-CC-7 — Header parity and configurability (P0)
- **Implement:**
  - add `x-taste-learning: false` and `x-co-flag: false` (`NewGenerateRequest`, `GP:command.go:534`),
  - add `x-project-slug` derived from the workspace cwd (bounded slug: lowercase, non-alphanumerics
    → `-`, max 64 chars, fallback `workspace`) — skip when unknown,
  - make `x-command-code-version` a config value with the current `1.14.1` as default, and record
    the exact `x-cli-environment` string being sent (`prod`); opencodex sends `production` — treat
    the difference as a documented decision, do not change blindly.
- **Acceptance:** header unit test; a request-log/debug surface shows the version/environment used.

### R-CC-8 — Opt-in project context envelope (MAY, P2)
- **Why:** #6190 adds `projectContext:"on"` which fills `memory`/`taste`/`skills` from local files
  (`AGENTS.md`, `.commandcode/taste/taste.md`, skills under `.commandcode/skills`,
  `.agents/skills`, `.pi/skills`) with bounded reads, a wall-clock deadline, a scan budget, and a
  cwd-keyed cache (128 entries / 30 s TTL). Default off.
- **Implement:** only if users want CLI-equivalent context; new `core/internal/upstream/command_context.go`
  with the same bounds; never read files outside cwd; never log contents.
- **Acceptance:** off → fields remain `null`; on → content loaded with caps; cache identity/prune
  tests.

### R-CC-9 — Provider API (key) mode (MAY, P2)
- **Why:** opencodex exposes a second Command Code preset using the documented Provider API
  (`https://api.commandcode.ai/provider/v1`, OpenAI-compatible chat, public `/models` discovery,
  `apiKeyValidation:"unknown"`, seed fallback `deepseek/deepseek-v4-flash`, `promptCacheKey:true`).
  `claude-*` model ids are pinned to Anthropic Messages **only** at the canonical endpoint.
- **Implement:** optional alternate base URL/route for accounts that hold a Provider plan key.
  Note go-proxy already probes `/provider/v1/models` for plan entitlement (`GP:command_plan.go`) —
  reuse it to advertise availability instead of failing at generation time.
- **Acceptance:** key entitlement probe decides route; non-entitled keys stay on `/alpha/generate`;
  `claude-*` pin applies only to the canonical host.

### R-CC-10 — Legacy model aliases (P0, verify)
- **Why:** opencodex keeps compatibility aliases for short ids emitted by early integrations
  (`deepseek-v4-flash` → `deepseek/deepseek-v4-flash`, `kimi-k3` → `moonshotai/Kimi-K3`,
  `glm-5.3` → `zai-org/GLM-5.3`, `glm-5.2` → `zai-org/GLM-5.2`).
- **Current:** `MapModelToSlug` normalizes names; verify these exact legacy forms map correctly and
  are applied **before** effort lookup.
- **Acceptance:** table test with the four aliases; effort lookup keyed on the canonical id.

---

## 3. OpenCode Go ("opencode go") requirements

Current go-proxy already: injects `x-opencode-session`/`x-opencode-project`/`x-opencode-client`/
`x-opencode-request` with `User-Agent: opencode/1.18.29` (`GP:route.go:1005-1067`), polls
`GET /v1/usage`, scrapes docs for models/prices. The requirements below are the deltas.

### R-ZEN-1 — Session identity policy (P0)
- opencodex derives `x-opencode-session` from the conversation lane (Codex parent thread →
  `thread-id`/session id), falling back to a **per-request UUID retained across request rebuilds and
  retries**, hashed together with the final wire protocol (`sha256("opencodex/opencode-go/session/v2\0"+wire+"\0"+lane)`).
- go-proxy derives from `model|first message`. Both are stable, but the content hash collides for
  distinct conversations that share a first message and does not honor client-supplied lanes.
- **Implement:** prefer client-supplied conversation identity (`x-codex-parent-thread-id` +
  `thread-id`/session headers), else keep the content hash; ensure the value is computed **once per
  logical request** and reused by every retry/rebuilt request (retries must not mint new ids).
- **Acceptance:** same conversation across turns → same header; retry leg → same header; two
  conversations with identical first message → distinct headers.

### R-ZEN-2 — `additional_tools` promotion on Responses (P1)
- Exact-URL gate (`https://opencode.ai/zen/go/v1/responses`, no query/fragment/credentials); remove
  every `additional_tools` input wrapper; promote declarations into top-level `tools` only for
  items at/after the current-turn start (replayed wrappers are history, never authority); bail on a
  malformed top-level `tools` value (`ocx:opencode-go-additional-tools.ts`).
- **Acceptance:** current-turn wrapper promoted; replayed wrapper removed without promotion;
  lookalike URL untouched.

### R-ZEN-3 — Chat EOF tolerance (P0)
- Accept a stream that closes after a fully assembled function call with **no** `finish_reason` and
  no `[DONE]`; still reject incomplete `arguments` JSON (issue #2260).
- **Current:** unknown; verify and cover with a fixture.
- **Acceptance:** fixture stream terminated early after a complete call → success with tool call;
  truncated arguments → error.

### R-ZEN-4 — Stateless Responses (P1)
- Never send `previous_response_id` together with encrypted reasoning (`reasoning.encrypted_content`,
  #3838); use explicit replay history.
- **Acceptance:** request builder strips one of the pair per policy and is covered by a unit test.

### R-ZEN-5 — Terminal repair for Muse Spark contributors (P1)
- For `muse-spark-1.2-contributor` / `muse-spark-1.3-contributor`: wait a 5 s `graceMs` before
  synthesizing a terminal event when the stream goes silent and closes without a protocol terminal
  (`ocx:entries-core.ts:810-814`).
- **Acceptance:** silent-close fixture yields a terminal `done` after grace, not a hang/500.

### R-ZEN-6 — Exact-model wire defaults (P1)
- `gpt-5.6-luna`, `grok-4.6`, `grok-4.7`, `muse-spark-1.3-contributor`,
  `muse-spark-1.2-contributor` → OpenAI **Responses**.
- MiniMax M2.5/M2.7/M3 and Qwen3.6/3.7 Plus/Max → **Anthropic Messages** on
  `https://opencode.ai/zen/go` (per the Go product contract in `ocx:zen-131-*`).
- Explicit operator `modelAdapters`/routing overrides stay authoritative.
- **Acceptance:** routing table test per model; override precedence test.

### R-ZEN-7 — Reasoning knobs: toggle / budget / native effort (P1)
- Advertise the full picker ladder and translate per model:
  - **toggle** (`thinking: {type: enabled|disabled}`): `mimo-v2.5`, `mimo-v2.5-pro`, `glm-5`,
    `glm-5.1`, `mimo-v2.6-pro`, `mimo-v2.6-flash`; map `none/minimal/low → disabled`,
    `medium+ → enabled`;
  - **budget** (`thinking_budget`): `qwen3.5-plus`, `qwen3.6-plus`, `qwen3.7-max`, `qwen3.7-plus`;
  - **native effort maps**: DeepSeek (`medium/xhigh→high`, `max→max`), Kimi K3
    (`medium/high/xhigh→high|max`, `none` preserved), GLM 5.2/5.3 and Qwen3.8-Max identity.
- Ladders: `entries-core.ts:887-901`; defaults `grok-4.6/4.7 → high`, `kimi-k3 → max`;
  `kimi-k2.7-code[-highspeed]` have **no** ladder.
- **Acceptance:** per-model translation test; defaults applied when the client omits effort; no
  ladder/no knob for excluded models.

### R-ZEN-8 — Capability and restriction tables (P1)
Port the exact tables (source: `ocx:entries-core.ts:807-959`, `model-seeds.ts`):
- `modelContextWindows`: kimi-k3 262 144; deepseek-v4.1-flash, deepseek-v4-flash-vision-exp,
  muse-spark contributors 1 048 576.
- `modelInputModalities`: kimi-k3, glm-5.3-flash, deepseek-v4.1-flash, vision-exp, muse
  contributors → text+image.
- `noVisionModels`: glm-5.3/5.2/5/5.1, deepseek-v4-flash, mimo-v2-pro/2.5-pro/2.6-pro/2.6-flash,
  minimax-m2.5/2.7, qwen3.7-max → vision sidecar; `noTemperatureModels`/`noTopPModels`/
  `noPenaltyModels`: kimi-k3, kimi-k2.7-code[-highspeed]; `autoToolChoiceOnlyModels`: same two ids;
  `preserveReasoningContentModels`: glm-5.3[-flash], glm-5.2, kimi-k3, kimi-k2.7-code[-highspeed],
  deepseek-v4.1-flash, deepseek-v4-flash; `noJsonSchemaModels`: the two DeepSeek ids → downgrade
  `response_format: json_schema` to `json_object` (never drop the field).
- **Acceptance:** parity table test mirroring the ids above; a DeepSeek route with json_schema is
  downgraded, not rejected.

### R-ZEN-9 — Discovery + metadata drift (P2)
- `/v1/models` is existence-only; capability facts come from exact-id tables. When discovery omits
  an id that official metadata covers, **append** the row instead of dropping it
  (`ocx:zen-131-*`; guards: "high-risk models use official metadata", "sync appends rows missing
  from /v1/models"). A live id with no fact row intentionally has no ladder/replay/context/window.
- **Acceptance:** fixture discovery missing a known id → catalog still contains it with declared
  facts; unknown live id passes through with defaults.

### R-ZEN-10 — Zen rate-limit and refusal enrichment (P1)
- For `opencode-zen`/`opencode-free` destinations only: on 429 `rate limit` without usable
  `Retry-After`, add guidance "Try again in 15s." (synthetic 15 s) and a "~15–20 requests per
  minute" pace hint; do not apply to `opencode-go`.
- Console Go upload refusal: on 400 with the exact two `Invalid upload request` envelopes at the
  canonical destination, treat as transient and re-send once (`ocx:opencode-zen-rate-limit.ts:193-235`).
- Free-tier `MissingSessionID`: enrich the message; **do not** fabricate an OpenCode session
  header to bypass admission (see R-ZEN-11).
- **Acceptance:** 429 without Retry-After yields the synthetic hint; Go rows unaffected; refusal
  matcher unit tests (whole-message equality).

### R-ZEN-11 — Keyless/free-tier policy (decision required)
- opencodex refuses to mint an OpenCode client identity for keyless admission (`zen-260928-020`:
  an HTTP 200 obtained that way is a bypassed admission check, not permission).
- go-proxy sets `User-Agent: opencode/…` and session headers for its **keyed** Go traffic to clear
  WAF/admission. Record a decision: keyless Zen free-model use should either be officially
  allowed/configured by the user, or refused with the enrichment message.
- **Acceptance:** documented decision + behavior test for the chosen policy.

---

## 4. Reliability & retry requirements

### R-REL-1 — Same-key 429 wait policy (P0)
- Key-auth provider at its canonical endpoint, no explicit `retryOn429`: wait and replay on the
  same key — 6 sends, 10 s base interval, 60 s cap, `Retry-After` honored (`#5180` → `#6066`).
  Explicit `retryOn429` (including `enabled:false`) overrides; **OAuth/subscription rows are never
  replayed**; never replay after stream bytes/committed effects.
- **Current:** go-proxy classifies 429 → cooldown/failover; single-account setups can exhaust
  retries on long turns.
- **Implement:** in the retry state machine: per-provider policy table, same-key wait with jittered
  interval, honor `Retry-After` (seconds and HTTP-date), respect the request-wide send budget, and
  re-check cancellation after wake.
- **Acceptance:** missing/malformed `Retry-After`; cancellation during wait; replay count cap;
  OAuth row not replayed; explicit disable respected.

### R-REL-2 — Rate-limit vs quota-exhausted must be separate causes (P0)
- opencodex split `rate-limit` and `quota-exhausted` with different resend decisions and metric
  labels (`#5266`); collapsing them made spikes unactionable.
- **Implement:** in `upstream.Error` add a cause classification; wire it into logs, metrics, UI.
- **Acceptance:** a 429 without credit language → `rate-limit`; `insufficient credits`/exhausted
  window → `quota-exhausted`; different cooldown/resend behavior asserted.

### R-REL-3 — Terminal-error semantics (P0)
- `finishReason:"error"` is a failure, not a stop; keep usage on failed turns; classify
  `missing_tool_result` distinctly; treat `pause_turn` as unfinished; recognize truncation
  independent of stop-reason vocabulary (`ocx:command-code.ts:728-775`).
- **Acceptance:** stream fixtures assert error surfaces with usage retained and distinct codes.

### R-REL-4 — Affinity/cache moves are events (P1)
- A pool-account move discards the warmed prompt cache; opencodex records `affinity` +
  `affinityReason` on the log row (#4546). go-proxy already logs account switches implicitly via
  `accountId`; add explicit move reason (failover/cooldown/pin/manual) and conversation state scrub.
- **Acceptance:** failover row carries `moveReason`; UI shows it.

---

## 5. Quota requirements

### R-Q-1 — One unified quota shape (P1)
Adopt (or map to) the opencodex shape so every provider/window renders identically:
`ProviderQuota { fiveHourPercent, fiveHourResetAt, weeklyPercent, weeklyResetAt, monthlyPercent,
monthlyResetAt, customWindows[{label,percent,resetAt,scope?}], creditsUsd{used,limit,remaining,percent,expiresAt?,unlimited?}, updatedAt }`
(`ocx:quota-types.ts`). go-proxy's `quota.Window` can stay internal; the admin/UI payload gains the
unified view (custom windows for non-3-window providers).

### R-Q-2 — Probe failure classification (P0)
- Closed failure codes: `account_unavailable, access_denied, rate_limited, upstream_error,
  redirect_blocked, destination_blocked, dns_failed, timeout, transport_error, response_unusable`.
- Terminal (4xx ≠ 408/429) **deletes** the last-good row; transient (5xx/network/timeout/429/
  unparseable) preserves it. Never surface upstream text, URLs or credentials.
- **Current:** `ParseCommandError` handles CC; OpenCode usage errors are not classified this way.
- **Acceptance:** table tests per status; last-good preservation test.

### R-Q-3 — Quota disk cache (P1)
- Dedicated `provider-account-quota-cache.json`: `{version:1, rows: {provider\0accountId: quota}}`,
  6 h max age, debounced (250 ms) atomic writes, percentages + reset timestamps only — never keys,
  emails or labels (`ocx:account-quota-disk.ts`).
- **Current:** quota lives in `state.json`; no age-based invalidation and it persists full account
  records.
- **Acceptance:** restart with stale file → row dropped; file contains no secret material.

### R-Q-4 — Routing evidence separate from display (P1)
- Routing reads a projection `{state: unknown|available|exhausted, updatedAt, validUntil}` with a
  30-minute max age (`PROVIDER_QUOTA_MAX_AGE_MS`); display uses the 5-minute cache. Stale evidence
  must not gate routing.
- **Acceptance:** quota older than 30 min → router treats as unknown; display still shows it.

### R-Q-5 — Reset observation + low-quota events (P2)
- Observe window resets (percent drop / resetAt advance) and emit bounded low-quota events
  (`window: short|weekly`, ring capacity 100) for notifications/UI (`ocx:low-quota-events.ts`).
- **Acceptance:** event emitted on threshold crossing and on reset; ring bounded.

### R-Q-6 — Command Code quota specifics (P1)
- Add `?orgId=` from `/alpha/whoami`, scope `/alpha/usage/summary` with `since=currentPeriodStart`
  (never lifetime spend), omit the USD credit block when the period start is absent, suppress
  `expiresAt` when purchased (non-expiring) credits are present, and ignore/reject epoch-zero /
  signed-sentinel resets (`ocx:vendor-probes-key.ts:1086-1165`; #1871).
- **Acceptance:** fixtures for missing period start; purchased>0; reset sentinel = 0.

### R-Q-7 — OpenCode quota specifics (P0)
- `GET https://opencode.ai/zen/go/v1/usage` (Bearer) → `usage.{rolling,weekly,monthly}.{percent,
  resetsAt}` mapped rolling→5h, weekly→weekly, monthly→monthly; percent clamp 0–100; reset accepts
  s/ms epoch and ISO; canonical-host guard before sending a key; terminal vs transient per R-Q-2.
- **Current:** present; add canonical-host guard + classification + disk cache.
- **Acceptance:** fixtures for malformed/numeric reset; lookalike host → no request.

---

## 6. Monitoring / observability requirements

### R-MON-1 — Per-attempt request records (P1)
Extend the request log so one logical request carries its physical attempts, each with:
`ordinal, provider, model, adapter, status, durationMs, firstOutputMs, sendCount,
recoveryKinds[], recoveryWithheld[], usageStatus, accountLogLabel, requestedEffort,
effectiveEffort, reasoningWireField/Value, failureStage, failureCause, streamAborted,
locallyAnswered` (`ocx:log.ts:134-209`).
- **Implement:** `RequestAttempt` array on `store.RequestRecord`; the proxy records one attempt per
  upstream send (including failover legs); admin API/UI renders them.
- **Acceptance:** a failover request shows 2 attempts with distinct account labels and recovery
  kinds; metrics derive sends from attempts.

### R-MON-2 — Logical request identity + spend decomposition (P1)
- Mint `logicalRequestId` at ingress (validated `[A-Za-z0-9_.:-]{1,64}`); a retry leg, repair and
  mirror share it. Persist `spend {sends, settled, unresolved, reserved?, policyVersion?,
  moveReasons[]}`; validate integer/decomposition invariants on read (`ocx:log.ts:211-297`).
- **Acceptance:** failover + replay share one logical id; malformed spend rows are dropped.

### R-MON-3 — Closed failure vocabulary (P0)
- Share one closed set across log, metrics and UI: stages (`transport-unsent`, `transport-
  ambiguous`, `upstream-declined`, …) and causes (`rate-limit`, `quota-exhausted`,
  `credential-rejected`, `policy-refusal`, `parameter-rejected`, `ciphertext-refusal`,
  `payload-too-large`, `payload-rejected`, `upstream-fault`, `empty-output`, `client-cancelled`,
  `local-refusal`, plus connection/transient classes) — `ocx:request-failure-model.ts`,
  `request-metrics.ts:CAUSE_METRICS_CLASS`.
- **Implement:** new `core/internal/proxy/failure.go`; replace free-form `RequestRecord.Error` for
  grouping (keep the message as a bounded, redacted detail).
- **Acceptance:** every failed request maps to exactly one cause; unknown cause impossible by type
  (table test).

### R-MON-4 — Metrics upgrade (P0)
Add to `/api/metrics` (keep `goproxy_` prefix; label values closed):
- `goproxy_logical_requests_total{protocol,result}` (result = shared outcome classes),
- `goproxy_physical_sends_total{protocol}`,
- `goproxy_recoveries_total{protocol,recovery}`, recovery ∈ {transient, connection, credential,
  rate_limit, quota, policy, ciphertext, payload, empty_completion, effort_downgrade,
  fast_downgrade, other},
- `goproxy_request_failures_total{protocol,cause}`,
- duration + TTFT histograms `goproxy_request_duration_seconds{protocol,result}` /
  `goproxy_ttft_seconds{protocol,result}` with bucket sets `[0.1,0.25,0.5,1,2.5,5,10,30,60]` /
  `[0.05,0.1,0.25,0.5,1,2.5,5,10,30]`, plus `goproxy_ttft_missing_total{protocol,result}`,
- keep existing token/cost/account-state families.
- **Acceptance:** scrape text snapshot test (deterministic ordering); no model/user/account values
  in label names.

### R-MON-5 — Request-log query filters + pagination (P1)
`GET /api/requests` gains: `provider`, `model`, `account`, `user`, `conversationId`, `status`
(exact or `Nxx`), `protocolMode` (final trace mode or `none`), `tail`, `offset`, `limit`
(default cap 2000) — matching on attempts too, with an explicit rule that an unknown filter value
matches nothing rather than being ignored (`ocx:request-log-filter.ts`).

### R-MON-6 — Durable usage ledger (P1)
- Keep the JSONL ledger but with opencodex's durability discipline: append-only `usage.jsonl`
  (mode 0600), management reads bounded (64 MB), tail reads bounded, entry-count cap (e.g. 500k)
  with drop counter, revision/inode-based incremental reads so an unchanged prefix is not
  reparsed, and **failure rows for status ≥ 400 always persisted** (`ocx:log.ts:1111-1160,
  1208-1240,1442-1460`).
- go-proxy keeps `requests.log` (5 MB ring/30 d) — decide whether to enlarge/rename or add a
  second ledger; requirements apply to whichever store the dashboard reads.
- **Acceptance:** restart keeps history beyond the ring; oversized reads return truncation flags;
  ledger contains no prompt bodies.

### R-MON-7 — Usage aggregation API (P1)
Add aggregation over the ledger with: ranges (`1d|7d|30d|all|custom since/until`), surface/protocol
filter, provider/model filters, and output sections `summary {requests,totalTokens,inputTokens,
outputTokens,cachedInputTokens,estimatedCostUsd,unpricedRequests,unmeteredRequests}`,
`providers[]`, `models[]`, `accounts[]` (withheld under filters), `days[] {date,requests,tokens,
cost}` (`ocx:summary.ts`, `usage-report.ts`).

### R-MON-8 — Usage report export (P1)
`GET /api/export/usage?format=txt|json&range=…` rendering the same sections as the CLI report
(`ocx:usage-report.ts`): fixed-column tables, `~$x.xxxx` cost, explicit unpriced/unmetered line,
account ambiguity markers.

### R-MON-9 — Conversation grouping (P2)
Best-effort `conversationId` on request rows from session/thread headers (`ocx:request-log-
conversation.ts`), used by filters and the Logs page.

### R-MON-10 — Privacy/redaction invariants (P0)
- Main ledger stays content-free; bodies only in the opt-in bodies log with the existing M4
  redaction; error strings bounded (opencodex caps upstream error at 500 chars after
  `redactSecretString`); closed vocabularies for grouping fields; no credentials/emails/account ids
  in exports or metrics.
- **Acceptance:** redaction tests (already present) extended to new fields; export grep test for
  key material.

---

## 7. Web UI requirements (embedded dashboard)

Verify current coverage and add where missing (reference: `ocx:gui-Usage.tsx`,
`gui-use-dashboard-data.ts`, `gui-Dashboard.tsx`):

### R-UI-1 — Usage page (P1)
- Surface/protocol segmented tabs; range panel with presets + custom since/until.
- Stat cards (requests, tokens with in/out/cached split, estimated cost, errors/unpriced).
- Daily heatmap/day bars; provider table; model table (requests/tokens/cost, cache coverage);
  account table (with ambiguous marker); "not a billing receipt" note; incomplete-data warning.

### R-UI-2 — Logs page (P1)
- Filters: provider, model, account, user, conversation, status class, protocol mode; tail/limit;
  per-row expansion with attempts (account, recovery kinds, failure cause), TTFT, effort
  requested/effective, cache provenance, terminal phase/source.

### R-UI-3 — Dashboard (P1)
- Connection-failure banner with actionable text; quota gauges per account (5 h/weekly/monthly)
  with reset countdowns and effective allowance; routing target; failover/rotation feed from SSE;
  low-quota warnings.

### R-UI-4 — Account/quota surfaces (P1)
- Per-account quota card with source label (`opencode-go:usage`, `command-code:credits`), failure
  code chip when unavailable, custom windows, credits USD block (used/limit/remaining, expiry,
  purchased rollover note).

### R-UI-5 — Tray/dashboard actions (P2)
- Quota gauges and "open dashboard" already exist; add low-quota notification parity and
  pause/resume/recheck affordances mirroring the admin actions.

---

## 8. Non-goals / explicit exclusions

Do not port unless separately requested:
- opencodex hub mode (`/v1/hub-state`, `/v1/hub-usage`, remote multi-machine clients);
- providers other than OpenCode Go + Command Code (Codex, Claude, Devin, Kiro, Cursor, …);
- Codex Desktop catalog/codex-integration surfaces (`codex/catalog/*`), unless the web UI needs
  them;
- GUI screenshot/vision validation workflows, i18n locales, packaging/release machinery;
- opencodex's OAuth account **pool** experiment (#1552) — superseded; rotation stays go-proxy's
  router concern.

## 9. Open questions (decide before implementation)

1. `x-command-code-version` target: keep `1.14.1` default and make it configurable? Does the
   gateway minimum (`>= 0.18.10`) still hold?
2. `x-cli-environment`: keep `prod` (observed working) or align to opencodex's `production`?
3. Keyless Zen free-model policy (R-ZEN-11): allow with user config vs refuse.
4. Ledger shape (R-MON-6): grow `requests.log`, or add a second `usage.jsonl` and keep the ring for
   the live view?
5. Same-key 429 wait defaults: adopt opencodex's 6/10 s/60 s for both keyed providers?
6. Do we implement CC Provider-API mode at all, or only use `/provider/v1/models` for entitlement?
7. Project context (R-CC-8): is CLI-parity context wanted, given local file disclosure risk?

## 10. Suggested execution order

- **P0 (correctness, small diffs):** R-CC-1, R-CC-2, R-CC-5, R-CC-7, R-CC-10; R-ZEN-1, R-ZEN-3,
  R-ZEN-7 (basic maps); R-REL-1, R-REL-2, R-REL-3; R-MON-3, R-MON-4, R-MON-10; R-Q-2, R-Q-7.
- **P1 (parity depth):** R-CC-3, R-CC-4, R-CC-6; R-ZEN-2, R-ZEN-4, R-ZEN-5, R-ZEN-6, R-ZEN-8,
  R-ZEN-10; R-REL-4; R-Q-1, R-Q-3, R-Q-4, R-Q-6; R-MON-1, R-MON-2, R-MON-5..8; R-UI-1..4.
- **P2 (optional):** R-CC-8, R-CC-9, R-ZEN-9, R-ZEN-11; R-Q-5; R-MON-9; R-UI-5.

## 11. Verification

Each requirement carries its own acceptance test. Additional gates:
- `go test ./...` in `core/` must stay green after every batch (run the touched package first).
- Golden-forward-body fixtures for R-CC-1/2/3/4/5/6 (byte-stable where semantics unchanged).
- Prometheus snapshot tests (fixed ordering) for R-MON-4.
- Recorded upstream fixtures for quota (R-Q-2/6/7) and streaming terminals (R-REL-3).
- Redaction/export audit for R-MON-10 (no key material, no prompt text in the main ledger).

## Appendix A — opencodex evidence index

Core files (snapshot paths):
- `src/adapters/command-code.ts` (794 lines): envelope, pairing invariant, MiMo gate, headers,
  effort repair, terminal semantics.
- `src/adapters/command-code-tool-text.ts`, `command-code-restored-schema.ts`,
  `command-code-project-context.ts`.
- `src/oauth/command-code.ts` (240 lines): local import + browser + paste flow, whoami validation.
- `src/providers/command-code-efforts.ts` (339 lines): ladders, profile refresh, rejection memory.
- `src/providers/registry/entries-core.ts` / `entries-extended.ts`: both Command Code presets;
  `opencode-go` entry (~803-960) with all capability tables.
- `src/providers/opencode-go-transport.ts`, `opencode-zen-rate-limit.ts`,
  `opencode-go-additional-tools.ts`.
- `src/providers/quota/vendor-probes-key.ts`: `fetchCommandCodeQuota` (~1186-1227),
  `fetchOpenCodeGoQuota` (~247-284), window parsers.
- `src/providers/quota-types.ts`, `quota-wire.ts`, `account-quota-disk.ts`, `quota.ts`.
- `src/server/request-log.ts` (1948 lines), `request-log-filter.ts`, `request-metrics.ts`.
- `src/usage/log.ts` (1848 lines), `summary.ts` (1709), `usage-report.ts`, `low-quota-events.ts`.
- GUI: `gui/src/pages/Usage.tsx` (1310), `use-dashboard-data.ts`, `Dashboard.tsx`,
  `dashboard-overview-sections.tsx`.

Key PRs/issues: #909 (feature), #923 (key preset), #1066 (OAuth), #1198 (ZDR/labels), #1383/#1411
(tool-result 502), #1552 (pool, superseded), #1585/#2647/#2917/#4258/#5952 (efforts), #1761/#1871/
#1803 (quota), #2260 (EOF), #2406/#2659 (images), #3838 (stateless), #4422/#4679/#4715/#4774
(tool names), #4546 (logical id/spend), #5096/#5017 (ladder drift), #5180/#5266/#6066 (429),
#5611 (MiMo/Claude/catalog), #6190 (projectContext).

## Appendix B — go-proxy current inventory (do not re-implement)

- Admin REST + SSE + exports + metrics: `GP:core/internal/admin/admin.go` route table
  (lines 129-160); Prometheus `metrics.go`.
- Store: `requests.log` (5 MB ring, 30 d retention), `request_bodies.log` (64 MB), `state.json`
  (`GP:core/internal/store/store.go`); `BuildStats`/timeseries (`stats.go`, `timeseries.go`).
- Quota: windows/state machine/poller (`quota.go`, `poller.go`); router eligibility + synthesized
  429 (`router.go`); Command Code plan gating (`upstream/command_plan.go`).
- Proxy pipeline: tool sanitizer (`route.go:2509-2807`), context guard (`context_guard.go`),
  chat↔responses (`chat_responses.go`), tool-result aging (`internal/aging`), vision bridge,
  cache/mirror/replay/capture/redaction settings (`config.go:141-201`).
- OpenCode identity headers (`route.go:1015-1067`) — extend per R-ZEN-1, do not duplicate.
- Web UI: embedded SPA `core/internal/web/web/*` (index.html, app.js, charts.js, …); tray
  (`internal/tray`, `cmd/goproxy-tray`).
