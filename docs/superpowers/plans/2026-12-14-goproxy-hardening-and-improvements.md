# GoProxy Hardening & Improvement Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking. If those skills are not available to you, execute the tasks **in order, one at a time**, completing every step of a task (including its commit) before starting the next.

**Goal:** Close the security holes, fix the confirmed correctness bugs, replace stale hard-coded model data with data derived from the providers' live catalogs, and bring tests/docs/tooling back in line with the code. Do all of this without breaking existing installs.

**Architecture:** `goproxyd` (Go, `core/`) is a local proxy. It sits between coding agents (opencode, Codex, Claude Code) and three LLM providers (OpenCode Go, Command Code GOAT, Open-Design), and rotates subscription accounts as quotas run out. It also serves an admin REST/SSE API and an embedded web UI. This plan keeps that architecture:
- It adds an auth/host-guard layer in front of both listeners.
- It adds a tolerant, cached, per-provider model catalog that feeds a "facts" registry (context window, output cap, vision, protocol, price).
- It adds a parse-once request envelope.
- It finally adds a per-provider `Backend` interface that replaces the provider `if/else` chains in `route.go`.

**Tech Stack:** Go (module `github.com/goproxy/goproxy-core`, `go 1.24.5` directive, local toolchain go1.27.1). Uses only the standard library plus `golang.org/x/crypto` (Argon2id/AES-GCM), `getlantern/systray` (tray, cgo) and `godbus`. The web UI is vanilla JS embedded from `core/internal/web/web/`. The daemon runs under the systemd **user** unit `goproxy.service` via `goproxy.sh run`.

**Spec:** this document. Part A (*Findings index*) is the spec: every task cites the finding IDs it closes. The findings come from a five-reviewer audit on 2026-12-14 at commit `d1552ff` plus one uncommitted change (see *Prerequisites*). Each finding was verified against the code, and most were reproduced with throwaway tests.

---

## How to use this document

