# Copying codex-router's Command Code implementation

> **Archived.** Moved from the repository root to `docs/archive/`. Historical notes; not maintained. Current state: `AGENTS.md`, `docs/architecture.md`, `docs/runbook.md`. It is the source of `docs/adr/0003-command-code-gateway.md`.

> What to adopt from [duolahypercho/codex-router](https://github.com/duolahypercho/codex-router)
> (v1.14.1-era `src/commandcode-*.mjs`) into GoProxy's Command Code integration,
> and what GoProxy already does better.
>
> Reference files on the codex-router side:
> - `src/commandcode-generate.mjs` — envelope + wire conversion
> - `src/commandcode-stream.mjs` — NDJSON → event stream + translator
> - `src/commandcode-relay.mjs` — request lifecycle / streaming response
> - `src/commandcode-plan.mjs` — entitlement (plan) memory
>
> GoProxy counterparts:
> - `core/internal/upstream/convert.go` — envelope + wire conversion
> - `core/internal/upstream/command.go` — CommandClient, probe, headers
> - `core/internal/proxy/route.go` — `pipeResponse`, `commandToSSEReader`
> - `core/internal/proxy/cache.go` — M1 response cache
>
> Status: analysis only — nothing here is applied yet.

---

## 1. Streaming — COPY THIS (fixes BUGS.md B1)

### What codex-router does (correct)

`commandcode-relay.mjs:133-137`:

```js
writeHead(response, "text/event-stream");
for await (const event of readGenerateEvents(upstream.body)) {
  const chunk = translator.push(event);
  if (chunk) response.write(chunk);
}
```

`readGenerateEvents` (commandcode-stream.mjs:416-437) is an **async generator**
that yields events **incrementally** as TCP chunks arrive, buffering only a
partial line at chunk boundaries:

```js
export async function* readGenerateEvents(stream) {
  const decoder = new TextDecoder();
  let buffer = "";
  for await (const chunk of stream) {
    buffer += decoder.decode(chunk, { stream: true });
    let newline = buffer.indexOf("\n");
    while (newline !== -1) {
      const line = buffer.slice(0, newline).trim();
      buffer = buffer.slice(newline + 1);
      if (line) { const event = parseEvent(line); if (event) yield event; }
      newline = buffer.indexOf("\n");
    }
  }
  const tail = buffer.trim();
  if (tail) { const event = parseEvent(tail); if (event) yield event; }
}
```

Key properties:
- **One event per yield** — the client sees the first token immediately.
- Partial lines at chunk boundaries are carried in `buffer` across iterations
  (a parser that assumed whole lines drops content under load — documented
  comment at stream.mjs:412-414).
- `parseEvent` strips an optional `data:` prefix and skips `[DONE]`
  (stream.mjs:439-450) — tolerant of the gateway switching formats.
- `GenerateTranslator.push(event)` returns the converted chunk **only when a
  full OpenAI chunk is produced** (stream.mjs:64+); `finish()` closes the
  stream with the terminal chunk + usage.

### What GoProxy does (broken — B1)

`core/internal/proxy/route.go:822-852` — `commandToSSEReader.Read()`:

```go
func (r *commandToSSEReader) Read(p []byte) (int, error) {
	if len(r.buf) > 0 { ... }
	if r.done { return 0, io.EOF }
	r.done = true                 // ← first read consumes EVERYTHING
	var sb strings.Builder
	conv := &upstream.CommandStreamConverter{}
	sc := &lineScanner{r: r.src}
	sc.scan(func(line string) bool {   // ← loops until upstream EOF
		for _, ev := range conv.FeedLine(line) { sb.WriteString(sseFrame(ev)) }
		return false
	})
	for _, ev := range conv.Finish() { sb.WriteString(sseFrame(ev)) }
	sb.WriteString("data: [DONE]\n\n")
	...
}
```

On the first `Read()` it drains the **entire** upstream NDJSON stream into a
`strings.Builder`, then hands converted bytes back only after EOF. `flushWriter`
flushes per write, but writes only begin after the whole response is buffered →
exactly the B1 symptom (16s wait, then everything at once).

### Also broken in GoProxy: `ConvertGatewayStream` is unused

`core/internal/upstream/convert.go:585` already has an **incremental**
converter (`ConvertGatewayStream` — line-by-line, writes SSE per event), but it
is only referenced by **tests**. The live path uses the buffered
`commandToSSEReader` instead.

### Action

Replace `commandToSSEReader.Read()` with an incremental pull-model: hold a
`CommandStreamConverter` + partial-line buffer across `Read()` calls; on each
`Read()` consume only as many upstream lines as needed to produce one SSE
frame, return it, and keep the rest buffered — mirroring `readGenerateEvents`.
Or switch `pipeResponse` (route.go:797) to use the existing incremental
`ConvertGatewayStream` through a flushing writer.

---

## 2. Envelope / wire conversion — mostly parity, small gaps to copy

### Parity (already implemented in GoProxy)

| Concern | codex-router (generate.mjs) | GoProxy (convert.go) |
|---|---|---|
| `config` envelope | `staticConfig` (date, env, git fields) | `gatewayConfig` (convert.go:28-38, 190-200) — date is `""` to keep the prefix cache stable |
| `memory` / `taste` / `skills` | `""` / `null` / `null` | `nil` / `nil` / `nil` |
| `permissionMode` | `"standard"` | `"default"` |
| `stream` always true on the wire | yes (generate.mjs:366) | yes (convert.go:210) |
| system folding | collected and joined; **neutral prompt when empty** | folded into first user turn (`prependSystem`, convert.go:376) |
| messages → typed content parts | text / image / tool-call / tool-result | same (convert.go:236-344) |
| tool → `input_schema` snake_case | yes (generate.mjs:318-340) | yes (`convertTools`, convert.go:346-372) |
| image parts | `{type:"image", image, mediaType}` — **mediaType from data: URL or extension** | `{type:"image", Image, MimeType:"image/png"}` — **hardcoded `image/png`** |
| max_tokens default | 64_000 (generate.mjs:42, 365) | only forwarded when > 0 (convert.go:213) |
| temperature | forwarded only when set | forwarded only when set |
| `x-command-code-version` | `1.14.1` env-overridable | `1.14.1` const (command.go:29) |

### Gaps to copy

1. **Neutral system prompt** (generate.mjs:44-51, 362): an *empty* `system`
   field makes the gateway splice in the Command Code CLI's own agent preamble
   (measured: 7,637 prompt tokens vs 92 with a system prompt). codex-router
   sends `"You are a helpful assistant."` when the caller sends no system
   prompt. GoProxy sends an empty `system` (convert.go:84 `omitempty`) → pays
   the CLI-preamble tax. **Copy this.**

2. **Image mediaType** (generate.mjs:101-112): derive from the data: URL prefix
   or file extension, not a hardcoded `image/png` (convert.go:283). Absent
   mediaType makes the part ambiguous upstream. **Copy this.**

3. **Tool-result output shape** (generate.mjs:114-119): `{type:"text"|"error-text", value}`,
   with error-text for failed tools. GoProxy always emits `{type:"text", value}`
   (convert.go:326, 340). **Copy the error-text branch.**

4. **Tool-name on tool-result** (generate.mjs:186-188, 203-207): codex-router
   remembers tool ids → names from assistant turns and attaches the name to the
   result. GoProxy sends `ToolName: ""` (convert.go:325, 339) with a comment
   saying the gateway requires the field present. **Verify whether filling it
   improves multi-turn tool fidelity; copy if so.**

5. **Consecutive tool results → one `tool` message** (generate.mjs:153-163):
   codex-router coalesces consecutive tool results into a single `tool`
   message so the model doesn't read them as separate turns. GoProxy appends a
   new `tool` message per result (convert.go:254-255). **Copy this.**

6. **Thinking-block filtering** (generate.mjs:280-282): Anthropic `thinking`
   blocks are dropped (meaningless to the gateway). GoProxy's
   `convertAssistantParts` only handles text + tool-calls already, so parity.

7. **`DEFAULT_MAX_OUTPUT_TOKENS = 64_000`** (generate.mjs:42): codex-router
   always sends a max_tokens (default 64k). GoProxy omits it when absent.
   **Consider copying the default** so the gateway's own ceiling doesn't apply.

---

## 3. Headers / session — GoProxy is AHEAD, keep GoProxy's approach

| Concern | codex-router | GoProxy | Verdict |
|---|---|---|---|
| `User-Agent` | `codex-router/<VERSION>` | `cli` (command.go:459) | cosmetic; keep |
| `x-cli-environment` | `production` | `prod` (command.go:461) | cosmetic; keep |
| `Accept-Encoding` | `identity` (relay.mjs:84) | none (Go HTTP auto-decompresses) | keep GoProxy |
| `x-session-id` | **`randomUUID()` per request** (generate.mjs:71-78; relay.mjs:82 passes no sessionId) | **`StableThreadID`** — deterministic UUID from model+system+first user turn (convert.go:105-137, 184) | **GoProxy better** |
| ZDR header | `x-cmd-zdr: 1` when `CMD_ZDR=1` (generate.mjs:81) | not sent | optional add |

### Why GoProxy's session id is better

The gateway ties **server-side prompt-prefix cache state to the session id**.
codex-router mints a fresh random id per request → **no cross-turn prefix
cache hits**. GoProxy derives a stable id per conversation → the prefix cache
engages across turns. Measured in GoProxy's own stream: `cached_tokens: 7315`
out of 7329 prompt tokens on a follow-up turn. **Do not copy codex-router's
random session id.**

---

## 4. Entitlement (plan) memory — COPY THIS

codex-router `commandcode-plan.mjs` remembers which of the two Command Code
routes an account is entitled to use (`/provider/v1` vs `/alpha/generate`):

- `/provider/v1` is the documented Provider API — **plan-gated**: Go-plan
  accounts get `403 upgrade_required` ("Your Go plan doesn't include API
  access").
- `/alpha/generate` is the CLI route — **not plan-gated**; any account that can
  run the CLI can call it. That's why both projects target it.
- There is no endpoint that names the plan, so the only honest source of truth
  is the gateway's own 403 answer.
- codex-router caches the per-credential decision in
  `<state>/commandcode-plan.json` (fingerprint of the key, never the key
  itself) with a **6h re-check window** (ROUTE_RECHECK_MS), so an upgraded
  account is noticed the same afternoon.

GoProxy currently goes straight to `/alpha/generate` for everything. **Action:
add the same entitlement probe + per-key memory** (a key that gets
`403 upgrade_required` on `/provider/v1` could be remembered and probed only
occasionally instead of never, and a Go-plan account could be surfaced in the
UI as "no API access" rather than failing at generation time).

---

## 5. Response caching — GoProxy is AHEAD; do NOT copy codex-router

codex-router has **no local response cache** — its "caching" is the entitlement
memory (§4) and the upstream's own prefix cache (§3). GoProxy's M1
`ResponseCache` (cache.go) is strictly more:

- bounded in-memory **LRU** by SHA-256 of a **normalized request identity**
  (method + path + routeModel + normalized messages + max_tokens + temperature
  + stream, cache.go:121-146);
- only non-streaming `200 application/json` responses cached
  (responseCacheable, cache.go:177);
- **tool-call responses never cached** (replaying without executing the tool
  would be wrong — responseHasToolCalls, cache.go:190);
- per-provider isolation via the provider-scoped `routeModel`;
- capture happens through `cacheCaptureWriter` preserving Flusher/ReaderFrom
  fast paths (cache.go:207-249).

**Keep GoProxy's cache as-is.** If anything, the gap is the *opposite*: the
M1 cache is currently bypassed for streaming requests (requestIsStreaming,
cache.go:164) — same conservative choice, fine to keep.

---

## 6. Non-streaming assembly + mid-stream error handling — COPY THIS

### Non-streaming request

codex-router relay.mjs:111-130: the route only streams upstream; a caller that
asked for a whole response gets one **assembled server-side** from the stream,
then written with a real Content-Length.

GoProxy: `pipeResponse` (route.go:783) treats a non-streaming request the same
as streaming (writes SSE out). For the Command Code path it goes through the
same buffered `commandToSSEReader`, so a `stream:false` caller receives SSE
frames — which is why the earlier curl test returned `data: {...}` lines for a
"non-streaming" request. **Copy: assemble the full JSON body for `stream:false`
callers (chat.completions shape with usage).**

### Mid-stream errors

codex-router relay.mjs:138-151: once headers are sent, an error can only be
reported **inside the stream** — it writes an `event: error` / `data:
{error...}` frame then finishes cleanly, so the caller never hangs waiting for
a terminal event.

GoProxy: the buffered reader hides mid-stream failures entirely (it only
returns after EOF, so a mid-stream error either surfaces as an aborted stream
or gets swallowed). **Copy the in-stream error frame approach** — it pairs
with the incremental streaming fix in §1.

---

## 7. Billing / quota — GoProxy parity check

codex-router's tray reports the plan's remaining credits and 5-hour/weekly
windows from "the same undocumented billing route the official CLI polls".
GoProxy already polls `GET /alpha/billing/credits` + `/alpha/usage/summary`
(command.go, per AGENTS.md §3) and maps them onto the quota model
(`commandWindow`). **No action** — GoProxy is at parity or ahead here.

---

## 8. Summary action list

| # | Item | Source | Status |
|---|---|---|---|
| 1 | **Incremental streaming** (fix B1) | stream.mjs `readGenerateEvents` | **copy** |
| 2 | Neutral system prompt when empty | generate.mjs:44-51 | **copy** |
| 3 | Image mediaType from URL/extension | generate.mjs:101-112 | **copy** |
| 4 | Tool-result error-text shape | generate.mjs:114-119 | **copy** |
| 5 | Tool-name on tool-result | generate.mjs:186-207 | verify + copy |
| 6 | Coalesce consecutive tool results | generate.mjs:153-163 | **copy** |
| 7 | Default max_tokens 64k | generate.mjs:42,365 | consider |
| 8 | Non-streaming assembly (Content-Length JSON) | relay.mjs:111-130 | **copy** |
| 9 | Mid-stream error frame | relay.mjs:138-151 | **copy** |
| 10 | Entitlement / plan memory | plan.mjs | **copy** |
| 11 | Stable session id for prefix cache | GoProxy convert.go:105-137 | **keep** |
| 12 | M1 response cache | GoProxy cache.go | **keep** |
| 13 | Billing / credits polling | both | **keep** |