1. Read **Project primer**, **Global Constraints**, **Review Focus**, and the **Findings index** once.
2. Do the **Prerequisites**.
3. Execute tasks **in numeric order**. Phases are ordered by risk. Later tasks rely on earlier ones; each task's **Interfaces** block says on what.
4. Each task is TDD: write the failing test, watch it fail **for the stated reason**, implement, watch it pass, run the package suite, commit.
5. **Line numbers are hints** (as of `d1552ff`). Code moves, so always locate code by the **identifier** named next to the line number.
6. When a step says "**HUMAN**", stop and ask the human. Do not do it yourself.
7. If reality contradicts this plan (the function doesn't exist, the test already passes before your change, behaviour differs), stop and report. Do not improvise around it.

---

## Project primer (the current reality: AGENTS.md is stale, see Task 36)

**Layout:**
- `core/cmd/goproxyd/main.go`: the daemon. Flags, wiring, listeners (`net.Listen` on `Settings.ProxyBind:ProxyPort`, default `127.0.0.1:4880`, and on `Settings.AdminBind:AdminPort`, default `127.0.0.1:4881`), and the `saveConfig`/`saveState` persistence.
- `core/cmd/goproxy-tray`: tray app plus push-to-talk dictation (cgo, needs ayatana shim).
- `core/cmd/measure-aging`: a measurement tool.
- `core/internal/`:

| Package | What it holds |
|---|---|
| `proxy` | **Hot path.** `route.go` is about 3070 lines: `routeInferencePinned` → `serveInference` → `forwardWithRetryMethod` → `forwardWithTransportRetry` → `doForwardMethod`/`openDesignRequest`/Command Code conversion → `pipeResponse`. It also holds the chat↔responses translators, `sanitizeChatBody`, the context guard (`context_guard.go`), the response cache (`cache.go`), response capture, mirror and replay. |
| `router` | Immutable snapshot router: `RebuildFull`, `Candidates`, `Pick`. |
| `accounts` | Provider-aware account registry: `Test`, `MarkCooldown`, `ApplyUsage`. |
| `quota` | `Usage`/`Window` model and the `Poller`. |
| `upstream` | Provider clients: `client.go` (OpenCode), `command*.go` + `convert.go` (Command Code gateway), `open_design*.go`, `docs.go` (docs HTML scraper), `errors.go`. |
| `config` | `Config`/`Settings`, `Normalize`, `Validate`, `Save`/`Load` (optional Argon2id→AES-GCM envelope), `LiveConfig`, plus static tables: `prices.go`, `protocols.go`, `model_facts.go`, `credentials.go` (`EnsureAdminAuth`). |
| `admin` | REST/SSE (`admin.go` is about 2390 lines), `session.go` (web login). |
| `web` | Embedded SPA. |
| `store` | `requests.log` and `request_bodies.log` JSONL rings, `state.json`. |
| `users` | Per-user API tokens, budgets, RPM/TPM. |
| `vision` | Image→text bridge for non-vision models. |
| `aging` | Tool-result aging. |
| `notify` | Webhooks. |
| `vpn` | Per-account Docker OpenVPN containers plus legacy netns. |
| `stt/*` | Dictation. |
| `tray` | Tray app support (cgo). |

**Providers and paths:**

| Provider | Upstream | Proxy base paths |
|---|---|---|
| OpenCode Go | `https://opencode.ai/zen/go` (`/v1/chat/completions`, `/v1/responses`, `/v1/messages`, `/v1/models` public, `/v1/usage`) | `/opencode-go/v1/*` |
| Command Code | `https://api.commandcode.ai` (gateway `POST /alpha/generate`, converted from OpenAI chat in `upstream/convert.go`) | `/commandcode/v1/*` |
| Open-Design | OpenAI-compatible "AMR link" API, plus a separate billing control plane (`open_design_control.go`, advisory only) | `/open-design/v1/*` |

- The unscoped `/v1/*` paths route a model across all providers. A `provider/` prefix on the model id (`opencode-go/`, `commandcode/`, `open-design/`) pins the provider.
- Open-Design rewrites `deepseek-v4.1-flash` to `deepseek-v4.1-flash-1214` (`openDesignModelUpgrades` in `route.go`, added 2026-12-14).

**Build and test:**

```bash
cd core
export PKG_CONFIG_PATH="$PWD/internal/tray/pkgconfig" CGO_CFLAGS="-I$PWD/internal/tray/include"   # needed for ./... (tray); the shim header is tracked in-repo
go build ./... && go vet ./... && go test -count=1 ./...
```

- Without the two env vars, `./...` fails on `cmd/goproxy-tray` with `ayatana-appindicator3-0.1 not found`. The shim header is created by `ensure_ayatana_shim` in `goproxy.sh`.
- Today, `internal/admin` tests make real HTTP GETs to `opencode.ai`, taking about 70 s online versus about 6 s offline. Task 1 fixes this.
- Base branch is **`master`**, not `main`. There is no git remote. `stash@{0}` (`wip-muse-spark`) holds unfinished reverse-translation code (see Task 15).

**Live deployment facts:**
- Systemd unit `goproxy.service` runs `goproxy.sh run`, which **rebuilds from the working tree** when sources are newer than the binary.
- Data dir is `~/.config/goproxy/`.
- On the author's machine the daemon currently listens on `*:4880`/`*:4881` (all interfaces) with no proxy token.

---

## Prerequisites (do these first)

- [ ] **P-1 HUMAN:** the working tree has an uncommitted change: `core/internal/proxy/route.go` (`openDesignModelUpgrades`, `upgradeOpenDesignModel`, a call in `openDesignRequest`) and `core/internal/proxy/open_design_test.go` (`TestOpenDesignUpgradesDeepSeekV41FlashTo1214`, `odMock.bodies`, `odMock.lastModel`). Ask the human to commit it, or for permission to commit it as `feat(open-design): serve deepseek-v4.1-flash as the 1214 build`.
- [ ] **P-2:** create the work branch from the current feature branch:
  ```bash
  git switch feature/per-provider-vpn-netns && git switch -c improve/hardening-2026-12
  ```
- [ ] **P-3:** confirm a green baseline with the env above:
  ```bash
  cd core && go test -count=1 ./... 2>&1 | grep -v '^ok' | grep -v 'no test files'
  ```
  Expected: no output. Record any failure and report it before starting.

---

## Global Constraints

These apply to every task.

**Safety rules:**
- **Never** read, print, modify or delete anything under `~/.config/goproxy/`, `~/.commandcode/`, or `/proc/*/cmdline` of the running daemon.
- **Never** restart, stop or rebuild the live service (`systemctl --user … goproxy.service`, `./goproxy.sh start|restart|run|build`). The human deploys.
- **Never** send requests to `127.0.0.1:4880`/`4881` or to any provider API. All tests use `httptest` fakes.
- The single permitted external request is the fixture download in Task 2.
- **Never** put a real-looking secret in code, tests, docs or commit messages. In tests use `sk-test-…`, `vela_ctrl_test…`, `tok-test-…`.

**Engineering rules:**
- **TDD:** each behaviour change gets a test that fails before the change. Name the test exactly as the step says.
- **Backward compatibility:**
  - Existing `config.json` (plaintext or envelope v1), `state.json`, `admin-credentials.json`, `requests.log` and `request_bodies.log` must still load.
  - New JSON fields are additive, with `omitempty`.
  - Existing CLI flags keep working; deprecated ones log one warning at startup.
  - Admin API JSON shapes consumed by `core/internal/web/web/*.js` must not break. If you change a shape, update the JS in the same task.
- **No new third-party dependencies.** Standard library and `golang.org/x/*` only, except where a task explicitly bumps versions (Task 35).
- Do not change the `go` directive except in Task 35.
- **Logging:** never log keys, tokens, passwords, prompt or response text. Log ids, sizes, counts and models only.
- **Done means:**
  - `gofmt -l core` prints nothing, `go vet ./...` is clean, and `go test -race -count=1 ./...` passes (after Task 1, `make check` passes).
  - All of that is run from the repo root with the env above.
- **Commits:**
  - One commit per task, message `<type>(<area>): <summary>` where type is one of `fix`, `feat`, `refactor`, `test`, `docs`, `chore`, `perf`, `security`. Reference finding IDs in the body (for example `Closes S1, S6`).
  - Never commit to `master`. Never force-push. Never rewrite history.

---

## Review Focus

These are the inputs most likely to bite a real user that no single finding covers. Each has a pinned test in the task listed.

1. **Upgrading an existing install.** Plaintext `config.json` and a prior `state.json` load unchanged. An `admin-credentials.json` with a user-changed password is **not** forced into must-change mode. An existing file whose password is still `admin` **is** forced. Pinned in **Task 5** (`TestExistingCustomPasswordNotForcedToChange`, `TestExistingDefaultPasswordForcedToChange`) and **Task 19** (`TestLoadLegacyPlaintextConfig`).
2. **An existing LAN-bound deployment with no proxy token** (the author's own setup). After upgrading, the daemon must still start, stay reachable on loopback, be secure, and say loudly why LAN was disabled. It must not crash-loop under systemd. Pinned in **Task 4** (`TestEffectiveProxyBindFallsBackToLoopbackWithoutAuth`, `TestStateReportsBindWarning`).
3. **A client disconnecting mid-stream.** No failover to other accounts, no 502 recorded against untouched accounts, no goroutine leak. Pinned in **Task 10** (`TestCanceledClientDoesNotFailOver`).
4. **Armenian/CJK-heavy histories near the context limit.** The guard must truncate rather than let the upstream 400. Pinned in **Task 11** (`TestGuardTruncatesNonLatinNearLimit`).
5. **A host in UTC+4 at a month boundary.** Budget spend and month rollover use UTC consistently. Pinned in **Task 21** (`TestMonthlySpendNonUTCBoundary`).

---

## Part A: Findings index (the spec)

Severity: **C** critical, **H** high, **M** medium, **L** low. "Repro" means a throwaway test reproduced it on 2026-12-14.

| ID | Sev | Finding (evidence) | Task |
|---|---|---|---|
| U1 | C | OpenCode `/v1/models` now sends `modalities` as an object, and `upstream.Model.UnmarshalJSON` (`client.go:60-90`) fails the **whole** list. `/v1/models` and `/opencode-go/v1/models` return 502, `/api/state` models are empty, and `accounts.Test` fails for OpenCode accounts. Repro. | 2, 28 |
| S1 | C | No auth on the proxy when `ProxyToken==""`, while bound to `*:4880` (`route.go:212`; `config.go:186` comment wrongly says "loopback"). There is no Host/Origin check, so LAN hosts, containers, and websites (DNS rebinding / no-cors POST) can spend the subscriptions. Verified live. | 4 |
| C1/S16/U6 | C | A fresh install creates web login `admin`/`admin` (`credentials.go:55-57`). `mustChangePassword` is advisory only (`session.go:240-242`). The comments in `main.go:122-124` and `credentials.go:14-16` claim a random password. Repro. | 5 |
| S3/T1 | H | A hard-coded admin token is committed in `scripts/goproxy-ctl.sh:6` (since `731d721`). | 3 |
| S2/L2 | H | `--admin-token` and `--open-design-control-api-key` are passed on argv by `goproxy.sh:211-217,264-268`, so they are readable by every local user via `/proc/*/cmdline`. Token file creation races `chmod`, and the `/dev/zero` fallback yields a predictable token. | 3 |
| H4/S5 | H | Login lockout is keyed `cookieID+"|"+IP` (`session.go:200`), so dropping the cookie bypasses it. The `locks` map is unbounded. Each attempt costs a 64 MiB Argon2 run with no concurrency cap, so it is also a memory DoS. The wrong-username path skips Argon2, which is a timing oracle. Repro. | 5 |
| S4 | H | Request bodies (full prompts) are captured. 54 MB is on disk now. Pruning happens only on append (`store.go:358`), so turning capture off keeps the data forever. Redaction is off by default. The docs claim "prompts never logged". | 7 |
| S6 | H | User tokens are attribution, not access control. Disabled, unknown or missing tokens are served with no limits (`route.go:195,221-273`). `x-api-key` is ignored. A plain `!=` compare is used. | 4 |
| P1 | H | Failover sends traffic to **disabled, invalid and cooled-down** accounts. `Router.Candidates` (`router.go:264-268`) and the failover loop (`route.go:861-865`) only check that the account exists. Repro. | 10 |
| P2 | H | muse-spark chat clients get a Responses-API body back. The chat→responses request translation (`route.go:92-101`) has no reverse translation; the reverse exists only in `stash@{0}`. Repro. | 15 |
| P3 | H | A truncated upstream chat stream is reported to Codex as `response.completed`: `lineScanner.scan` swallows errors (`route.go:1921-1923`), and an empty finish reason maps to completed (`chat_responses.go:713`). Repro. | 14 |
| P4 | H | Responses→chat translation never sets `stream_options.include_usage`, so usage is 0, budgets and TPM are not charged, and Codex auto-compaction never fires. | 15 |
| P5/S12 | H | The VPN path clones an `http.Transport` per request (`route.go:1311-1331`), leaking idle connections and goroutines (+150 goroutines per 50 requests). Base transports have no idle, dial or TLS timeouts (`client.go:131-135`, `command.go:62`, `open_design.go:59`). Repro. | 8 |
| P6/S8 | H | VPN egress **fails open**: it falls back to direct (`route.go:1316-1321`) and re-sends a consumed body. Mirror forwards bypass the VPN. `entrypoint.sh` starts tinyproxy without `tun0`. | 8 |
| P7/M2 | H | Requests up to 32 MB are JSON-decoded about 9 times and encoded about 6 times **before** the auth check: about 30× CPU and 40× allocation versus a single parse (4.6 MB body gives 1.7 s and 190 MB). `map[string]any` round-trips turn ints above 2^53 into floats (`seed` corrupted). Repro and benchmark. | 4 (auth first), 32 |
| U2/H9 | H | Concurrent `config.Save` calls share a fixed `path+".tmp"` with no lock (`config.go:978-997`; `main.go:224-244`, `admin.go:2218`). The result is a torn `config.json`, which in password mode makes every key unrecoverable. Repro: 4 of 40 rounds corrupt. | 19 |
| U3/P13 | H | The protocol table is stale and provider-blind; unknown models default to "chat". 14 live models are mis-routed (for example grok-4.7, which is Responses-only, gets translated to chat). `/v1/messages` can fail over to Command Code, whose converter drops Anthropic system and tool blocks. | 29 |
| U4 | H | The vision bridge consults only the static Command Code list (`main.go:307-316`), so images are stripped for OpenCode vision models (kimi-k3, …). OpenCode glm-5.3 (text-only) receives raw images. | 29 |
| U5 | H | The Command Code SSE converter emits every tool call with `index: 0` (`convert.go:811-816`), so AI-SDK clients drop parallel tool calls. Repro. | 15 |
| H8/P23 | H | Usage sniffing misses non-streaming bodies over 64 KB and bodies under 256 B (`route.go:1935-1958`), and misses Anthropic `message_start.message.usage` (`usage.go:49-58`). The result is $0 cost and budgets never trip. Repro. | 16 |
| U7 | M-H | Price table is wrong and stale. The deepseek-v4-pro/flash rows carry MiMo prices (`prices.go:27-28`). 30 of 37 live models have no row (flat $0.5/M; free models get charged). Peak ×2 and context-tier pricing are ignored. Persisted `config.Prices` never refreshes. These feed user budgets. | 30 |
| U8/M5 | M-H | Monthly budgets are computed from the 5 MB `requests.log` ring (about 2–4 days of history), and every budgeted request reads the whole log under a mutex (`route.go:222-238`). | 21 |
| P8 | M-H | Tool-result aging is inert unless retention TTL > 0, because `s.opts.Aging` is nil (`route.go:281`, `main.go:324-326`). Repro. | 27 |
| M21/M17/S7 | M | Settings PUT replaces the whole struct, cannot clear `proxyToken`, and accepts `adminBind:"0.0.0.0"` with no confirmation. Import does `*c = *incoming`, wiping `proxyToken`, `webhookSecret`, VPN creds, groups and users' token hashes. Repro. | 6 |
| S10 | M | `mirrorEndpoint` is an unvalidated URL that receives the mirror account's **real key** and the prompt (`route.go:713-719`). | 6 |
| S11 | M | Admin-supplied OVPN config allows `up`/`script-security`/`plugin` directives, giving root in a NET_ADMIN container. Account IDs are unvalidated and used in `filepath.Join` (`docker.go:342,385`), allowing path traversal. | 6 |
| H2 | M | The webhook resolves, vets, then dials **by name** (`notify/webhook.go:193-202`), leaving a DNS-rebinding gap. The IPv6 metadata address and CGNAT range are not blocked. 4xx responses are retried. | 6 |
| S9/M15/L3/L4/L5 | M | Config is plaintext at rest in practice: no launcher passes `--password`, and the only way to give one is argv. Data dir is 0755, one backup and the log are 0644. Argon2 `t=1`. The envelope has no stored KDF params, no AAD, and no version/salt checks. | 3, 9 |
| P9 | M | `sanitizeChatBody` discards its own fixes: it mutates maps in place, then `messagesEqual(raw, fixed)` is always true (`route.go:2734-2736`). Repro. | 12 |
| P10/M6/S17 | M | Legacy provider routes without `/v1` forward the wrong path and skip all path logic (`proxy.go:278-282`). The `/` catch-all forwards **any** path with a live key, and the method is hard-coded to POST (`route.go:818-820`). Repro. | 13 |
| P11 | M | Responses→chat drops `input_image` parts and `reasoning.effort` (`route.go:2508-2541`). The vision bridge never sees Responses-native images. Repro. | 15 |
| P12/U11 | M | Open-Design inference errors are not classified: concurrency limits and not-entitled responses don't fail over or cool down (`route.go:933-1001`). A revoked Open-Design key polls "healthy" for up to 4 h via a shared, key-blind cache (`open_design.go:131-211`). Repro. | 18 |
| P14 | M | Transport retry re-sends the same account twice on **any** error, including the 600 s header timeout (`route.go:1054-1063`). A client cancel walks the whole failover chain and records a 502 against untouched accounts (`route.go:886-891`). Repro. | 10 |
| P15/U16/U17 | M | A per-minute rate-limit header marks the 5 h window as 100% rate-limited (`route.go:1033`, `quota.go:176-177`). Every Command Code 429 counts as quota exhaustion (`errors.go:237`). Expired windows are never treated as reset locally. Manual cooldowns are lost on restart (`store.StateAccount`). | 17 |
| P16 | M | The context guard panics when nothing can be dropped (`context_guard.go:296,314,580`): a `units[:-1]` slice. The connection resets and no record is written. Repro. | 11 |
| P18 | L-M | The muse-spark `max_output_tokens=256000` bump runs **after** the guard and overrides explicit client values (`route.go:158-190`). The live cap is 131072. | 15, 29 |
| U9 | M | Context-window table is stale: 28 of 37 live models are unguarded; gpt-5.6-luna/gpt-6-luna input limit 922k and hy4 983k are below the guard budget. | 29 |
| U10 | M | Catalog caches have no serve-stale-on-error and no negative cache; an empty list is cached for 24 h; there is a docs single-flight race. | 28 |
| M3/M8/M9 | M | NDJSON trailing line without a newline is dropped (wrong finish_reason, 0 tokens). Frames are emitted after the gateway error frame. Line buffers are unbounded, so a hostile upstream can cause OOM. Repro. | 14 |
| M12/M13/U13/U12 | M | Ring rewrite closes `l.f` before a non-atomic `os.WriteFile`; any error leaves logging dead until restart. Oversized records thrash. A torn tail glues onto the next record. Every append over 64 KB re-reads the whole file (72 ms per append on a 45 MB bodies ring). Repro. | 20 |
| U14/U15/M14 | M | `cloneConfig` shares `RoutingRule.Chain` and other slices, and `Normalize` compacts them in place (data race and chain corruption). `Normalize` silently **deletes** accounts and users without an id, and `main.go:129` then saves, losing keys. `LiveConfig.Update` returns the live pointer. Repro. | 19 |
| H7/M10/U25 | M | `RebuildFull` lists the registry before taking `r.mu`, so a stale snapshot can overwrite a cooldown. `Registry.Test` and `Add` read fields outside the lock. Poller fetchers are read without the lock. | 22 |
| M11/U19/L13/U24 | M | The poller is serial, can't be cancelled (Stop blocks up to N×30 s), panics on Start-after-Stop, doesn't de-dup triggers, leaks backoff map entries, and `pollIntervalSec` changes need a restart. | 23 |
| M1 | M | The mirror request runs synchronously **before** the primary (`route.go:411-416`). | 24 |
| P17/P19/P20/P22/L10/L15/L16/L18/L21/L22/M26 | L-M | Small independent defects; see Task 25's table. | 25 |
| tray | M | PCM odd-byte misalignment (`stt/capture/capture.go:186-191`); `micItems` map race (`cmd/goproxy-tray/ptt.go:221-255`); settings save race (`stt/settings/settings.go:140-153`); external commands without timeouts. | 26 |
| L24 | L | Redaction misses JSON `"x-api-key"`, `Authorization: Basic`, lowercase `bearer`, and `sk-ant-…`/`sk-proj-…` (`config/redact.go:11-23`). | 7 |
| U20 | M | Upstream transports have no dial/TLS/idle timeouts and no HTTP/2 health checks (dead connection after sleep means a 600 s hang). | 8 |
| U21/U22/U23 | L-M | Command Code catalog probe never errors, caches empty lists, and is key-blind. The converter drops `tool_choice`, `max_completion_tokens`, `stop`, `top_p` and `response_format`. The Open-Design control fallback key misattributes usage; workspace id is not escaped. | 31 |
| T-tests | H | `internal/admin` tests hit the real network (`buildAdmin` → `upstream.DefaultBaseURL`): 70 s versus 6 s. | 1 |
| T-ci | H | `.github/workflows/ci.yml` can't pass: no gtk/ayatana packages; Windows/macOS builds fail (`internal/tray/tray.go:73`, `vpn/netns.go:227,241`, `stt/keymon`); Go 1.24 pinned; no gofmt/race/lint. `go.mod` is not tidy and `x/crypto` is v0.33.0. | 35 |
| T-docs | M | AGENTS.md describes a Flutter app that was deleted in `2cc4c3a`, "loopback only", "prompts never logged", "encrypted at rest", 2 providers, 9 admin endpoints (there are 33). 18 root-level `.md` files of mixed currency. | 36 |
| T-dead | L | 48 unreachable funcs (`deadcode`); dead package `internal/stt/hotkey`; `freewip`-tagged tests that don't compile; 5 unformatted files; 280 errcheck hits (60 non-test). | 1, 37 |
| S14/S20 | M | The systemd unit rebuilds from the dirty tree on every restart (crash-loop on a compile error), `UMask=0022`, no `StartLimit*`, no hardening. `.gitignore` gaps: `core/goproxyd.pid`, `.commandcode/`, secrets patterns. `goproxy.sh` trusts a header in world-writable `/tmp`. | 39 |
| M16 | M | `?token=` is accepted on **every** admin endpoint (`admin.go:182-185`), and the web UI puts the session token in the SSE URL (`web/web/api.js:132-140`), so it leaks into browser history and logs on a LAN bind. | 5 |
| S18 | L | VPN containers expose an unauthenticated tinyproxy on `127.0.0.1:<random>` (`docker.go:384`; `entrypoint.sh:18-21` allows RFC1918), so any local process can egress through the VPN identity. | 8 |
| P24/L9/L11/L14/L19/M20 | L | Replays lose the provider pin and can forward redacted bodies (`route.go:78,333-345,527`). `SetBodiesMax` closes before reopening (`store.go:199-216`). `RestoreState` trusts `state.json` (`accounts.go:831-847`). No upper bounds on interval/MB settings (`config.go:752-754`). Aging orphan `.stage.*` files and directory scans under a mutex (`aging/state.go`). The SSE subscriber cap is check-then-act (`admin.go:791`). | 25 |

---

## Part B: Operator checklist (HUMAN ONLY; the implementing model must not do these)

These touch live secrets, the live service, or git history. Hand this list to the human at the start.

- [ ] **Rotate the admin token** now: `~/.config/goproxy/admin-token`. A copy is committed in `scripts/goproxy-ctl.sh`.
- [ ] **Decide on LAN exposure.** Until Task 4 is deployed, either set `proxyBind`/`adminBind` back to `127.0.0.1` or set a `proxyToken` and a firewall rule. The proxy currently serves anyone on the network.
- [ ] **Tighten file permissions:**
  ```bash
  chmod 700 ~/.config/goproxy
  chmod 600 ~/.config/goproxy/config.json.bak-20260819-002031 ~/.config/goproxy/goproxyd.log
  ```
  That backup was world-readable and may contain plaintext keys. Rotate any provider keys it contains, then delete it if it isn't needed.
- [ ] **Decide about captured prompts.** `request_bodies.log` holds about 54 MB of full prompts. Turn `captureBodies` off and delete the file unless it is needed.
- [ ] **Rotate the NordVPN password and scrub tracked docs.** Credential literals (a VPN username/password and the old default web password) appear in tracked docs: `VPN_PER_ACCOUNT_REQUIREMENTS.md:7`, `VPN_DOCKER_FACTORY_HANDOVER.md`, `VERIFICATION_REPORT.md:85`. The literal also appears in commit history (`2c5ff20`, `a4377f4`, `4cc58b8`). Task 36 removes the literals from HEAD. Rewriting history (`git filter-repo`) is your call; there is no remote yet, so do it before adding one.
- [ ] **Decide what to do with `stash@{0}` (`wip-muse-spark`):** land it, port parts of it (Task 15 needs `responsesReplyToChat`), or drop it. Also decide on the 4 `//go:build freewip` test files (Task 37).
- [ ] **After each phase, deploy and smoke-test:** `./goproxy.sh build && systemctl --user restart goproxy.service`, then the smoke checks in Task 36's runbook section.

---

## Phase 0: Foundation and the outage

### Task 1: `make check`, gofmt, hermetic tests

Closes: T-tests, part of T-dead (gofmt).

**Files:**
- Modify: `Makefile`
- Modify: `core/internal/admin/admin_test.go` (`buildAdmin`, `buildAdminWithProxy`, `buildAdminWithUsers` and every site that uses `upstream.DefaultBaseURL`; there are 48 sites across packages, find them with `grep -rn DefaultBaseURL core --include=*_test.go`)
- Create: `core/internal/upstream/upstreamtest/fake.go` (test helper package)
- Format: `core/internal/proxy/cache.go`, `core/internal/proxy/response_capture.go`, `core/internal/vision/cache.go`, `core/internal/vpn/docker.go`, `core/internal/vpn/nord.go`

**Interfaces:**
- Produces: `upstreamtest.NewFakeOpenCode(t testing.TB) *httptest.Server`. It serves `GET /v1/models` from `core/testdata/models.json` (and `models_v2.json` once Task 2 adds it, via `?shape=v2` or a second constructor `NewFakeOpenCodeV2`), `GET /docs/go` from `core/testdata/go-docs.html`, and `GET /v1/usage` from `core/testdata/usage.json`. It registers `t.Cleanup(srv.Close)`.
- Produces: the `make check` target used by every later task.

- [ ] **Step 1: Add the Makefile targets.**
  ```make
  TRAY_ENV = PKG_CONFIG_PATH=$(CURDIR)/core/internal/tray/pkgconfig CGO_CFLAGS=-I/tmp/ayatana-compat
  check: fmt-check vet test-race
  fmt-check: ; @test -z "$$(gofmt -l core)" || (gofmt -l core; exit 1)
  vet: ; cd core && $(TRAY_ENV) go vet ./...
  test-race: ; cd core && $(TRAY_ENV) go test -race -count=1 ./...
  test-offline: ; cd core && unshare -rn sh -c 'ip link set lo up && $(TRAY_ENV) go test -count=1 ./...'
  ```
  `test-offline` needs unprivileged user namespaces. If `unshare -rn true` fails on the host, keep the target but note it in the commit body.
- [ ] **Step 2:** run `make fmt-check`. Expected: FAIL listing the 5 files. Then run `gofmt -w` on them and run `make fmt-check` again. Expected: PASS.
- [ ] **Step 3: Write the failing check.**
  ```bash
  cd core && unshare -rn sh -c 'ip link set lo up && go test -count=1 ./internal/admin/'
  ```
  Expected today: it passes but takes 70 s online, or tests fail or slow down offline. Record the time.
- [ ] **Step 4: Implement `upstreamtest.NewFakeOpenCode`** and switch every test that uses `upstream.DefaultBaseURL` to the fake's URL. Set `upstream.DocsURL` to the fake's `/docs/go` with `t.Cleanup` restoring it. Do this in a package-level `TestMain` where tests mutate globals.
- [ ] **Step 5: Verify.** Run `make test-offline` (or the `unshare` command). Expected: all packages PASS, and `internal/admin` takes under 15 s.
- [ ] **Step 6: Verify.** Run `make check`. Expected: PASS (race included).
- [ ] **Step 7: Commit.** `test(core): hermetic upstream fakes, make check, gofmt`.

### Task 2: Tolerant OpenCode catalog decode (production outage fix)

Closes: U1 (minimal part; the full design is in Task 28).

**Files:**
- Modify: `core/internal/upstream/client.go` (`Model.UnmarshalJSON` around lines 52-90; the `Models` / `ModelsForce` decode around lines 160-200)
- Create: `core/testdata/models_v2.json`, `core/testdata/models_v2_bad.json`
- Test: `core/internal/upstream/client_models_v2_test.go`

**Interfaces:**
- Produces: `func decodeModelList(r io.Reader, logf func(string, ...any)) ([]Model, int /*skipped*/, error)`. It errors only when the envelope has no `data` array.
- Produces: `Model` gains `ContextLength int \`json:"context_length,omitempty"\`` and `MaxOutput int \`json:"max_output_tokens,omitempty"\``. These are filled from `limit.context`/`limit.output` (OpenCode) or the flat `context_length` (Open-Design).

- [ ] **Step 1: Create the fixture.**
  - Copy `/tmp/claude-1000/s/201020516176/scratchpad/upstream.json` to `core/testdata/models_v2.json` if it exists.
  - Otherwise run `curl -s https://opencode.ai/zen/go/v1/models > core/testdata/models_v2.json`. This is a public, unauthenticated endpoint and the only external request allowed by this plan.
  - The file must contain `deepseek-v4.1-flash` with `"modalities":{"input":[…"image/png"…]}`.
  - Create `models_v2_bad.json`: valid envelope, 4 entries:
    - one good model `{"id":"ok-1","modalities":{"input":["text"]}}`
    - `{"id":"bad-mod","modalities":42}`
    - a bare `123`
    - `{"object":"model"}` (missing id)
- [ ] **Step 2: Write the failing tests.**
  ```go
  func TestModelsDecodeV2Catalog(t *testing.T) {
      f, _ := os.Open("../../testdata/models_v2.json"); defer f.Close()
      models, skipped, err := decodeModelList(f, t.Logf)
      if err != nil || skipped != 0 { t.Fatalf("err=%v skipped=%d", err, skipped) }
      byID := map[string]Model{}; for _, m := range models { byID[m.ID] = m }
      if !byID["deepseek-v4.1-flash"].Vision { t.Error("deepseek-v4.1-flash must be vision (input has image/*)") }
      if byID["deepseek-v4-pro"].Vision { t.Error("deepseek-v4-pro is text-only") }
      if got := byID["deepseek-v4.1-flash"].ContextLength; got != 1000000 { t.Errorf("context=%d", got) }
      if got := byID["deepseek-v4.1-flash"].MaxOutput; got != 384000 { t.Errorf("maxOutput=%d", got) }
  }
  func TestModelsSkipsBadEntries(t *testing.T) {
      // models_v2_bad.json → no error; kept ids == ["ok-1","bad-mod"] (bad-mod kept with Vision=false); skipped == 2
  }
  func TestModelsLegacyShapes(t *testing.T) {
      // {"vision":true}, {"input_modalities":["image"]}, {"modalities":["image"]} all → Vision==true (existing behaviour preserved)
  }
  ```
- [ ] **Step 3:** run `cd core && go test ./internal/upstream -run 'TestModels(DecodeV2|SkipsBad|Legacy)' -count=1`. Expected: FAIL with `undefined: decodeModelList`.
- [ ] **Step 4: Implement.**
  - `Model.UnmarshalJSON` decodes `modalities` as `json.RawMessage`. Try the object form `{input []string}` first, then `[]string`. Any other shape gives Vision=false and **no error**.
  - Vision is true when any input modality equals `image` or `vision`, or has the prefix `image/`.
  - `decodeModelList` decodes `{"data": []json.RawMessage}`, decodes each item independently, and skips non-objects, missing ids and duplicate ids. It logs one summary line `upstream: models decoded=%d skipped=%d`.
  - `Models`/`ModelsForce` use it. `ModelsForce` must **not** replace a non-empty cache with an empty list.
- [ ] **Step 5:** run the tests from Step 3, then `go test ./internal/upstream ./internal/proxy ./internal/admin -count=1`. Expected: PASS.
- [ ] **Step 6: Add the proxy-level test** in `core/internal/proxy`: `TestHandleModelsSurvivesShapeDrift`. Fake OpenCode serves `models_v2.json`; `GET /v1/models` returns 200 and includes both OpenCode ids and `commandcode/` rows.
- [ ] **Step 7: Commit.** `fix(upstream): tolerate object-shaped modalities; per-entry catalog decode` (body: `Closes U1 (minimal)`).

---

## Phase 1: Security

### Task 3: Secrets out of argv and out of the repo

Closes: S2, S3, L2, part of S9 (password delivery), S19.

**Files:**
- Modify: `core/cmd/goproxyd/main.go` (flag block around lines 70-80; token handling around lines 135-145)
- Create: `core/cmd/goproxyd/secrets.go`, `core/cmd/goproxyd/secrets_test.go`
- Modify: `goproxy.sh` (`get_token` around lines 99-130, `cmd_run` around lines 211-217, start path around lines 264-268), `scripts/goproxy-ctl.sh`, `scripts/open-design-login.sh`

**Interfaces:**
- Produces: `func resolveSecret(name, flagValue, filePath, envName string) (string, source string, err error)`.
  - Precedence: `$CREDENTIALS_DIRECTORY/<name>` (systemd `LoadCredential`), then `filePath`, then `envName` env var, then `flagValue` (deprecated; logs a one-time warning `--<flag> on the command line is visible to all local users; use --<flag>-file`).
  - `source` is one of `credential|file|env|flag|""`.
  - The file is read whole and trimmed of whitespace. If the file's mode allows group or other access, it returns an error.
- New flags: `--admin-token-file`, `--password-file`, `--open-design-control-api-key-file`, `--open-design-api-key-file`.
- Env: `GOPROXY_PASSWORD`, plus the existing `OD_API_TOKEN` and `OD_CONTROL_TOKEN`.
- Credential names: `admin-token`, `config-password`, `od-control-key`, `od-api-key`.
- Stdin token handoff (existing `readTokenFromStdin`) stays as the last fallback for `admin-token`.

- [ ] **Step 1: Write the failing tests.**
  ```go
  func TestResolveSecretFromFile(t *testing.T) {
      p := filepath.Join(t.TempDir(), "tok"); os.WriteFile(p, []byte("tok-test-1\n"), 0o600)
      v, src, err := resolveSecret("admin-token", "", p, "")
      if err != nil || v != "tok-test-1" || src != "file" { t.Fatalf("%q %q %v", v, src, err) }
  }
  func TestResolveSecretRejectsWorldReadableFile(t *testing.T) { /* mode 0644 → err contains "permissions" */ }
  func TestResolveSecretCredentialsDirWins(t *testing.T) { /* t.Setenv("CREDENTIALS_DIRECTORY", dir) with dir/admin-token → src=="credential" even if file+flag given */ }
  func TestResolveSecretFlagIsLastAndWarns(t *testing.T) { /* only flag → src=="flag"; captured log contains "visible to all local users" */ }
  ```
- [ ] **Step 2:** run `cd core && go test ./cmd/goproxyd -run TestResolveSecret -count=1`. Expected: FAIL with `undefined: resolveSecret`.
- [ ] **Step 3: Implement `resolveSecret`** and wire all four secrets through it in `main.go`.
- [ ] **Step 4:** run the Step 2 command again. Expected: PASS.
- [ ] **Step 5: Change `goproxy.sh`.**
  - `get_token` creates the token file under `( umask 077; … )`.
  - Remove the `/dev/zero` fallback: if neither `openssl rand` nor `/dev/urandom` works, fail with an error.
  - Both exec sites pass `--admin-token-file "$TOKEN_FILE"`, and pass `--open-design-control-api-key-file "$DEF_DATA_DIR/open-design-control-key"` only if that file exists.
  - No secret appears in argv.
- [ ] **Step 6: Fix the helper scripts.**
  - In `scripts/goproxy-ctl.sh`, delete the `TOKEN='…'` literal and the absolute `/home/…` paths. Read `${GOPROXY_DATA_DIR:-$HOME/.config/goproxy}/admin-token`. Prefer `systemctl --user` over starting a second daemon (the script currently writes `core/goproxyd.pid`).
  - In `scripts/open-design-login.sh`, print only a masked key (`vela_ctrl_…` plus the last 4 chars). Pass the bearer via `curl -H @<(printf 'Authorization: Bearer %s\n' "$TOKEN")` and pass values to python on stdin.
- [ ] **Step 7: Verify.**
  ```bash
  bash -n goproxy.sh scripts/*.sh
  git grep -nE "TOKEN='[A-Za-z0-9+/=]{20,}'" -- scripts; echo "exit=$?"
  grep -n -- '--admin-token "' goproxy.sh; echo "exit=$?"
  ```
  Expected: syntax OK, and both grep commands print `exit=1` (no matches).
- [ ] **Step 8: Commit.** `security: secrets via files/LoadCredential, never argv; remove committed admin token` (body: `Closes S2 S3 L2 S19`). Then tell the human: "rotate the admin token" (Part B).

### Task 4: Proxy authentication, auth-before-parse, safe binds, Host/Origin guard

Closes: S1, S6, S15, L17; DNS-rebinding/CSRF for both ports.

**Files:**
- Create: `core/internal/netguard/netguard.go`, `core/internal/netguard/netguard_test.go`
- Create: `core/internal/proxy/auth.go`, `core/internal/proxy/auth_test.go`
- Modify: `core/internal/proxy/route.go` (`routeInferencePinned`: authorize **before** `io.ReadAll`; delete the token block at about line 205-216; keep user attribution but take it from the auth result)
- Modify: `core/internal/proxy/proxy.go` (`Handler()`: wrap with the guard; `/v1/models` and provider model lists also require auth when auth is required; `/healthz` stays open)
- Modify: `core/cmd/goproxyd/main.go` (bind selection around lines 383-389)
- Modify: `core/internal/config/config.go` (`ProxyToken` comment at line 186; new `Settings.AllowedHosts []string \`json:"allowedHosts,omitempty"\``)
- Modify: `core/internal/admin/admin.go` (`/api/state` gains `"warnings": []string`), `core/internal/web/web/*.js` (render `warnings` as a banner on the dashboard)

**Interfaces:**
- Produces: `netguard.Guard(next http.Handler, allow func(host string) bool) http.Handler`. Rules:
  1. If `r.Host` (port stripped) is not allowed, return 421.
  2. If an `Origin` header is present and its host is not allowed, return 403.
  3. If `Sec-Fetch-Site == "cross-site"`, return 403.
- Produces: `netguard.AllowLoopbackAnd(extra []string) func(string) bool`. It allows `localhost`, `127.0.0.0/8` and `::1`, plus `extra` (exact hostnames or IP literals, case-insensitive).
- Produces: `func (s *Server) authorize(r *http.Request) (auth authResult, ok bool)` with `type authResult struct{ UserID, UserName string; ViaProxyToken bool }`.
  - Token sources: `Authorization: Bearer` (case-insensitive scheme) or `x-api-key`.
  - The token is accepted if it equals `ProxyToken` (compare SHA-256 digests with `subtle.ConstantTimeCompare`) or `Users.ByToken(tok)` returns an **enabled** user.
  - Auth is **required** when `ProxyToken != ""`, or the users registry has at least one enabled user, or the effective proxy bind is non-loopback.
  - When it is not required, the old behaviour holds (anything is accepted and attribution is best-effort).
  - A rejection writes the existing `writeAuthError` 401 body.
- Produces: `func EffectiveBind(requested string, authConfigured bool) (bind string, warning string)` in `config`.
  - A non-loopback `requested` with `!authConfigured` returns `"127.0.0.1"` and the warning `"proxyBind <x> ignored: LAN access requires proxyToken or at least one enabled API user; listening on 127.0.0.1"`.
  - `main.go` logs the warning at ERROR level and stores it for `/api/state.warnings`.
  - The same function is used for `AdminBind`, with `authConfigured` = "admin credentials are not must-change" (from Task 5; until Task 5 lands, pass `true`).
- **Decision (confirm with HUMAN at review):** fall back to loopback rather than refuse to start. This avoids a systemd crash-loop and stays secure.

- [ ] **Step 1: Write the failing tests** (proxy tests use the harness pattern in `core/internal/proxy/open_design_test.go`: `newODMock`, `New(Options{…})`, `httptest.NewServer(s.Handler())`).
  ```go
  func TestEffectiveProxyBindFallsBackToLoopbackWithoutAuth(t *testing.T) {
      b, w := config.EffectiveBind("0.0.0.0", false)
      if b != "127.0.0.1" || !strings.Contains(w, "requires proxyToken") { t.Fatal(b, w) }
      if b, w := config.EffectiveBind("0.0.0.0", true); b != "0.0.0.0" || w != "" { t.Fatal(b, w) }
      if b, _ := config.EffectiveBind("127.0.0.1", false); b != "127.0.0.1" { t.Fatal(b) }
  }
  func TestProxyRequiresAuthWhenUsersExist(t *testing.T)        // enabled user exists, no bearer → 401, upstream hits == 0
  func TestDisabledUserTokenRejected(t *testing.T)               // disabled user's token → 401
  func TestUserTokenAcceptedWhenProxyTokenSet(t *testing.T)      // proxyToken set AND valid user token → 200, rec.UserID set
  func TestXAPIKeyAccepted(t *testing.T)                         // x-api-key: <proxyToken> on /v1/messages → 200
  func TestProxyTokenCheckedBeforeBodyRead(t *testing.T)         // body is a reader that t.Fatal()s on Read; wrong token → 401
  func TestNoAuthRequiredOnLoopbackWithoutTokenOrUsers(t *testing.T) // back-compat: no token, no users, loopback → 200
  func TestGuardRejectsForeignHost(t *testing.T)                 // Host: evil.example:4880 → 421, upstream hits 0
  func TestGuardRejectsCrossSiteOrigin(t *testing.T)             // Origin: https://evil.example, Content-Type text/plain → 403
  func TestGuardAllowsLoopbackAndConfiguredHost(t *testing.T)    // Host 127.0.0.1:4880, localhost, [::1], and AllowedHosts entry → pass
  func TestStateReportsBindWarning(t *testing.T)                 // admin: warnings slice surfaced in GET /api/state
  ```
- [ ] **Step 2:** run `cd core && go test ./internal/netguard ./internal/proxy ./internal/config ./internal/admin -run 'Effective|RequiresAuth|DisabledUser|UserTokenAccepted|XAPIKey|CheckedBefore|NoAuthRequired|Guard|BindWarning' -count=1`. Expected: FAIL (undefined symbols, then assertion failures).
- [ ] **Step 3: Implement `netguard`.** Wrap the proxy handler and the admin handler in `main.go`, with `allow = netguard.AllowLoopbackAnd(append(settings.AllowedHosts, effectiveBindIPIfNotUnspecified))`.
- [ ] **Step 4: Implement `authorize`** and call it as the **first** statement of `routeInferencePinned` (before `io.ReadAll`). Also call it in `handleModels`/`handleProviderModels` when auth is required. Remove the old check at about `route.go:212`.
- [ ] **Step 5: Implement `config.EffectiveBind`** and use it in `main.go` for both listeners. Plumb the warnings into `admin.Options` as `Warnings []string`, serve them in `/api/state`, and show the banner in the web UI.
- [ ] **Step 6:** rerun Step 2, then `make check`. Expected: PASS.
- [ ] **Step 7: Commit.** `security(proxy): mandatory auth on LAN, auth before parse, Host/Origin guard` (body: `Closes S1 S6 S15 L17`).

### Task 5: Admin login hardening

Closes: C1/S16/U6, H4/S5, L23 (session invalidation), M16, the username timing oracle.

**Files:**
- Modify: `core/internal/config/credentials.go` (`EnsureAdminAuth` around lines 46-80), `core/internal/config/config.go` (`AdminAuth` gains `MustChange bool \`json:"mustChange,omitempty"\``)
- Modify: `core/internal/admin/session.go` (`handleLogin` at line 157, `recordFail` at line 104, `handleChangePassword` at line 332, the lock map, the session map), `core/internal/admin/admin.go` (`auth()` around lines 180-193)
- Modify: `core/cmd/goproxyd/main.go` (comment at lines 122-124 must match the behaviour)
- Test: `core/internal/config/credentials_test.go`, `core/internal/admin/session_hardening_test.go`

**Interfaces:**
- `EnsureAdminAuth(dataDir string) error`:
  - Missing file: generate a 24-char password from `crypto/rand` (alphabet `A-Za-z0-9`), write `{"username":"admin","password":…}` with 0600, set `MustChange=true`, and log only `admin credentials written to <path>`.
  - Existing file whose password verifies as `admin`: set `MustChange=true`.
  - Otherwise: unchanged.
- Sessions become `map[string]sessionInfo` with `type sessionInfo struct{ exp, lastSeen time.Time; mustChange bool }`.
  - Idle timeout is 2 h; absolute TTL stays 24 h.
- `auth()`: a session with `mustChange` gets 403 `{"error":"password change required"}` on everything except `POST /api/auth/change-password`, `POST /api/auth/logout` and `GET /api/auth/session`.
  - The bearer admin token, used by the sidecar and scripts, is unaffected.
- Lockout:
  - Keys are `ip:<remoteIP>` and `user:<lowercased username>`. Lock after 5 failures within 15 min for 15 min, on either key.
  - The `locks` map is capped at 10,000 entries; when full, evict the oldest. Entries are pruned when older than 1 h.
  - `VerifyPassword` is guarded by a `chan struct{}` semaphore of size 2. If no slot is free within 2 s, return 429.
  - A wrong username still runs `VerifyPassword` against a fixed dummy hash.
- Change-password:
  - Revokes every other session (`destroyAllExcept(keep string)`).
  - Clears `MustChange` and persists.
  - Rejects a new password shorter than 12 characters or equal to `admin`.
- **M16:** `auth()` reads credentials from the `Authorization` header only; `?token=` is rejected everywhere.
  - SSE uses a ticket: `POST /api/auth/sse-ticket` returns `{"ticket": <32 random bytes, base64url>}`, valid for 60 s and single use (`mintTicket() string`, `redeemTicket(string) bool`).
  - `GET /api/events?ticket=…` accepts only a ticket.
  - Update `core/internal/web/web/api.js` to fetch a ticket before opening the `EventSource`.

- [ ] **Step 1: Write the failing tests.**
  ```go
  func TestEnsureAdminAuthGeneratesRandomPassword(t *testing.T) // two temp dirs → passwords differ, len==24, != "admin", file mode 0600, MustChange true
  func TestExistingDefaultPasswordForcedToChange(t *testing.T)  // pre-existing file {"username":"admin","password":"admin"} → MustChange true
  func TestExistingCustomPasswordNotForcedToChange(t *testing.T) // pre-existing custom password → MustChange false   (Review Focus #1)
  func TestMustChangeSessionBlocked(t *testing.T)              // login → GET /api/state 403; change-password 200; GET /api/state 200
  func TestLoginLockoutWithoutCookie(t *testing.T)            // 5 cookieless bad logins from same IP → 6th is 429 even with correct password
  func TestLoginLockoutPerUsernameAcrossIPs(t *testing.T)     // 5 bad logins for "admin" from 5 IPs (X-Forwarded-For ignored; set r.RemoteAddr) → locked
  func TestLoginLockMapBounded(t *testing.T)                  // 20k distinct IPs → len(locks) <= 10000
  func TestLoginArgonConcurrencyBounded(t *testing.T)          // 50 parallel logins → observed in-flight VerifyPassword <= 2 (inject a counting verifier via a package var)
  func TestChangePasswordRevokesOtherSessions(t *testing.T)    // sessions A,B; change via A → B gets 401, A still 200
  func TestAuthRejectsQueryToken(t *testing.T)                // GET /api/state?token=<admin token> → 401
  func TestSSETicketSingleUse(t *testing.T)                   // ticket works once; second use 401; expired after 60s (injected clock)
  ```
- [ ] **Step 2:** run `cd core && go test ./internal/config ./internal/admin -run 'EnsureAdminAuth|ForcedToChange|MustChange|Lockout|LockMap|ArgonConcurrency|RevokesOther' -count=1`. Expected: FAIL.
- [ ] **Step 3:** implement as specified above. To make the concurrency test possible, add `var verifyPassword = config.VerifyPassword` in `session.go`.
- [ ] **Step 4:** in the web UI (`core/internal/web/web/*.js`), on a 403 `password change required`, route to the change-password view.
- [ ] **Step 5:** pass `authConfigured = !MustChange` into `config.EffectiveBind` for `AdminBind` (from Task 4).
- [ ] **Step 6:** rerun Step 2, then `make check`. Expected: PASS.
- [ ] **Step 7: Commit.** `security(admin): random first-run password, enforced change, robust lockout, SSE tickets` (body: `Closes C1 S16 U6 H4 S5 L23 M16`).

### Task 6: Settings, import, mirror, webhook and VPN-config validation

Closes: M21, M17/S7, S10, H2, L22 (webhook 4xx), S11.

**Files:**
- Create: `core/internal/admin/settings_patch.go`, `core/internal/admin/importexport.go` (move `handleExportConfig`/`handleImportConfig` here), plus tests
- Modify: `core/internal/admin/admin.go` (`handleSettings` around lines 1354-1407; import around line 2109)
- Modify: `core/internal/config/config.go` (`Validate` around line 732: mirror endpoint, account ID charset, OVPN directives)
- Modify: `core/internal/notify/webhook.go` (dial around lines 184-202; retry around lines 253-262)
- Modify: `core/internal/vpn/docker.go` (`vpnDir` confinement around line 342; `--script-security 1` on the openvpn command line, around line 385 or in `entrypoint.sh`)

**Interfaces:**
- `func applySettingsPatch(cur config.Settings, patch map[string]json.RawMessage) (next config.Settings, restartRequired []string, err error)`:
  - Omitted key: keep the current value.
  - JSON `null`: reset to the default, and **clear** secrets (`proxyToken`, `webhookSecret`).
  - Changing `proxyBind`/`adminBind` to non-loopback requires `"confirmLanBind": true` in the patch, plus (for proxyBind) a non-empty effective proxyToken or at least one enabled user. Otherwise return a 400 with a message.
  - `restartRequired` lists changed bind/port keys, and the response JSON includes it.
- `func mergeImported(cur, in *config.Config, replaceAdminAuth bool) *config.Config`:
  - Blank secrets in `in` (`ProxyToken`, `WebhookSecret`, `GlobalVPN.AuthPass`, per-account VPN creds, account keys when exported without keys) keep `cur`'s values.
  - User `TokenHash` is restored by user ID.
  - `AdminAuth` is replaced only when `replaceAdminAuth`.
  - Export includes `Groups` and a redacted VPN block.
- `func ValidateMirrorEndpoint(raw string) error`. Allowed: empty; otherwise `https` scheme, no userinfo, and the host equal to the host of a configured provider base URL (`opencode.ai`, `api.commandcode.ai`, the Open-Design base host). Called from `Validate`.
- Account IDs must match `^[A-Za-z0-9_-]{1,64}$`. Existing generated IDs (`acct-416793`, `od1`) already match. `Normalize` assigns a new ID to invalid ones **and keeps the account** (see Task 19 for the ID rules).
- `func ValidateOVPN(cfg string) error` rejects these directives (case-insensitive, at line start after trimming): `up`, `down`, `route-up`, `route-pre-down`, `ipchange`, `tls-verify`, `auth-user-pass-verify`, `learn-address`, `client-connect`, `client-disconnect`, `plugin`, and `script-security` with a value greater than 1.
- `vpn.dirFor(base, id string) (string, error)` returns an error if `filepath.Rel(base, joined)` starts with `..`.
- Webhook:
  - `newWebhookClient(lookup func(context.Context, string) ([]net.IPAddr, error), dial func(context.Context, string, string) (net.Conn, error)) *http.Client` dials the **vetted IP literal**.
  - Also block `100.64.0.0/10` and `fd00:ec2::254`.
  - Retry only on 408, 425, 429 and ≥500.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestSettingsPatchKeepsOmitted              // patch {"pollIntervalSec":30} keeps proxyToken
  TestSettingsPatchNullClearsProxyToken      // {"proxyToken":null} → ""
  TestSettingsRejectsLanBindWithoutConfirm   // {"adminBind":"0.0.0.0"} → 400; with confirmLanBind:true → 200 + restartRequired ["adminBind"]
  TestImportRoundTripPreservesSecretsUsersGroups // export?keys=1 → import → proxyToken, webhookSecret, groups, user TokenHash unchanged
  TestImportIgnoresAdminAuthWithoutFlag
  TestValidateRejectsMirrorEndpointHTTPOrForeignHost // "http://opencode.ai", "https://evil.example", "https://u:p@opencode.ai" → error; "https://opencode.ai/zen/go" → nil
  TestWebhookDialPinsVettedIP                // lookup returns 93.184.216.34 then 169.254.169.254 → lookup called once, dial addr "93.184.216.34:80"
  TestWebhookBlocksCGNATAndIPv6Metadata
  TestWebhookNoRetryOn4xx                    // 400 → hits == 1
  TestValidateRejectsOVPNScriptDirectives    // "up /bin/sh", "script-security 2", "plugin x.so" → error; "script-security 1" ok
  TestValidateRejectsAccountIDTraversal      // "../../x" → error
  TestDockerVPNDirConfinedToBase
  ```
- [ ] **Step 2:** run them per package (`./internal/admin`, `./internal/config`, `./internal/notify`, `./internal/vpn`). Expected: FAIL.
- [ ] **Step 3:** implement as specified. Update the settings form in the web UI to send only changed keys and to show a confirm dialog for LAN binds.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `security(admin): patch-style settings, lossless import, validate mirror/webhook/ovpn/ids` (body: `Closes M21 M17 S7 S10 H2 L22 S11`).

### Task 7: Prompt-capture privacy and redaction

Closes: S4, L24.

**Files:**
- Modify: `core/internal/store/store.go` (prune scheduling; `AppendBody` at line 232), `core/internal/proxy/route.go` (capture block around lines 330-345), `core/internal/config/redact.go` (lines 11-23), `core/internal/admin/admin.go` (settings handling), `core/cmd/goproxyd/main.go` (start the prune ticker; fix the comment at line 21), README.md line 152 (and AGENTS.md, deferred to Task 36)

**Interfaces:**
- `func (s *Store) StartRetention(ctx context.Context, every time.Duration)` prunes both rings on a ticker. `main.go` uses `every = 1h`.
- `func (s *Store) PurgeBodies() error` truncates `request_bodies.log` atomically (temp file + rename).
- Effective redaction is `RedactEnabled || CaptureBodies`: capturing implies redaction, so stored bodies are always redacted.
- Turning `captureBodies` from true to false in the settings patch calls `PurgeBodies`.
- New setting `bodiesRetentionHours int` (default 24, max 720). It applies to the bodies ring only.
- Redaction patterns add:
  - case-insensitive `authorization: (bearer|basic) …`
  - JSON `"(x-api-key|authorization|api[_-]?key)"\s*:\s*"[^"]+"`
  - `sk-[A-Za-z0-9_-]{20,}`, `sk-ant-…`, `sk-proj-…`
  - `vela_ctrl_[A-Za-z0-9]+`, `sk-amr-[A-Za-z0-9]+`

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestBodiesPrunedWithoutAppends          // inject clock; old records; no appends; run retention once → file has 0 old records
  TestDisableCaptureBodiesPurgesLog       // PUT settings captureBodies false → file size 0
  TestCaptureImpliesRedaction             // CaptureBodies true, RedactEnabled false, body has "sk-test-AAAAAAAAAAAAAAAAAAAAAA" → stored body has "[REDACTED]"
  TestRedactCoversJSONHeadersAndPrefixedKeys // inputs: `"x-api-key": "abc123def"`, "Authorization: Basic Zm9vOmJhcg==", "bearer xyz", "sk-ant-api03-xxxxxxxxxxxxxxxxxxxx", "sk-proj-xxxxxxxxxxxxxxxxxxxx" → none survive
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement. Correct the "never logged" claims in `main.go:21` and `README.md:152` to: "Request bodies are only stored when *Capture request bodies* is enabled; stored bodies are always redacted and kept for `bodiesRetentionHours`."
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `security(store): scheduled retention, purge on disable, capture implies redaction` (body: `Closes S4 L24`).

### Task 8: VPN egress fails closed; reusable transports with timeouts

Closes: P5/S12, P6/S8, U20, S18, the mirror bypassing the VPN.

**Files:**
- Create: `core/internal/proxy/transport.go`, `core/internal/proxy/transport_test.go`
- Modify: `core/internal/proxy/route.go` (`doWithVPNForAccount` at line 1308 and its helpers around lines 1308-1380; `forwardToAccount` around lines 650-730 must send through the same function)
- Modify: `core/internal/upstream/client.go`, `command.go`, `open_design.go` (transport construction)
- Modify: `core/internal/vpn/docker.go` (`ProxyURLForAccount` around lines 653-668: use cached health, not a per-request `docker inspect`), `core/internal/vpn/entrypoint.sh` (exit 1 if `tun0` isn't up within 30 s; container iptables: OUTPUT only via `tun0`, except to the VPN remote)

**Interfaces:**
- `upstream.NewTransport() *http.Transport` clones `http.DefaultTransport.(*http.Transport)` and sets:
  - `ResponseHeaderTimeout = 600s`
  - `IdleConnTimeout = 90s`
  - `TLSHandshakeTimeout = 10s`
  - dialer `Timeout = 10s`, `KeepAlive = 30s`
  - `ForceAttemptHTTP2 = true`
  - HTTP/2 health checks: `t.HTTP2 = &http.HTTP2Config{ReadIdleTimeout: 30 * time.Second, PingTimeout: 15 * time.Second}`. That needs Go ≥ 1.24, which go.mod has.
  
  All three provider clients use it.
- `type transportCache struct{ mu sync.Mutex; m map[string]*http.Client }`:
  - `func (c *transportCache) get(key string, mk func() *http.Transport) *http.Client`
  - The key is `accountID|proxyURL` or `accountID|netns`.
  - `func (c *transportCache) invalidate(accountID string)` calls `CloseIdleConnections()` and deletes. It is called when an account's VPN config changes (hook into the existing VPN sync path).
- `func (s *Server) send(req *http.Request, acct *accounts.Account) (*http.Response, error)` is the **only** outbound send.
  - If the account (or the global VPN) requires a VPN and it is unavailable or the proxy dial fails, it returns `errEgressUnavailable` and **never** goes direct.
  - `forwardWithRetryMethod` treats `errEgressUnavailable` as "fail over to the next account without counting a class retry".
- The mirror path uses `send`.
- **S18:** each VPN container's tinyproxy requires Basic auth with a per-container random secret.
  - The secret is generated at container create and stored 0600 in the account's VPN dir.
  - Configure it with `BasicAuth goproxy <secret>` in the generated tinyproxy config.
  - The proxy URL handed to `send` carries it as userinfo (`http://goproxy:<secret>@127.0.0.1:<port>`).
  - Never log that URL. Use a `redactURL(u *url.URL) string` helper for any log line.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestVPNProxyURLCarriesCredentialsButLogsRedacted // ProxyURLForAccount has userinfo; redactURL output has "xxxxx" in place of the secret
  TestVPNProxyFailureDoesNotGoDirect    // VPN proxy points at a closed port → direct upstream stub hits == 0; client gets next-account result or 502 naming egress
  TestVPNProxyTransportReused           // 50 requests through stub CONNECT proxy → goroutine delta <= 5 after CloseIdleConnections; server ConnState new-conn count == 1
  TestMirrorUsesAccountEgress           // mirror account with VPN → request observed at the stub proxy, not direct
  TestTransportsHaveTimeouts            // each provider client's transport: TLSHandshakeTimeout, IdleConnTimeout, HTTP2.ReadIdleTimeout > 0
  ```
- [ ] **Step 2:** run `cd core && go test ./internal/proxy ./internal/upstream -run 'VPN|Mirror(Uses)|TransportsHaveTimeouts' -count=1`. Expected: FAIL.
- [ ] **Step 3:** implement. Delete the "falling back to direct" branch entirely.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `security(vpn): fail closed, single send path, cached transports with timeouts` (body: `Closes P5 S12 P6 S8 U20 S18`).

### Task 9: Data at rest

Closes: S9 (perms), M15, L3, L4, L5.

**Files:**
- Modify: `core/internal/config/crypto.go` (`argonTime` at line 20, envelope struct, Marshal/Unmarshal around lines 80-125), `core/cmd/goproxyd/main.go` (startup permission check)
- Test: `core/internal/config/crypto_test.go`, `core/cmd/goproxyd/perms_test.go`

**Interfaces:**
- Envelope v2: `{"v":2,"kdf":"argon2id","t":3,"m":65536,"p":<threads>,"salt":…,"nonce":…,"ct":…}`. GCM AAD = the canonical bytes of `v|kdf|t|m|p|salt`.
- v1 (no `v`, or `v==1`) decodes with the legacy `t=1` and no AAD. Re-saving always writes v2.
- Unmarshal rejects an unknown `v`, a salt shorter than 16 bytes, and `t<1`/`m<8192`.
- Derived keys are zeroed with `clear(key)` after use.
- `func checkDataDirPerms(dir string, logf func(string, ...any)) error`:
  - `chmod 0700` the dir.
  - Log a WARN for every regular file in it with mode `&0o077 != 0`. Do **not** chmod files the daemon didn't create (the human handles those).
- Plaintext mode stays allowed (back-compat) but logs one WARN at startup: `config is stored in plaintext; set --password-file or LoadCredential config-password to encrypt`. `--password-file` comes from Task 3.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestMarshalRecordsArgonParams          // v==2, t==3, m==65536
  TestUnmarshalLegacyEnvelopeNoParams    // fixture produced by the pre-change code (generate in-test with t=1, no AAD helper) decodes
  TestUnmarshalRejectsBadVersion
  TestUnmarshalRejectsShortSalt
  TestEnvelopeAADBindsParams             // flip t in JSON → decrypt fails
  TestStartupTightensDataDirTo0700       // dir 0755 → 0700; warn logged for a 0644 file
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `security(config): versioned argon2id envelope with AAD; data-dir permission check` (body: `Closes M15 L3 L4 L5 S9`).

---

## Phase 2: Correctness

### Task 10: Failover eligibility, client cancellation, transport-retry scope

Closes: P1, P14.

**Files:**
- Modify: `core/internal/proxy/route.go` (`forwardWithRetryMethod` at line 824; the loop at about lines 860-1010; `forwardWithTransportRetry` at line 1049)
- Test: `core/internal/proxy/failover_eligibility_test.go`

**Interfaces:**
- `func eligibleForFailover(a accounts.Account, now time.Time) bool` returns false if `!a.Enabled`, `a.Invalid`, or `now.Before(a.CooldownUntil)`.
  - Over-threshold "soft" accounts stay eligible; their order comes from the router.
- The failover loop skips ineligible candidates **except the router's first pick**. The first pick was already chosen by the router; keep it even if it is soft-eligible.
- If `ctx.Err() != nil` before or after an attempt, return immediately:
  - status `499`, `rec.Error = "client canceled"`
  - no failover, no cooldown, no 502 write (the client is gone)
- `forwardWithTransportRetry` retries the same account only for dial-phase errors: `errors.As(err, &opErr) && opErr.Op == "dial"`, or `syscall.ECONNREFUSED`. Maximum 2 retries, as today.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestFailoverSkipsDisabledAccount     // A returns GoUsageLimitError 429, B Enabled:false, C ok → C serves; B hits == 0
  TestFailoverSkipsInvalidAccount
  TestFailoverSkipsCooledDownAccount
  TestCanceledClientDoesNotFailOver    // cancel ctx while A's stub blocks → status 499 recorded, B and C hits == 0 (Review Focus #3)
  TestTransportRetryOnlyOnDialErrors   // stub returns after headers then RST → no same-account retry (hits == 1); closed port → 3 dial attempts
  ```
- [ ] **Step 2:** run. Expected: FAIL. (`TestFailoverSkipsDisabledAccount` returns 200 from B today.)
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test -race ./internal/proxy ./internal/router -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): failover only to eligible accounts; stop on client cancel; retry dial errors only` (body: `Closes P1 P14`).

### Task 11: Context guard: no panic, non-Latin-aware estimate

Closes: P16, P21.

**Files:**
- Modify: `core/internal/proxy/context_guard.go` (`enforceChatContextLimit` at line 250, slicing around lines 296-316; `enforceResponsesContextLimit` at line 525, around line 580; token estimate around lines 49-81)
- Test: `core/internal/proxy/context_guard_edge_test.go`

**Interfaces:**
- Both enforce functions return `(nil, nil, &contextOverflow{…, SingleTurn: true})` when `len(units)==0` and the pinned/instructions part alone exceeds the budget. Never slice with a negative bound.
- `func estimateTextTokens(s string) int` returns `max(len(s)/4, utf8.RuneCountInString(nonASCII(s))*2/3 + asciiBytes/4)`. Concretely: count ASCII bytes and non-ASCII runes separately, ASCII at 4 bytes per token and non-ASCII at 1.5 runes per token, rounded up. Use it wherever message content is estimated.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestGuardNoPanicOnlyHugeSystemMessage        // chat: single system msg > limit → overflow returned, no panic
  TestGuardNoPanicResponsesHugeInstructions    // responses: instructions > limit, input:[] → overflow, no panic
  TestGuardTruncatesNonLatinNearLimit          // model with limit 100k; 60 Armenian messages each ~3k runes (≈2k tok each by new estimate) → truncated (old estimate wouldn't)  (Review Focus #4)
  ```
- [ ] **Step 2:** run. Expected: FAIL with `slice bounds out of range [:-1]` (a panic) on the first two.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test ./internal/proxy -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): context guard never panics; rune-aware estimate` (body: `Closes P16 P21`).

### Task 12: Chat sanitizer keeps its fixes

Closes: P9.

**Files:**
- Modify: `core/internal/proxy/route.go` (`sanitizeChatBody` at line 2725, `messagesEqual` at line 2747 (delete it), `sanitizeChatMessages` at line 2889 and its helpers `normalizeAssistantToolCall` and the tool-message normalization)
- Test: `core/internal/proxy/sanitize_changed_test.go`

**Interfaces:**
- `func sanitizeChatMessages(msgs []any, model string) (out []any, changed bool)`. `changed` is true if **any** mutation, merge, drop or synthesis happened. `messagesEqual` is removed.

- [ ] **Step 1: Write the failing test.**
  ```go
  func TestSanitizeNormalizationOnlyIsApplied(t *testing.T) {
      in := `{"model":"glm-5.3","messages":[{"role":"user","content":"x"},
        {"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":""}}]},
        {"role":"tool","toolCallId":"c1","content":null}]}`
      out, changed := sanitizeChatBody([]byte(in), "glm-5.3")
      if !changed { t.Fatal("normalization was discarded") }
      for _, want := range []string{`"arguments":"{}"`, `"tool_call_id":"c1"`, `"content":""`} {
          if !bytes.Contains(out, []byte(want)) { t.Errorf("missing %s in %s", want, out) }
      }
  }
  ```
- [ ] **Step 2:** run. Expected: FAIL `normalization was discarded`.
- [ ] **Step 3:** implement. Update every caller of `sanitizeChatMessages` (including `context_guard.go`).
- [ ] **Step 4:** rerun, then `go test ./internal/proxy -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): sanitizer reports in-place normalizations` (body: `Closes P9`).

### Task 13: Routing paths: legacy no-`/v1`, no catch-all forwarding, real methods

Closes: P10, M6, S17.

**Files:**
- Modify: `core/internal/proxy/proxy.go` (`Handler()` route table around lines 180-216; `handleProviderInference` at line 275), `core/internal/proxy/route.go` (`forwardWithRetry` hard-codes POST around lines 818-820)
- Test: `core/internal/proxy/routes_table_test.go`

**Interfaces:**
- `handleProviderInference` normalizes the path: `if !strings.HasPrefix(path, "/v1/") { path = "/v1" + path }`.
- The `/` catch-all returns `404 {"error":{"type":"not_found","message":"unknown path"}}`.
  - Keep explicit routes for `/v1/usage` (GET, OpenCode, forwarded with method GET), `/healthz`, `/skills`, `/skill.md` and `/llms.txt`.
  - **Before deleting the catch-all,** grep `core/internal/web/web/*.js`, `README.md`, `core/RUNBOOK.md` and `.opencode/` for other proxied paths, and register any that are actually used.
- Inference routes accept POST only, otherwise 405 with `Allow: POST`. The method is threaded through `forwardWithRetryMethod` (it already takes `method`; remove the hard-coded value at the call site).

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestLegacyNoV1ProviderRoutes  // table: {opencode-go, commandcode, open-design} × {chat/completions, responses, messages} → upstream path has /v1 prefix (or is translated for CC), sanitizer ran
  TestUnknownPathNotForwarded   // GET /zen-internal/x → 404; upstream hits == 0
  TestInferenceRejectsGET       // GET /v1/chat/completions → 405
  TestUsageForwardedAsGET       // GET /v1/usage → upstream saw method GET
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test ./internal/proxy -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): normalize legacy provider paths; 404 unknown paths; honour methods` (body: `Closes P10 M6 S17`).

### Task 14: Stream integrity (truncation, trailing lines, post-error frames, line caps)

Closes: P3, M3, M8, M9.

**Files:**
- Modify: `core/internal/proxy/route.go` (`lineScanner.scan` around lines 1899-1924; `commandToSSEReader.Read`/`ingest`/`drain` around lines 1704-1816), `core/internal/proxy/chat_responses.go` (`translateChatStreamToResponses`, around `chatFinishToStatus` at line 713), `core/internal/upstream/convert.go` (`CommandStreamConverter.FeedLine`/`emitEvent` around lines 779-791), `core/internal/upstream/command.go` (`commandLineScanner.scan` around lines 686-711)
- Test: `core/internal/proxy/stream_integrity_test.go`, `core/internal/upstream/command_stream_cap_test.go`

**Interfaces:**
- `const maxNDJSONLine = 16 << 20`, shared via `upstream.MaxStreamLine`.
- `func (s *lineScanner) scan(r io.Reader, fn func(line []byte) bool) (stopped bool, err error)`. On EOF or error it passes any non-empty trailing partial line to `fn` before returning. A line longer than `maxNDJSONLine` returns `errLineTooLong`.
- `translateChatStreamToResponses`:
  - If the upstream read failed, or EOF arrived with no `finish_reason` and no `[DONE]`, emit `response.failed` with `error.code="upstream_stream_truncated"`, and mark open function-call items `"status":"incomplete"`.
  - Never emit `response.completed` in that case.
- `commandToSSEReader` checks `r.errMsg != ""` at the top of `Read` and of `ingest`, then drains. `FeedLine` returns nil once `finished`. On a line-cap overflow it emits one error frame containing `exceeds 16 MiB` and then EOF.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestTruncatedChatStreamReportedFailed       // reader yields 2 content deltas + partial tool args then returns io.ErrUnexpectedEOF → output has "response.failed", no "response.completed"
  TestAssembleCommandTrailingLineNoNewline    // final finish line without \n → finish_reason "length", Input==11, Output==7
  TestCommandToSSEReaderNoFramesAfterError    // writes: text-delta a | error boom | text-delta AFTER → no "AFTER"; exactly one error frame; EOF within 1s
  TestCommandToSSEReaderLineCap               // endless "x" without newline → error frame contains "exceeds"; heap growth < 64MB (runtime.ReadMemStats)
  TestCommandLineScannerLineCap               // upstream package equivalent
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test -race ./internal/proxy ./internal/upstream -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): surface truncated streams, keep trailing lines, cap NDJSON lines` (body: `Closes P3 M3 M8 M9`).

### Task 15: Protocol translation fixes

Closes: P2, P4, P11, P18 (ordering), U5.

**Files:**
- Modify: `core/internal/proxy/route.go` (`serveInference` muse-spark block around lines 92-102 and the bump around lines 158-190; `finishSuccess` around lines 842-858; `chatToResponses` at line 2135; `responsesToChat` at line 2354)
- Create: `core/internal/proxy/responses_to_chat_reply.go` (port `responsesReplyToChat` / streaming conversion from `stash@{0}`; inspect with `git stash show -p stash@{0} -- core/internal/proxy/`. **HUMAN:** confirm Part B's stash decision first. If the stash is dropped, implement fresh to the same interface.)
- Modify: `core/internal/upstream/convert.go` (`CommandStreamConverter` tool-call index around lines 811-816), `core/internal/vision/bridge.go` (`hasImage` around line 754, to understand `input_image`)
- Test: `core/internal/proxy/translation_roundtrip_test.go`, `core/internal/upstream/convert_toolindex_test.go`

**Interfaces:**
- `serveInference` sets `translatedToResponses = true` when it converts chat→responses. `finishSuccess` then calls `pipeResponsesAsChat(w http.ResponseWriter, resp *http.Response, streaming bool, model string) store.Tokens`:
  - Non-streaming: a `chat.completion` body.
  - Streaming: `chat.completion.chunk` frames plus a terminal `data: [DONE]`.
- `chatToResponses`:
  - Maps `reasoning_effort` to `reasoning.effort`.
  - Maps chat `tool_choice` (`"auto"|"none"|"required"|{type:function,function:{name}}`) to the responses shape (`{type:"function",name}`).
  - Maps `max_tokens`/`max_completion_tokens` to `max_output_tokens`.
  - Deletes `stream_options`.
- `responsesToChat`:
  - With `stream:true`, sets `stream_options: {"include_usage": true}`.
  - Maps `input_image{image_url|url}` to `{type:"image_url", image_url:{url}}` (content becomes an array when any non-text part is present).
  - Maps `reasoning.effort` to `reasoning_effort`.
  - Drops `text`.
- `vision.hasImage` also recognizes the Responses `input[].content[].type=="input_image"`.
- The muse-spark output adjustment moves **before** the context guard, and only fills `max_output_tokens` when it is absent. Task 29 replaces it with the catalog clamp.
- `CommandStreamConverter` gains `nextToolIndex int`. Each new tool-call id gets the next index; ids are preserved.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestMuseSparkChatClientGetsChatShape          // non-streaming: body has "choices", not "object":"response"
  TestMuseSparkChatClientStreamingGetsChunks    // frames have "object":"chat.completion.chunk", ends with [DONE]
  TestChatToResponsesMapsEffortToolChoiceMaxTokens
  TestResponsesToChatStreamingRequestsUsage     // out["stream_options"].include_usage == true
  TestResponsesToChatKeepsImages                // input_image → image_url part present
  TestResponsesToChatMapsReasoningEffort
  TestMuseSparkBumpBeforeGuardAndRespectsClient // explicit max_output_tokens 32000 stays 32000
  TestCommandStreamParallelToolCallIndexes      // two tool-call lines → indexes [0,1], ids preserved
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test -race ./internal/proxy ./internal/upstream ./internal/vision -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): reverse-translate muse-spark replies; carry usage/images/effort; CC tool indexes` (body: `Closes P2 P4 P11 P18 U5`).

### Task 16: Usage accounting completeness

Closes: H8, P23.

**Files:**
- Modify: `core/internal/proxy/route.go` (`sniffReader` around lines 1935-1958), `core/internal/proxy/usage.go` (`parseUsageTokens` at line 19)
- Test: `core/internal/proxy/usage_sniff_test.go`

**Interfaces:**
- `sniffReader` keeps the first 64 KiB, a 64 KiB tail and a byte count, and parses **once** at EOF (not on every `Read`). There is no 256-byte minimum.
- `func parseTailUsage(tail []byte) (store.Tokens, bool)` decodes the object starting at the last `"usage":` occurrence. It is used for non-SSE bodies over 64 KiB.
- `parseUsageTokens` also reads `message.usage` (Anthropic `message_start`) and merges it with `message_delta`: input from start, output from delta.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestSniffReaderNonStreamingOver64KB  // 70KB chat.completion with usage {prompt_tokens:5, completion_tokens:9} → Input==5, Output==9
  TestSniffReaderTinyBody              // 109-byte body with usage completion_tokens 1 → Output==1
  TestAnthropicMessageStartUsageCounted // real message_start(input_tokens 42) + message_delta(output_tokens 7) → Input==42, Output==7
  ```
- [ ] **Step 2:** run. Expected: FAIL (0 tokens).
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test ./internal/proxy -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): complete usage sniffing (large, tiny, anthropic start)` (body: `Closes H8 P23`).

### Task 17: Cooldown semantics

Closes: P15, U16, U17.

**Files:**
- Modify: `core/internal/proxy/route.go` (rate-limit harvest around line 1033; usage-limit handling around lines 940-951), `core/internal/upstream/errors.go` (Command Code 429 classification around lines 228-239), `core/internal/quota/quota.go` (`HardLimited` around lines 118-125, `MarkWindowRateLimited` around lines 170-180), `core/internal/store/store.go` (`StateAccount` around lines 53-65), `core/cmd/goproxyd/main.go` (state save/restore around lines 212-216 and 653-656), `core/internal/accounts/accounts.go` (`MarkCooldown` at line 568)
- Test: `core/internal/quota/window_expiry_test.go`, `core/internal/proxy/ratelimit_harvest_test.go`, `core/internal/upstream/errors_cc429_test.go`, `core/cmd/goproxyd/state_roundtrip_test.go`

**Interfaces:**
- `func (w Window) EffectiveAt(now time.Time) Window`: if `!w.ResetsAt.IsZero() && !now.Before(w.ResetsAt)`, it returns the window with `Status="ok"` and `Percent=0`. `HardLimited`, `MaxPercent`, `Classify` and the router's eligibility use it with `time.Now()`.
- `func (u Usage) ResetFor(name WindowName) time.Time`.
- Rate-limit header harvest (`x-ratelimit-remaining-*: 0`) calls `MarkCooldown(acctID, reset, "")` (empty window name means a transient cooldown, no window mutation) followed by `Poller.Trigger(acctID)`.
- Command Code 429 **without** credit or limit language in the body maps to `Type="RateLimitError"`, `Cause="rate_limit"`, a cooldown of `Retry-After` or 30 s, and no window mark.
- Usage-limit errors use `ResetFor(<named window>)`, not `EarliestReset`.
- `store.StateAccount` gains `CooldownManual bool \`json:"cooldownManual,omitempty"\`` and `CooldownLimit string \`json:"cooldownLimit,omitempty"\``. Both are saved and restored.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestHardLimitedIgnoresExpiredWindow
  TestUsageResetForNamedWindow
  TestHarvestRPMExhaustionDoesNotHardLimit   // after the reset passes, Router.Pick returns the account; Quota.Rolling.Percent unchanged
  TestParseCommand429WithoutCreditsIsRateLimit
  TestStateRoundTripKeepsManualCooldown
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test -race ./internal/quota ./internal/proxy ./internal/upstream ./internal/accounts ./cmd/goproxyd -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(quota): transient vs quota limits, local window expiry, persist manual cooldowns` (body: `Closes P15 U16 U17`).

### Task 18: Open-Design error classification and key validation

Closes: P12, U11.

**Files:**
- Create: `core/internal/upstream/open_design_errors.go` (+ test). Reuse the shapes already parsed in `open_design_probe.go` around lines 277-321.
- Modify: `core/internal/proxy/route.go` (error classification around lines 933-1001; the effort repair for `/v1/responses` in `open_design_reasoning.go`)
- Modify: `core/internal/upstream/open_design.go` (`UsageFor` around lines 185-211; catalog cache around lines 131-139)

**Interfaces:**
- `func ParseOpenDesignError(resp *http.Response, body []byte) *Error`:
  - The concurrency/tier-limit shape maps to `Cause:"rate_limit"`, `RetryAfterSecs` from the parsed reset (default 10 s), failover yes.
  - Not-entitled maps to `Cause:"plan_gated"`, failover yes, remembered per key fingerprint the same way Command Code's `RememberNotEntitled` does.
  - Unknown-model 404/400 maps to `Cause:"model_not_found"`, failover yes (next provider), no cooldown.
- `repairOpenDesignReasoningEffort` also handles responses bodies (`reasoning.effort`).
- `OpenDesignClient` keeps a validation cache keyed by `sha256(key)[:8]` with a 15 min TTL. `UsageFor` does a real `GET /v1/models` **with that key** when its entry is stale. The shared catalog cache is still used for listing only.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestOpenDesignConcurrencyLimitFailsOver   // acct1 returns verbatim tier_limit body (400 and 429 variants) → acct2 serves 200; acct1 CooldownUntil ≈ parsed reset
  TestOpenDesignNotEntitledRemembered
  TestOpenDesignResponsesEffortRepaired      // /v1/responses with reasoning.effort xhigh → 400 enumerating low,high,max → retried with "max"
  TestOpenDesignUsageDetectsRevokedKey       // second UsageFor with revoked key after cache warmed by another key → AuthError; upstream hits == 2
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test ./internal/upstream ./internal/proxy -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(open-design): classify inference errors; per-key validation` (body: `Closes P12 U11`).

### Task 19: Config persistence integrity

Closes: U2/H9, U14, U15, M14.

**Files:**
- Modify: `core/internal/config/config.go` (`Save` at line 968, `cloneConfig` at line 1065, `Normalize` at line 532 (account/user ID handling around lines 631-684, routing chain compaction around lines 715-719), `LiveConfig.Update` around lines 1050-1063)
- Modify: `core/internal/router/router.go` (shallow chain copy around line 112)
- Test: `core/internal/config/persistence_test.go`

**Interfaces:**
- A package-level `var saveMu sync.Mutex` is held for all of `(*Config).Save`. Save writes to `os.CreateTemp(dir, ".config-*.tmp")`, fsyncs it, copies the current file to `path+".bak"` (0600; best effort), renames, then fsyncs the dir.
- `cloneConfig` deep-copies **every** slice and map: `Routing[i].Chain`, users' `AllowedModels`/`DeniedModels`, `RedactPatterns`, `WebhookEvents`, `Groups`, `Prices`, and VPN blocks.
- `Normalize`:
  - Assigns `newID()` to accounts/users whose ID is empty or invalid (Task 6 regex) **before** de-duplication.
  - Drops only true duplicate IDs, logging `config: dropped duplicate account id <id>`.
  - Builds new slices with `make` instead of `[:0]` compaction.
- `LiveConfig.Update` returns `cloneConfig(cp)`.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestSaveConcurrentNeverTorn             // 8 goroutines × 50 rounds alternately saving 1-account and 40-account configs, with and without password → Load always succeeds; count ∈ {1,40}; no *.tmp left
  TestLiveUpdateDoesNotMutateSnapshots    // under -race: snapshot := l.Get(); delete account via Update → snapshot.Routing[0].Chain unchanged
  TestNormalizeAssignsMissingIDs          // {name,key,enabled} account with no id → kept with generated id
  TestNormalizeDropsOnlyDuplicateIDs
  TestLiveUpdateReturnsCopy
  TestLoadLegacyPlaintextConfig           // fixture core/testdata/config_legacy_plain.json (write one with fake keys) loads; Save→Load round-trips  (Review Focus #1)
  ```
- [ ] **Step 2:** run. Expected: FAIL. `TestSaveConcurrentNeverTorn` is intermittent today, so run it with `-count=3`.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun with `-race -count=3`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(config): serialized atomic save with backup; deep clone; never drop id-less accounts` (body: `Closes U2 H9 U14 U15 M14`).

### Task 20: Request-log ring robustness and speed

Closes: M12, M13, U13, U12/S13 (the append-path part).

**Files:**
- Modify: `core/internal/store/store.go` (`appendJSON` at line 348, `pruneLocked` at line 390, `trimLocked` at line 440, open path around line 316, `readAllLines` around lines 475-490)
- Test: `core/internal/store/ring_robustness_test.go`

**Interfaces:**
- `RequestLog` tracks `oldest time.Time` in memory, seeded on open from the first line only (read with a bounded reader, at most 1 MiB). `pruneLocked` runs only when `oldest` is past the retention cutoff, and at most once per 10 minutes.
- `func (l *RequestLog) rewriteLocked(keep []byte) error`: CreateTemp in the same dir, write, Sync, Close, Rename, open the new handle, then close and swap the old one. On **any** error the old handle is reopened (or left open) so appends keep working.
- On open: if the file doesn't end in `\n`, truncate it to the last `\n` (torn-tail repair).
- `appendJSON` returns `ErrRecordTooLarge` when `len(data) > l.max/2`. The caller (`AppendBody`) logs the size only and drops the record.
- `trimLocked` searches **forward** for the next newline after the cut point. If there is none, it keeps nothing.
- `readAllLines` no longer calls `Sync()`.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestAppendDoesNotReadFileWhenFresh       // counting fs hook (package var readFile = os.ReadFile) → 0 reads over 1000 appends within retention
  TestAppendRecoversAfterRewriteFailure    // injected write hook fails once with ENOSPC → next Append succeeds; Recent(1) returns it
  TestTrimWithOversizedRecordStaysBounded  // NewRequestLog(p, 4096): 6KiB record → ErrRecordTooLarge; 20×100B appends → size <= 4196
  TestOpenRepairsTornTail                  // fixture core/testdata/requests_torn.log (last line without \n) → next Append's record parses; torn line dropped
  BenchmarkAppendLargeRing                 // 60MB ring, 1000 appends < 200ms total
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test -race ./internal/store -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(store): atomic ring rewrites, torn-tail repair, prune only when due` (body: `Closes M12 M13 U13 U12 S13`).

### Task 21: Durable usage ledger for budgets and local usage

Closes: U8, M5, L20 (time zone).

**Files:**
- Create: `core/internal/store/ledger.go`, `core/internal/store/ledger_test.go`
- Modify: `core/internal/proxy/route.go` (budget check around lines 222-238 must use the ledger; `finish` adds to the ledger), `core/internal/users/users.go` (`MonthlySpend` at line 476 becomes a thin wrapper over the ledger), `core/internal/store/localusage.go` (around lines 39-66), `core/cmd/goproxyd/main.go` (open the ledger)

**Interfaces:**
- `type UsageLedger struct{…}`, persisted to `<data-dir>/usage-ledger.json` (atomic write, at most every 5 s plus on shutdown).
- The key is `(dayUTC "2006-01-02", userID, accountID, model)`; the value is `{Requests int64; Input, Output, CacheRead, CacheWrite int64; Cost float64}`.
- Methods:
  - `func OpenLedger(path string) (*UsageLedger, error)`
  - `func (l *UsageLedger) Add(rec RequestRecord)`, using `rec.Time.UTC()`
  - `func (l *UsageLedger) MonthSpend(userID string, now time.Time) float64`, where the month is `now.UTC()`'s month
  - `func (l *UsageLedger) Range(from, to time.Time, filter func(userID, accountID, model string) bool) Totals`
  - `func (l *UsageLedger) Flush() error`
- Days older than 400 are dropped on load.
- On first start with no ledger file, seed it once from `requests.log`.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestMonthlySpendSurvivesRingTrim     // 20k records for one user via Add while ring keeps fewer → MonthSpend equals true sum
  TestBudgetCheckDoesNotReadLog        // proxy: 100 budgeted requests → Store.Log.Recent called <= 1 time (seed only)
  TestMonthlySpendNonUTCBoundary       // time.Local = Asia/Yerevan (UTC+4); record at 2026-12-01T01:00+04:00 (= Nov 30 21:00Z) counts in November; MonthSpend(now=Dec 1 02:00+04:00) excludes it  (Review Focus #5)
  TestLedgerPersistsAcrossReopen
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(store): durable daily usage ledger for budgets and local usage` (body: `Closes U8 M5 L20`).

### Task 22: Router and registry races

Closes: H7, M10, U25.

**Files:**
- Modify: `core/internal/router/router.go` (`RebuildFull` at line 107; Store around lines 154-163), `core/internal/accounts/accounts.go` (`Test` around lines 493-560; reads around lines 265-286 and 453-481), `core/internal/quota/poller.go` (fetchers read around lines 275-280)
- Test: `core/internal/router/race_test.go`, `core/internal/accounts/race_test.go`

**Interfaces:**
- `func (r *Registry) ListWithVersion() (accts []Account, order []string, version uint64)`. The version increments on every mutation.
- `RebuildFull` builds from `ListWithVersion` and skips the Store when `version < current.version`.
- `Registry.Test` copies `Key`, `Provider`, `Name`, `ControlKey` and `Enabled` under RLock, works on the copies, and re-looks-up the account under Lock before writing State.
- Poller `fetch`/`CommandFetch` are read under `p.mu` into locals.

- [ ] **Step 1: Write the failing tests** (they must be run with `-race`).
  ```go
  TestRebuildConcurrentNeverDropsCooldown   // 8 goroutines loop RebuildFull while main MarkCooldown(A); after wg.Wait A ∉ Candidates and Pick != A; 500 iterations
  TestRegistryTestConcurrentWithUpdate_NoRace // 2 goroutines × 200: Test(id) vs Update(id, UpdatePatch{Key:&k})
  TestAddConcurrentSetThreshold_NoRace
  ```
- [ ] **Step 2:** run `go test -race ./internal/router ./internal/accounts -run 'Concurrent' -count=1`. Expected: FAIL (a DATA RACE report or a dropped cooldown).
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun with `-count=5`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(router,accounts): versioned snapshots; lock-consistent Test/Add` (body: `Closes H7 M10 U25`).

### Task 23: Poller: cancellable, parallel, de-duplicated, live interval

Closes: M11, U19, L13, U24 (interval part).

**Files:**
- Modify: `core/internal/quota/poller.go` (`Start`/`Stop` around lines 138-160; `loop` around line 189; `pollAll` around lines 247-251; `pollAccount` around line 273; backoff maps around lines 218, 256-259, 313-315)
- Modify: `core/internal/admin/admin.go` (the settings PUT calls `SetInterval`), `core/cmd/goproxyd/main.go` (around line 253)
- Test: `core/internal/quota/poller_lifecycle_test.go`

**Interfaces:**
- `Start` creates a root `ctx, cancel` and fresh `stop`/`done` channels under `p.mu`. `Stop` cancels first, then waits.
- Fetch contexts derive from the root: `context.WithTimeout(root, 30s)`.
- `pollAll` runs through a 4-slot semaphore and checks `ctx.Err()` between accounts.
- Triggers are de-duplicated: an `inflight map[string]bool`. A trigger for an in-flight account is dropped, and one for a recently polled account (less than 5 s ago) is dropped.
- When an account no longer exists, `attemptAt`/`backoff` entries are deleted. The jitter is guarded with `if q := interval / 4; q > 0`.
- `func (p *Poller) SetInterval(d time.Duration)` resets the ticker.
- Inject the clock via a `now func() time.Time` field (default `time.Now`) so tests don't sleep.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestPollerStopCancelsInflight        // fetcher blocks on ctx.Done → Stop returns < 100ms
  TestPollerRestartAfterStop           // Start/Stop/Start/Stop no panic; fetch count increases
  TestTriggerNotBlockedBySlowAccount   // account A blocks 5s; Trigger(B) fetched within 200ms
  TestTriggerDedup                     // 50 Trigger(A) → <= 2 fetches
  TestPollerForgetsDeletedAccount
  TestSettingsPutUpdatesPollInterval   // admin package
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun with `-race -count=3`. Expected: PASS. `TestPollerBackoff` should also drop from about 5 s to under 1 s if it is migrated to the injected clock (do so).
- [ ] **Step 5: Commit.** `fix(quota): cancellable parallel poller with trigger de-dup and live interval` (body: `Closes M11 U19 L13 U24`).

### Task 24: Mirror runs asynchronously

Closes: M1.

**Files:**
- Modify: `core/internal/proxy/route.go` (call site around lines 411-416; `mirrorRequest` at line 602)
- Test: `core/internal/proxy/mirror_async_test.go`

**Interfaces:**
- `rec.Mirrored = true` is set synchronously.
- The mirror runs in a goroutine on **copies** of the body and the record, with `context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)`, through a 4-slot semaphore. When the semaphore is full, the mirror is dropped and logged.
- The mirror's record is written via `s.finish` when the mirror completes.
- The mirror uses `s.send` from Task 8, so it respects the VPN.

- [ ] **Step 1: Write the failing test.**
  ```go
  TestMirrorDoesNotDelayPrimary  // mirror stub sleeps 2s; primary completes < 500ms; a record with Mirrored==true appears within 3s
  ```
- [ ] **Step 2:** run. Expected: FAIL (the primary takes about 2 s).
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun with `-race`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(proxy): asynchronous bounded mirror` (body: `Closes M1`).

### Task 25: Small independent fixes

Closes: P17, P19, P20, P22, L10, L15, L16, L18, L21, M26, P24, L9, L11, L14, L19, M20.

Each row is its own red→green cycle within this task: write the test, see it fail, fix, see it pass. Make one commit at the end, listing every row.

| # | Fix (file / identifier) | Test (name → assertion) |
|---|---|---|
| a | **P17**: copy client headers first, then `Set` proxy-owned ones. Strip `cookie`, `proxy-authorization`, `forwarded`, `x-forwarded-*`. (`copyForwardHeaders` `route.go:1408`; `openDesignRequest`; `forwardToAccount`) | `TestOpenDesignSingleContentType` → `len(req.Header.Values("Content-Type"))==1`; `TestForwardStripsCookies` |
| b | **P19**: use `strings.Builder` for `content`/`reasoningContent` in `assembleCommandChatCompletion` (`route.go:1585-1594`) | `BenchmarkAssembleManyDeltas` (50k deltas) → under 50 ms |
| c | **P20**: compute the cache key once, after all rewrites. Put only when the copy error is nil and `json.Valid`. Assign `rec.ID` before the cache step. Replace the `sync.Once` cache init with an `atomic.Pointer` rebuilt on settings change (`proxy.go:137-145`; `route.go:300-310,481`) | `TestCacheNotPoisonedByTruncatedBody`; `TestCacheHitAfterVisionBridge`; `TestCacheToggleNoNilDeref` |
| d | **L18**: `pipeResponse` returns `(store.Tokens, error)`; a mid-stream copy error goes to `rec.Error` (`route.go:1470-1480`) | `TestMidStreamResetRecordedAsError` |
| e | **P22**: one `cfg := s.opts.Live()` per request, passed down. `DefaultPriceTable()` and `DefaultModelProtocols()` become package-level vars that are read only | `BenchmarkServeInferenceSmallBody` allocs drop; existing tests stay green |
| f | **L10**: reject `bucket < 1s` with 400 (`admin.go:1845-1849`); clamp in `store/timeseries.go:47` | `TestTimeseriesSubSecondBucket` → 400, no panic |
| g | **L15**: clamp the Command Code window percent to [0,100]; non-finite becomes 0 (`upstream/command.go:177-182,284-285`) | `TestCommandWindowClampsNegative` |
| h | **L16**: nil-guard `s.opts.Live` in `handleHealthz` (`proxy.go:346-354`) and `route.go:282` | `TestHealthzNilLive` |
| i | **L21**: an expired entry in `vision/cache.go:82-96` is deleted and its bytes subtracted | `TestRecordCacheGetDropsExpired` (injected clock) |
| j | **M26**: `func retryableStatus(code int) bool` (408, 425, 429, ≥500) used in `vision/engine.go:350-356` | `TestReadCommand400NotRetried` → hits==1 |
| k | **P24**: capture stores `RouteModel` (with the provider prefix) in `BodyRecord`; `ReplayRequest` re-pins it; replay of a record whose body was redacted returns 409 `"body was redacted; replay unavailable"` (`route.go:78,333-345,508-530`) | `TestReplayKeepsProviderPin`; `TestReplayRefusesRedactedBody` |
| l | **L9**: `SetBodiesMax` opens the new log first, swaps under `s.mu`, then closes the old one (`store.go:199-216`) | `TestSetBodiesMaxKeepsOldOnFailure` |
| m | **L11**: `RestoreState` accepts only known `State` values, clamps percents to [0,100], and honours `QuotaAdvisory` only for open-design accounts (`accounts.go:831-847`) | `TestRestoreStateSanitizes` |
| n | **L14**: `Validate` bounds `PollIntervalSec ≤ 86400` and every `*MB` setting in [0, 4096] (`config.go:752-754`) | `TestValidateRejectsOutOfRangeSizes` |
| o | **L19**: aging expiry removes `.stage.*` files older than 1 h, runs at most once a minute, and evicts by mtime, not hash (`aging/state.go:37,140,172,225-235`) | `TestExpireRemovesOrphanStageFiles` |
| p | **M20**: the SSE subscriber cap uses a `chan struct{}` semaphore (acquire or 503) instead of check-then-subscribe (`admin.go:791`) | `TestEventsCapAtomic` → exactly 32 of 64 concurrent connects succeed |

- [ ] **Step 1:** for each row in order: write the test, run `go test ./<pkg> -run <Name> -count=1` (expect FAIL), implement, rerun (expect PASS).
- [ ] **Step 2:** run `make check`. Expected: PASS.
- [ ] **Step 3: Commit.** `fix: small proxy/admin/vision/store defects` (body lists P17 P19 P20 P22 L10 L15 L16 L18 L21 M26 P24 L9 L11 L14 L19 M20).

### Task 26: Tray and dictation robustness

Closes: the four tray findings in the index.

**Files:**
- Modify: `core/internal/stt/capture/capture.go` (`readLoop` around lines 186-191), `core/cmd/goproxy-tray/ptt.go` (`addMicSources` around lines 221-225, `setMicDevice` around line 255), `core/internal/stt/settings/settings.go` (`Save` at line 140), `core/internal/stt/output/output.go` (around lines 97-150), `capture.go:118` (`pactl`)

**Interfaces:**
- `readLoop` keeps `carry []byte` (0 or 1 byte) across reads and only decodes even-length data.
- `setMicDevice` snapshots `u.micItems` under `u.mu`. Removed sources are pruned on rescan.
- `settings.Save` is guarded by a package mutex and uses `os.CreateTemp(dir, ".tray-*.tmp")`, fsync, rename.
- Every external command uses `exec.CommandContext` with a 5 s timeout (2 s for `wl-copy`/`notify-send`).

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestReadLoopOddChunkBoundaries     // io.Pipe writes PCM in chunks of 1,3,2,5 bytes → decoded samples equal reference
  TestSettingsSaveConcurrent         // 32 goroutines Save → Load succeeds, no *.tmp left
  TestOutputCommandTimeout           // fake binary on PATH that sleeps 10s → returns error within 6s
  ```
  `micItems` is cgo-bound and can't be tested headlessly. Cover it by review, and run `go vet` plus `-race` on the package with the env set.
- [ ] **Step 2:** run (with the tray env from the primer). Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(tray,stt): PCM carry byte, map/save races, command timeouts`.

### Task 27: Tool-result aging works without retention

Closes: P8.

**Files:**
- Modify: `core/internal/proxy/route.go` (the `if s.opts.Aging != nil` gate around line 281), `core/cmd/goproxyd/main.go` (around lines 324-326)
- Test: `core/internal/proxy/aging_wiring_test.go`

**Interfaces:**
- Aging runs when `ToolResultAging.Enabled`, whatever the retention setting. Remove the nil gate and rely on the nil-safe `(*aging.State).MaybeRetain` (`aging/state.go:125`). Alternatively, always construct the state with retention disabled. Choose the nil-safe route.

- [ ] **Step 1: Write the failing test.** `TestAgingActiveWithNilState`: `Options.Aging=nil`, aging enabled, an old tool result in history; the receipt string appears in the upstream body.
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `go test ./internal/proxy ./internal/aging -count=1`. Expected: PASS.
- [ ] **Step 5: Commit.** `fix(aging): apply aging without retention state` (body: `Closes P8`).

---

## Phase 3: Catalog-derived model facts (replace stale hard-coded data)

### Task 28: `DecodeCatalog` and `catalogStore`

Closes: U1 (full), U10.

**Files:**
- Create: `core/internal/upstream/catalog.go`, `core/internal/upstream/catalog_store.go`, plus tests
- Fixtures: `core/testdata/models_v2.json` (Task 2), `core/testdata/models_v2_bad.json` (Task 2), `core/testdata/opendesign_models.json` (hand-written: ids, `context_length`, `vision`, `owned_by:"vela"`; include `deepseek-v4.1-flash-1214`)
- Modify: `core/internal/upstream/client.go`, `open_design.go`, `docs.go` (serve stale on error, negative cache, fix the single-flight race around lines 126-205)

**Interfaces** (the implementing model writes these types exactly):

```go
type Catalog struct {
    Provider  config.ProviderKind
    Models    []CatalogModel
    FetchedAt time.Time
    Stale     bool          // served after a failed refresh
    Issues    []DecodeIssue // skipped entries / bad fields; surfaced in /api/state
}
type DecodeIssue struct{ Index int; ID, Field, Err string } // Field=="" ⇒ entry skipped
type CatalogModel struct {
    ID, Name, CanonicalID, Family, OwnedBy, Type, Recommended string // Type ""⇒"chat"
    Created               int64
    InputMIME, OutputMIME []string
    Vision                bool
    Limit                 struct{ Context, Input, Output int } // 0 = unknown
    Efforts               []string                             // capabilities.reasoning.effort
    Tools                 bool
    Cost                  *Cost                                // nil = unknown (NOT free)
    APIs                  map[string]APIInfo                   // keys as upstream: "chat-completions","responses","messages",…
    PlanUsage             map[string]float64                   // go.monthly_usage
}
type Cost struct {
    Input, Output Rate
    Multipliers   []Multiplier
}
type Rate struct {
    Price, CacheRead, CacheWrite float64 // CacheWrite: flat number, or shortest TTL when an object {"30m":x,"12h":y}
    Overrides []RateOverride             // when.context.gt
}
type RateOverride struct{ ContextGT int; Price, CacheRead, CacheWrite float64 }
func (r Rate) At(contextTokens int) Rate
type Multiplier struct {
    Factor   float64
    Weekdays uint8                      // bit i = time.Weekday(i); 0 = every day
    Windows  []struct{ From, To int }   // minutes since 00:00 UTC, [From,To)
    Unknown  bool                       // unknown "when" operator ⇒ never applied
}
func (c Cost) FactorAt(t time.Time) float64 // product of matching factors on t.UTC()
type APIInfo struct{ BaseURL, ReasoningField string }
func DecodeCatalog(r io.Reader, p config.ProviderKind, logf func(string, ...any)) (*Catalog, error)

type CatalogStore struct{ /* mu, cur, failUntil, fails, inflight, ttl, path, onUpdate */ }
func NewCatalogStore(p config.ProviderKind, ttl time.Duration, persistPath string, onUpdate func(*Catalog)) *CatalogStore
func (s *CatalogStore) Get(ctx context.Context, fetch func(context.Context) ([]byte, error)) (*Catalog, error)
func (s *CatalogStore) Refresh(ctx context.Context, fetch func(context.Context) ([]byte, error)) (*Catalog, error)
```

`CatalogStore` behaviour:
- Fresh: return the current catalog.
- Expired: single-flight refresh.
- Refresh error: return the current catalog with `Stale=true` and set `failUntil = now + min(60s·2^fails, 15m)`. Callers during `failUntil` get the stale catalog without fetching.
- **Never** swap in a 0-model catalog.
- Persist the raw body atomically to `<data-dir>/catalog/<provider>.json`, and load it at boot (`Stale=true` until the first refresh).
- TTLs: OpenCode 6 h, Open-Design 4 h.
- `Client.Models` and `OpenDesignClient.Models` become thin projections of `CatalogStore.Get` into `[]Model` (the Task 2 type stays as the wire projection for `/v1/models`).

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestDecodeCatalogV2 // models_v2.json: len==37, no Issues; deepseek-v4.1-flash: Vision, Limit{1000000,0,384000}, Efforts [low high max],
                      // Cost.FactorAt(Mon 02:30Z)==2, Mon 05:00Z==1, Sat 02:30Z==1; gpt-5.6-luna: Limit.Input==922000, Input.At(300000).Price==0.40
  TestDecodeCatalogTolerant            // models_v2_bad.json: kept 2, Issues len 2 (+1 field issue for "modalities":42)
  TestDecodeCatalogOpenDesignFlat      // opendesign_models.json: context_length→Limit.Context, vision→Vision
  TestCatalogStoreServesStaleOnError
  TestCatalogStoreNegativeCache        // 10 concurrent Get after a failure → 1 fetch
  TestCatalogStoreNeverSwapsEmpty
  TestCatalogStorePersistAndBoot
  TestDocsServesStaleOnError           // docs.go
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(upstream): tolerant typed catalogs with stale-on-error cache and persistence` (body: `Closes U1 U10`).

### Task 29: Facts registry and its consumers (protocol, vision, context, output cap)

Closes: U3/P13, U4, U9, P18 (final).

**Files:**
- Create: `core/internal/config/facts.go`, `core/internal/config/facts_test.go`
- Modify: `config/protocols.go` (`ProtocolForModel` at line 46 becomes a fallback), `config/model_facts.go` (fallback only), `core/internal/proxy/route.go` (translation decisions, the muse-spark hacks at about lines 92-102, 158-190 and 2306-2316 are **deleted**), `proxy/context_guard.go` (budget source), `core/cmd/goproxyd/main.go` (`VisionCapable` around lines 307-316; wire `CatalogStore.onUpdate` to `config.SetLiveFacts`), `core/internal/router/router.go` or `proxy` failover (filter candidates by protocol support), `core/internal/admin/admin.go` (`modelProtocols`, `visionModels` from facts)

**Interfaces:**
```go
type Facts struct {
    ContextWindow, InputLimit, MaxOutput int
    Vision      *bool             // nil = unknown
    Protocols   []ModelProtocol   // supported, recommended first
    Unsupported bool              // model only offers non-proxyable APIs (generate-content, systemone, embeddings)
    Efforts     []string
    Source      string            // "live:<provider>@<RFC3339>" | "builtin"
}
type FactsSource interface{ Facts(model string) (Facts, bool) }
func SetLiveFacts(p ProviderKind, s FactsSource)              // atomic.Pointer per provider
func FactsFor(p ProviderKind, model string) Facts             // live first, then builtin tables, merged per field
func ProtocolFor(p ProviderKind, model, clientPath string) (ModelProtocol, error)
// - clientPath's protocol ∈ Protocols  → return it (forward unchanged; e.g. minimax-m4 serves chat+messages)
// - else first of Protocols (translate)
// - Unsupported → ErrUnsupportedProtocol (proxy returns 400 "model <m> is not served over <path>")
// - no facts at all → ProtocolChat (legacy behaviour)
```
- The API key mapping is `chat-completions` → `ProtocolChat`, `responses` → `ProtocolResponses`, `messages` → `ProtocolMessages` (add it if it doesn't exist). Everything else is unsupported.
- `FactsSource` for `upstream.Catalog` lives in `upstream` (adapter `catalogFacts`). `config` must not import `upstream`; `config` has no internal imports.
- Context guard budget is `InputLimit` if > 0, else `ContextWindow`. Output reserve and any `max_tokens`/`max_output_tokens` are clamped to `MaxOutput` when > 0.
- The vision bridge calls `VisionCapable(p ProviderKind, bare string) bool`, which is `FactsFor(p, bare).Vision`, falling back to `config.ModelVision` for opencode, or to the Command Code catalog only for commandcode routes.
- Failover candidates whose provider can't serve the client's protocol (for example `/v1/messages` to Command Code) are filtered out **before** dispatch.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestProtocolFromCatalog                          // grok-4.7→responses; claude-haiku-5-5→messages; gemini-4-argon→ErrUnsupportedProtocol; minimax-m4 with /v1/messages→messages
  TestProtocolProviderScoped                       // (open-design, gpt-6-luna)→chat while (opencode, gpt-6-luna)→responses
  TestResponsesClientNotTranslatedForResponsesOnlyModel // proxy: upstream path /v1/responses
  TestMessagesNeverRoutedToCommandCode             // order [CC, OC] for a /v1/messages request → OC called, CC hits 0
  TestVisionCapableProviderScoped                  // (opencode,kimi-k3)=true; (opencode,glm-5.3)=false; (commandcode,zai/glm-5.3)=true; image passes through for opencode-go/kimi-k3
  TestContextBudgetUsesInputLimit                  // gpt-5.6-luna budget derived from 922000
  TestMaxOutputClampedToCatalog                    // muse-spark-1.3-contributor max_output_tokens 256000 → 131072
  TestFactsFallbackWhenNoCatalog                   // no live facts → builtin tables (old behaviour)
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement. Delete the muse-spark special cases in `serveInference` once `TestMaxOutputClampedToCatalog` passes.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(config): provider-scoped model facts from live catalogs` (body: `Closes U3 P13 U4 U9 P18`).

### Task 30: Prices from the catalog (peak and context tiers)

Closes: U7.

**Files:**
- Modify: `core/internal/config/prices.go` (fix the rows at lines 27-28 first), `core/internal/proxy/cost.go` (`estimateCost` at line 22), `core/internal/config/config.go` (around lines 627-629: `Prices` become operator overrides; add `PricesVersion int \`json:"pricesVersion,omitempty"\``), `core/internal/admin/admin.go` (price table in state), web UI models view
- Test: `core/internal/proxy/cost_catalog_test.go`, `core/internal/config/prices_test.go`

**Interfaces:**
- Step 1 below fixes the two DeepSeek rows **immediately** (cheap and independent): `deepseek-v4-pro` In 0.66 / Out 1.98 / CacheRead 0.022; `deepseek-v4-flash` stays only if still listed by a provider, else it is removed.
- `func estimateCost(model string, tokens store.Tokens, at time.Time, price PriceQuote) float64` with:
  ```go
  type PriceQuote struct {
      Rate   upstream.Rate // or a config mirror type
      Factor float64
      Known  bool
  }
  func (s *Server) quote(provider config.ProviderKind, model string, inputTokens int, at time.Time) PriceQuote
  ```
  The quote takes the live `Cost.Input.At(inputTokens)` / `Cost.Output.At(inputTokens)` and `FactorAt(at)`, then any operator override in `cfg.Prices`, then the builtin table.
- Unknown price keeps the legacy flat $0.5/M **but** sets `rec.CostEstimated = "fallback"` so the UI can show it. A free model (catalog price 0) costs 0.
- `Normalize`: when `PricesVersion < currentPricesVersion`, drop rows of `cfg.Prices` that equal the **old** shipped defaults (keep genuine operator edits), then set `PricesVersion = currentPricesVersion` (start at 1).

- [ ] **Step 1:** fix the two DeepSeek rows and add `TestDefaultPriceDeepSeekV4Pro`: In 0.66, Out 1.98. Run it (it fails before the fix), fix, run again (PASS), then commit `fix(config): correct deepseek-v4-pro price row`.
- [ ] **Step 2: Write the failing tests.**
  ```go
  TestEstimateCostDeepSeekPeak      // Mon 02:30Z 1M output tokens on deepseek-v4-pro → 3.96; Mon 05:00Z → 1.98
  TestEstimateCostContextOverride   // gpt-5.6-luna 300k input → input rate 0.40
  TestEstimateCostFreeModelIsZero   // catalog price 0 → 0
  TestNormalizeRefreshesShippedPrices // persisted table equal to old defaults → dropped; custom row kept
  ```
- [ ] **Step 3:** run. Expected: FAIL.
- [ ] **Step 4:** implement.
- [ ] **Step 5:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 6: Commit.** `feat(cost): catalog prices with peak multipliers and context tiers` (body: `Closes U7`).

### Task 31: Catalog refresh for every provider; Command Code catalog and converter fields; Open-Design control fixes

Closes: U21, U22, U23, U24 (refresh part).

**Files:**
- Modify: `core/internal/admin/admin.go` (`handleRefreshModels` around line 1873: fan out to OpenCode, Open-Design and Command Code; return per-provider results), `core/internal/upstream/command.go` (probe around lines 559-597), `core/internal/upstream/command_plan.go` (around lines 121-123: decode `/provider/v1/models` with `DecodeCatalog`), `core/internal/upstream/convert.go` (request struct around lines 196-204; `StableThreadID` around lines 135-145), `core/internal/upstream/open_design_control.go` (around lines 122-125 and 260)
- Fixture: `core/testdata/commandcode_provider_models.json`. **HUMAN:** needs one real response captured by the human with their key; until then, write a minimal synthetic fixture and mark it `synthetic` in a comment.

**Interfaces:**
- `POST /api/actions/refresh-models` returns `{"opencode":{"models":N,"stale":false,"error":""},"open-design":{…},"commandcode":{…}}`. Update the web UI caller.
- The Command Code probe returns an error when every probe failed, and caches per key fingerprint. An empty result is never cached.
- The converter maps:
  - `tool_choice`, `max_completion_tokens` (to `max_tokens`), `stop`, `top_p`, `response_format`.
  - `reasoning_effort` is clamped to the model's `Efforts` from facts.
  - Unknown, unmappable fields return a 400 with the field name instead of silently dropping.
  - `StableThreadID` includes a per-conversation salt: the first assistant message id when present, else a hash of the first 2 user turns.
- Open-Design control:
  - `url.PathEscape(workspaceID)`.
  - Readings obtained with the operator fallback key are marked `Shared: true` and shown as "workspace (shared)" in the UI.
  - Readings are cached for 60 s.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestRefreshModelsRefreshesAllProviders
  TestCommandModelsAllProbesFailReturnsError
  TestCommandModelsCachePerKey
  TestCheckEntitlementCapturesCatalog
  TestConvertMaxCompletionTokens / TestConvertToolChoiceNone / TestConvertClampsEffort
  TestStableThreadIDDiffersAcrossConversations
  TestPreflightPathEscapesWorkspace / TestControlDefaultKeyMarkedShared
  ```
- [ ] **Step 2:** run. Expected: FAIL.
- [ ] **Step 3:** implement.
- [ ] **Step 4:** rerun, then `make check`. Expected: PASS.
- [ ] **Step 5: Commit.** `feat(upstream): refresh all catalogs; complete CC conversion; OD control fixes` (body: `Closes U21 U22 U23 U24`).

---

## Phase 4: Performance and structure

### Task 32: Parse-once request envelope

Closes: P7 (CPU and allocation), M2 (big ints, key order).

**Files:**
- Create: `core/internal/proxy/envelope.go`, `core/internal/proxy/envelope_test.go`, `core/internal/proxy/pipeline_bench_test.go`
- Modify: `proxy.go` (`extractModel`, `pinModel`), `route.go` (`serveInference`, `sanitizeChatBody`, `upgradeOpenDesignModel`, `normalizeOpenDesignReasoningEffort`, the mirror override), `context_guard.go`, `cache.go` (`requestIsStreaming`), `vision/bridge.go` (`hasImage` accepts the envelope or `[]json.RawMessage`)

**Interfaces:**
```go
type reqEnvelope struct {
    raw    []byte                     // forwarded verbatim when nothing is dirty
    keys   []string                   // top-level key order as received
    fields map[string]json.RawMessage // untouched values (no float64 rounding, no reordering)
    Model, RouteModel string
    Stream bool
    msgs   []json.RawMessage          // lazily decoded "messages" or "input"
    dirty  bool
}
func parseEnvelope(b []byte) (*reqEnvelope, error)          // one json.Decoder pass over the top level
func (e *reqEnvelope) Set(key string, v any) error           // encodes only v; marks dirty
func (e *reqEnvelope) Delete(key string)
func (e *reqEnvelope) Messages() ([]json.RawMessage, error)
func (e *reqEnvelope) SetMessages(m []json.RawMessage)
func (e *reqEnvelope) Bytes() []byte                         // raw if !dirty; else keys re-spliced in original order (new keys appended)
```
- Every rewrite listed under Files becomes `env.Set`/`env.Delete`. The sanitizer and the context guard work on `[]json.RawMessage` and fully decode only assistant/tool messages.
- The guard fast path: if `len(raw)/4 + reserve < budget`, return immediately (no per-message work).
- `upgradeOpenDesignModel(body)` becomes `env.Set("model", …)` once per request, not once per attempt.

- [ ] **Step 1: Write the failing tests.**
  ```go
  TestEnvelopePreservesBigInts        // {"model":"opencode-go/x","seed":12345678901234567891} → Set("model","x") → Bytes contains 12345678901234567891
  TestEnvelopePreservesKeyOrder       // keys z,a,m → after Set("model") order unchanged
  TestEnvelopeUntouchedIsIdentical    // no Set → Bytes() is the same slice/bytes as input
  BenchmarkServeInferencePipeline     // 4.5MB chat body through the full serveInference (fake upstream) → B/op < 3*len(body)
  ```
- [ ] **Step 2:** run the tests and the benchmark (`go test ./internal/proxy -run Envelope -bench ServeInferencePipeline -benchmem -count=1`). Expected: tests FAIL (undefined). Record the baseline B/op from the benchmark if it runs against the old pipeline.
- [ ] **Step 3:** implement and migrate call sites one at a time, running `go test ./internal/proxy` after each.
- [ ] **Step 4:** rerun. Expected: tests PASS, B/op under 3×body (the baseline was about 40×). Run `make check`.
- [ ] **Step 5: Commit.** `perf(proxy): parse-once request envelope` (body: `Closes P7 M2`).

### Task 33: Split `route.go` behind a per-provider `Backend` interface

Closes: maintainability (the provider switches at `route.go` lines 650, 683, 843, 853, 857, 870, 908, 923, 1083, 1109).

**Files** (stay in package `proxy`; **move**, don't rewrite: behaviour must not change):

| File | Contents |
|---|---|
| `inference.go` | `routeInference`, `routeInferencePinned`, `serveInference` split into `authorize`, `checkUserPolicy`, `adaptProtocol`, `applyQuirks`, `repairHistory`, `ageToolResults`, `serveCached`, `captureRequest`, `bridgeVision`, `dispatch`, `recordOutcome` |
| `failover.go` | `forwardWithRetryMethod` becomes `s.forward(ctx, w, env, chain)`; `forwardWithTransportRetry`; rate-limit harvest; `quotaWindowName`; a pure `classifyAttempt(b Backend, resp *http.Response, errBody []byte) verdict` |
| `backend.go` | the interface below plus `s.backends map[config.ProviderKind]Backend` |
| `backend_opencode.go` | auth styles, `applyOpenCodeIdentity`, `openCodeSessionIDFor`, the User-Agent (make `"opencode/1.18.29"` a single named constant `openCodeUserAgent` referenced once) |
| `backend_commandcode.go` | Command Code body translation, `pipeCommand*`, `assembleCommandChatCompletion`, `commandToSSEReader`, plan-gate handling |
| `backend_opendesign.go` | `openDesignRequest`, `openDesignModelUpgrades`, `upgradeOpenDesignModel`, the contents of `open_design_reasoning.go`, `ParseOpenDesignError` usage |
| `transport.go` | (from Task 8) `send`, transport cache |
| `translate_request.go` | `chatToResponses`, `responsesToChat` and helpers |
| `translate_response.go` | current `chat_responses.go` plus Task 15's reverse translation |
| `sanitize.go` | sanitizer family |
| `quirks.go` | `type modelQuirk struct{ Match func(model string) bool; Apply func(env *reqEnvelope, path string) string }` (any quirk left after Task 29) |
| `relay.go` | `pipeResponse`, `sniffReader`, `lineScanner`, `flushWriter`, `write*` errors |
| `replay_mirror.go` | `ReplayRequest`, mirror functions; `forwardToAccount` re-implemented on `Backend` + `send` (this deletes its duplicated provider switch) |

```go
type Backend interface {
    Kind() config.ProviderKind
    Accepts(path string, proto config.ModelProtocol) bool
    Prepare(env *reqEnvelope, path string) (body []byte, wirePath string, err error)
    NewRequest(ctx context.Context, acct *accounts.Account, body []byte, wirePath, method string, style upstream.AuthStyle, in http.Header) (*http.Request, error)
    Classify(resp *http.Response, errBody []byte) *upstream.Error
    Repair(body, errBody []byte) (fixed []byte, action string, ok bool) // Open-Design effort; others return ok=false
    Relay(w http.ResponseWriter, resp *http.Response, rc relayCtx) (store.Tokens, error)
}
```

- [ ] **Step 1:** add `TestClassifyAttemptTable`, a table over (provider × status × body fixture) → verdict. It covers every branch currently in the failover loop. Run it: it FAILS (undefined).
- [ ] **Step 2:** extract `classifyAttempt` as a pure function **without** changing the loop, and make the test PASS.
- [ ] **Step 3:** move code file by file in the order of the table above. After **each** file, run `go build ./... && go test ./internal/proxy -count=1`; it must stay green. Commit each file move separately (`refactor(proxy): move <area> to <file>`).
- [ ] **Step 4:** introduce `Backend` with three implementations and replace the provider switches. Run `make check`.
- [ ] **Step 5: Verify.**
  - `wc -l core/internal/proxy/*.go | sort -n | tail -3`: no non-test file over 1000 lines.
  - `grep -n "ProviderOpenDesign\|ProviderCommandCode" core/internal/proxy/{inference,failover,relay}.go`: no matches.
- [ ] **Step 6: Commit.** `refactor(proxy): Backend interface replaces provider switches`.

### Task 34: Split `admin.go`; take `/api/state` off the network path

Closes: maintainability; `/api/state` blocking up to 30 s on network failure.

**Files:**
- Split `core/internal/admin/admin.go` into: `state.go` (`buildState`, account view, model catalog, price table, protocols, vision), `accounts.go`, `groups.go`, `settings.go` (+ Task 6 patch), `users.go`, `requests.go` (requests, replay, export bodies), `importexport.go` (Task 6), `vpn.go`, `actions.go`.
- Modify `buildState` (around lines 465-670): it reads **only** cached catalogs and docs (`CatalogStore` from Task 28; `CachedGoDocs`) and never fetches. Background refresh is triggered asynchronously (`go store.Refresh(…)`, at most one in flight).

- [ ] **Step 1: Write the failing test.** `TestStateDoesNotBlockOnUpstream`: the upstream fake sleeps 5 s, `GET /api/state` returns in under 200 ms with `stale:true` catalogs.
- [ ] **Step 2:** run. Expected: FAIL (about 5 s).
- [ ] **Step 3:** implement the non-blocking state, then split the files (pure moves, building and testing after each).
- [ ] **Step 4:** run `make check`. Expected: PASS. Verify no admin file is over 800 lines.
- [ ] **Step 5: Commit.** `refactor(admin): split admin.go; non-blocking /api/state`.

---

## Phase 5: Tooling, docs, hygiene

### Task 35: CI that can pass; cross-OS builds; dependencies

Closes: T-ci.

**Files:**
- Modify: `.github/workflows/ci.yml`, `core/go.mod`, `core/go.sum`
- Add build tags and stubs:
  - `core/internal/vpn/netns.go` gets `//go:build linux`; create `netns_other.go` returning `errors.New("netns: linux only")`.
  - `core/internal/stt/keymon/*.go` gets `//go:build linux`, plus `keymon_other.go`.
  - `core/internal/tray/*.go` and `core/cmd/goproxy-tray/*.go` get `//go:build linux`, plus `tray_other.go`.

**Steps:**
- [ ] **Step 1:** run `cd core && GOOS=windows go build ./cmd/goproxyd; GOOS=darwin go build ./cmd/goproxyd`. Expected: FAIL (`Pdeathsig`, `unix.Open`, `unix.Setns`).
- [ ] **Step 2:** add the tags and stubs. Rerun Step 1. Expected: both exit 0.
- [ ] **Step 3:** update `ci.yml`:
  - `actions/setup-go` with `go-version-file: core/go.mod`.
  - Ubuntu: `sudo apt-get install -y libgtk-3-dev libayatana-appindicator3-dev`.
  - Run `make check` on Ubuntu, and `go build ./cmd/goproxyd` on Windows and macOS.
  - Add a `gitleaks` step (`gitleaks/gitleaks-action@v2`) and `govulncheck` (`go install golang.org/x/vuln/cmd/govulncheck@latest && govulncheck ./...`).
- [ ] **Step 4: Dependencies (HUMAN:** confirm the version bump):
  ```bash
  cd core && go mod tidy
  go get golang.org/x/crypto@latest golang.org/x/sys@latest github.com/godbus/dbus/v5@latest
  go mod tidy
  ```
  Set `go 1.26` only if the human approves; otherwise keep `1.24.5`. Run `make check`.
- [ ] **Step 5:** run `cd core && go mod tidy -diff`. Expected: empty. If govulncheck is installed, run `govulncheck ./...` and expect no reachable vulnerabilities.
- [ ] **Step 6: Commit.** `chore(ci): passing CI, linux build tags, tidy and update deps`.

### Task 36: Documentation: truthful AGENTS.md/README, docs layout, SECURITY.md, scrub credentials

Closes: T-docs; the credential literals at HEAD (Part B covers history).

**Files:**
- Rewrite: `AGENTS.md` (short and accurate: what it is, layout, three providers and their paths, how to build/test with the tray env, the admin API list generated from `admin.go`'s mux, where the docs live, safety rules for agents)
- Fix: `README.md` (loopback claim, "never logged", "encrypted at rest", CI matrix, fixtures claim)
- Create: `SECURITY.md` (threat model: LAN bind requires auth; Host/Origin guard; secrets via files/LoadCredential; capture/redaction/retention; how to report)
- Create: `CHANGELOG.md` (one entry per Phase of this plan)
- Move: per the table below
- Scrub: replace credential literals in `VPN_PER_ACCOUNT_REQUIREMENTS.md:7`, `VPN_DOCKER_FACTORY_HANDOVER.md`, `VERIFICATION_REPORT.md:85` and `core/internal/config/crypto_test.go:13,23` with `<redacted>` (in tests: `"test-password-1"`).
- Delete: Flutter packaging (`packaging/macos/build-macos.sh` Flutter parts, `packaging/windows/build-windows.ps1:46-50`, `installer.nsi:8`) **or** rewrite them daemon-only. **HUMAN:** choose; the default is delete.

| Action | Files |
|---|---|
| Merge into `docs/architecture.md` | `ARCHITECTURE.md` (drop §6 Flutter; fix §4; fix §14/§15 order) plus the accurate parts of the old AGENTS.md §2–5 and §8.1 |
| Move to `docs/runbook.md` | `core/RUNBOOK.md` (add a "Smoke test after deploy" section: healthz, one tiny chat per provider, `/v1/models` 200, `/api/state` warnings empty) |
| Move to `docs/design/` with a `Status:` header | `WEB_UI_SPEC.md`, `PROVIDER_GROUPS_REQUIREMENTS.md`, `TOOL_RESULT_AGING_REQUIREMENTS.md`, `VISION_BRIDGE_REQUIREMENTS.md`, `VPN_PER_ACCOUNT_REQUIREMENTS.md`, `docs/PRIVACY_REQUIREMENTS.md`, `OPENCODEX_PARITY_REQUIREMENTS.md` |
| Create `docs/adr/` | `0001-web-ui-replaces-flutter.md` (from `WEB_UI.md` + commit `2cc4c3a`), `0002-vpn-docker-vs-netns.md` (from `VPN_DOCKER_FACTORY_HANDOVER.md`), `0003-command-code-gateway.md` (from `COPY_CODEX_ROUTER.md`) |
| Move to `docs/archive/` | `CODE_REVIEW.md`, `VERIFICATION_REPORT.md`, `CODEX_ROUTER_IDEAS.md`, `IMPLEMENTATION_PLAN.md`, `FEATURES.md`, `BUGS.md` |
| Delete after the ADR exists | `WEB_UI.md` |

- [ ] **Step 1: Write the doc checks as a test.** In `scripts/check-docs.sh`:
  - `grep -c 'app/lib\|Flutter' AGENTS.md README.md` → 0.
  - Every backticked repo path in `AGENTS.md` exists (`grep -oE '\`(core|docs|scripts)/[^\` ]+\`'` → `test -e`).
  - `git grep -nI -e "<the old literal>"` → no hits. The human supplies the literal via env var `OLD_SECRET` so it is not written into the script.
  
  Add `docs-check` to the Makefile and to `check`. Run it: FAIL.
- [ ] **Step 2:** do the rewrites, moves and scrubs. Rerun `make docs-check`. Expected: PASS.
- [ ] **Step 3: Commit.** `docs: truthful AGENTS/README, docs/ layout, SECURITY.md, scrub credentials`.

### Task 37: Dead code, `freewip`, lint debt

Closes: T-dead (rest).

- [ ] **Step 1:** run `~/go/bin/deadcode ./cmd/... > /tmp/dead-before.txt` (install with `go install golang.org/x/tools/cmd/deadcode@latest` if missing). For each function it lists, either delete it or (for test-only helpers) move it to a `_test.go` file or `export_test.go`. Delete `internal/stt/hotkey` unless the human wants it wired (**HUMAN**; default delete).
- [ ] **Step 2: `freewip`.** Following Part B's stash decision:
  - (a) If the stash is landed, make `go vet -tags freewip ./...` pass.
  - (b) Otherwise, move the still-relevant `chatToResponses` cases from `internal/proxy/free_test.go` into an untagged `translate_request_test.go` and delete the 4 `freewip` files.
- [ ] **Step 3: Lint.** Add `.golangci.yml` enabling `errcheck` (exclude `Close` in tests only), `staticcheck`, `ineffassign`, `unused`. Fix the non-test findings:
  - unchecked `Close` on write paths (`store.go:184,322,486`, `aging/state.go:177-183`, `vpn/netns.go:232,239`)
  - empty branches (`config.go:662`, `vpn/nord.go:177`)
  - `stt/ptt/ptt.go:236` ineffassign
  
  Add `lint` to `make check`.
- [ ] **Step 4: Verify.** `make check` passes, `golangci-lint run ./...` reports 0 issues, and `deadcode ./cmd/...` lists only intentional entries (document them in the commit body).
- [ ] **Step 5: Commit.** `chore: remove dead code, resolve freewip, lint clean`.

### Task 38: Deterministic timing tests

- [ ] **Step 1:** list the sleep-based negative assertions:
  ```bash
  grep -n "time.Sleep" core/internal/notify/webhook_test.go core/internal/admin/admin_test.go core/internal/proxy/command_stream_test.go core/internal/vision/engine_test.go core/internal/proxy/features_backlog_test.go
  ```
- [ ] **Step 2:** replace "sleep then assert nothing happened" with an injected clock or channel, or `testing/synctest` if the go directive is ≥ 1.25 after Task 35. Widen the wall-clock upper bounds (250 ms) to channel-based ordering assertions.
- [ ] **Step 3: Verify.** `cd core && go test -race -count=20 ./internal/quota ./internal/notify ./internal/proxy ./internal/vision` passes, and `go test ./internal/quota` takes under 2 s.
- [ ] **Step 4: Commit.** `test: deterministic timing (injected clocks, no sleep-based negatives)`.

### Task 39: Repo and ops hygiene

Closes: S14, S20, the `/tmp` shim trust issue, `goproxy.sh:189`.

**Files:** `.gitignore`, `goproxy.sh`, `packaging/systemd/goproxy.service` (create a reference unit in the repo; the human installs it), `core/internal/tray/include/` (move the shim header here)

- [ ] **Step 1: `.gitignore`.** Add `core/*.pid`, `.commandcode/`, `config.json*`, `admin-token`, `admin-credentials.json`, `*.ovpn`, `auth.txt`, `request_bodies.log`, `docs/superpowers/specs/`. Remove the dead `app/*` entries.
  - Verify: `git status --short` no longer shows `core/goproxyd.pid` or `.commandcode/`, and `git check-ignore -v core/x.pid .commandcode/a` matches both.
- [ ] **Step 2: `goproxy.sh`.**
  - Generate the ayatana shim header into `core/internal/tray/include/` (in-repo, not `/tmp`), and point `CGO_CFLAGS` and the `.pc` file at it. Update the Makefile's `TRAY_ENV` and the primer command.
  - Fix `pkg-config --exists gtk+-3.0 2>&1 | head -1` to `pkg-config --exists gtk+-3.0`.
  - Stop copying the tray binary to two names.
  - **`cmd_run` must not rebuild:** delete `needs_rebuild`/`cmd_build` from the run path. Building happens only via `./goproxy.sh build`.
  - Verify: `bash -n goproxy.sh`, and `grep -n needs_rebuild goproxy.sh` shows no call inside `cmd_run`.
- [ ] **Step 3: Reference systemd unit** `packaging/systemd/goproxy.service`:
  ```ini
  [Service]
  ExecStart=%h/.local/bin/goproxyd --config %h/.config/goproxy/config.json --data-dir %h/.config/goproxy --admin-token-file %h/.config/goproxy/admin-token
  Restart=on-failure
  RestartSec=5s
  UMask=0077
  NoNewPrivileges=yes
  StandardOutput=journal
  StandardError=journal

  [Unit]
  StartLimitIntervalSec=300
  StartLimitBurst=5
  ```
  Add an `install` target to `goproxy.sh` that copies the built binary to `~/.local/bin/goproxyd`. **HUMAN** installs the unit and runs `systemctl --user daemon-reload`.
- [ ] **Step 4: Commit.** `chore: gitignore secrets/pids, no rebuild-on-run, hardened reference unit, in-repo tray shim`.

### Task 40: Coverage for the remaining critical untested functions

**Files:** tests only.

| Function | Test file | Must cover |
|---|---|---|
| `admin/session.go handleChangePassword` | covered by Task 5; confirm ≥ 80% | — |
| `accounts.(*Registry).Test` | `accounts/test_gate_test.go` | OpenCode ok/401/catalog-fail; Command Code entitled/not-entitled; Open-Design ok/revoked |
| `proxy.pipeCommandAsResponses` | `proxy/command_responses_test.go` | streaming text; tool call; gateway error mid-stream |
| `config.(*Config).Validate` | `config/validate_table_test.go` | every `return fmt.Errorf` branch (table-driven) |
| `proxy/response_capture.go Put` | `proxy/response_capture_test.go` | cap enforcement; eviction; redaction applied |
| `stt/ptt` state machine (`loop`, `begin`, `finish`) | `stt/ptt/ptt_fake_test.go` | fake recorder and engine: start→stop→deliver; cancel; error path |

- [ ] **Step 1:** write the tests. Each must fail first if you temporarily break the function under test; check this once per file by negating one condition, then revert.
- [ ] **Step 2: Verify.**
  ```bash
  cd core && go test -coverprofile=/tmp/c.out ./... && go tool cover -func=/tmp/c.out | grep -E 'handleChangePassword|Registry\) Test|pipeCommandAsResponses|Validate|response_capture.go.*Put|ptt.go'
  ```
  Expected: each ≥ 70%.
- [ ] **Step 3: Commit.** `test: cover critical untested paths`.

---

## Appendix A: Things verified clean (do NOT "fix" these)

- AES-GCM uses a fresh random salt and nonce per save (no nonce reuse). `VerifyPassword` is constant-time. Config, state and credential files the code writes are 0600 and written atomically (single writer).
- All admin `/api/*` routes except `/api/auth/*` go through `s.auth`. SSE is authenticated and capped at 32 subscribers. Body limits are 4/10 MiB. Server `ReadHeaderTimeout` and `IdleTimeout` are set.
- Web UI: strict CSP, `frame-ancestors 'none'`, XFO DENY, nosniff. Request, model and error data is escaped via `escapeHtml`.
- The proxy strips client `Authorization`/`x-api-key` before forwarding. There is no `InsecureSkipVerify`. Docker is invoked with argv (no shell); container names are sanitized.
- Command Code SSE is incremental (BUGS B1 fixed and not regressed). Parallel tool calls in `translateChatStreamToResponses` have stable indices. The plan-gate 403 fails over and is remembered.
- Advisory Open-Design control-plane readings never drive routing, cooldowns or demotions. No control key means no billing request.
- `go vet` is clean, and `go test -race ./...` passes on every package except the cgo tray (env-dependent) at `d1552ff`.

## Appendix B: Stale hard-coded data (2026-12-14 capture of `opencode.ai/zen/go/v1/models`)

| Location | Hard-coded | Live |
|---|---|---|
| `prices.go:27` deepseek-v4-pro | 0.435 / 0.87 / 0.003625 (MiMo's prices) | 0.66 / 1.98 / 0.022; ×2 Mon–Fri 01–04 and 06–10 UTC |
| `prices.go:28` deepseek-v4-flash | 0.14 / 0.28 | Removed upstream; deepseek-v4.1-flash is 0.15 / 0.60 / 0.003, peak ×2 |
| `prices.go:10` gpt-5.6-luna | flat 0.20 / 1.20 | above 272k context: 0.40 / 1.80; cache write {30m: 0.25, 12h: 0.50} |
| `prices.go` dead rows | grok-4.5, glm-5.2, glm-5.1, kimi-k2.7-code, kimi-k2.6, kimi-k2.5, mimo-v2.5(-pro), minimax-m2.7, minimax-m2.5, qwen3.7-max, qwen3.6-plus, hy3 | not in the OpenCode catalog |
| missing price rows | 30 of 37 models use the flat $0.5/M | includes 4 free models (iceman, beam, subq-savant, muse-ember) |
| `protocols.go` | default "chat" | Responses: grok-4.7, gpt-6-luna, subq-savant-1.4-free, muse-ember-1.1-free. Messages: claude-haiku-5-5, qwen3.8-flash, qwen4-max. Not proxyable: gemini-4-argon, jev-1.14, gemini-decision-1, gpt-6-luna-decision, the 3 embedding models |
| `model_facts.go` context | gpt-5.6-luna 1,000,000 | context 1,050,000, **input 922,000**; hy4/hy4-flash input 983,040; 28 of 37 live models missing |
| muse-spark max output | forced to 256000 (`route.go:158-190,2306-2316`) | 131072 |
| `command_goat.go` vision `glm53` (applied cross-provider) | true | OpenCode glm-5.3 input is text-only |
| `docs.go:106` TTL | 24 h | AGENTS.md says 4 h |
| `testdata/models.json` | 29 ids, old shape | 19 removed, 27 new, object-shaped `modalities` |

## Appendix C: Evidence artifacts

The 2026-12-14 audit's reproduction tests were overlay-only. They lived in `/tmp/claude-1000/s/201020516176/scratchpad/{probe,probes,forkA,forkb}/` and may be gone after a reboot. Every task above restates the reproduction as its own failing test, so these artifacts are not needed to execute the plan.
