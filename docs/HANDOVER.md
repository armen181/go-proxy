# GoProxy: project overview and handover

Written 2026-12-22 for the next engineer or coding model. Read this file
first, then `AGENTS.md` (the binding rules), then the docs it points to.
Everything here was true when written; check the code before relying on a
detail, and check `git log` for what changed since.

No secrets are in this file. Passwords, keys and network addresses of the
owner's machines are **not** written anywhere in the repository: ask the
owner when a task really needs one.

---

## 0. First ten minutes (for a coding model)

1. Read `AGENTS.md` (layout, endpoints, auth, safety rules). It is binding.
2. Read sections 6 (current state), 9 (rules and owner preferences) and 10
   (measured facts and traps) of this file.
3. Work in a git worktree on a feature branch, never in the main folder
   (section 6.2) and never on `main`.
4. Run `make check` before you say anything is done.
5. Ask the owner before: restarting or redeploying the live service, any
   `git push`, touching any remote PC or the Orange Pi, spending provider
   quota on real requests.

---

## 1. What GoProxy is

GoProxy is a local proxy in front of LLM providers, run by one owner for
their own machines. Coding agents (opencode, DeepSeek Harness, Codex, Claude
Code, a phone app) send OpenAI- or Anthropic-style requests to GoProxy;
GoProxy picks an account, rewrites auth, forwards, and fails over to another
account or provider when one is out of quota, so the agents never stop.

Providers:

- **OpenCode Go** (`https://opencode.ai/zen/go`): subscription accounts with
  rolling (5 h), weekly and monthly dollar windows.
- **Open-Design / AMR link** (`https://amr-link.open-design.ai/v1` for models,
  `https://amr-api.open-design.ai` for plan usage): the provider the owner
  uses most now. Two accounts are configured; at the time of writing one is
  benched for quota and one serves everything.
- **Command Code GOAT** (`https://api.commandcode.ai`, gateway
  `POST /alpha/generate`, converted to OpenAI chat).

The daemon `goproxyd` (Go) runs the proxy, a quota poller, an admin REST/SSE
API and an embedded web UI (vanilla JS, no build step). Version 1.0.0 was
released on 2026-12-16 and 1.1.0 on 2026-12-23; development continues on
feature branches (section 6).

Main model in use: `deepseek-v4.1-flash` (1M context). On Open-Design GoProxy
sends it as `deepseek-v4.1-flash-1214` (`openDesignModelUpgrades` in
`core/internal/proxy/backend_opendesign.go`); on OpenCode Go the plain id
already serves that build.

Clients and where they run:

- **opencode** on the owner's PC ("HP" in GoProxy's Remote PCs) and on a
  test PC ("i5"), set up by GoProxy's Setup OpenCode.
- **DeepSeek Harness (DSH)**, `@deepseek-ai/dsh` 0.3.0-rc.4 (developer
  preview), set up on Remote PCs by GoProxy's Set up DSH, with a web UI that
  GoProxy proxies through its own "DSH gateway" port.
- **codeview**, the owner's Android app: uses the phone API (`docs/API.md`).
- MCP clients (opencode, DSH, Claude Code, Codex): use GoProxy's MCP server
  to run commands on Remote PCs.

---

## 2. Architecture

```
clients ──► proxy listener :4880 ──► auth (proxy token / API user key)
                                   ├─ /v1/* and /<provider>/v1/*: inference
                                   ├─ /mcp: MCP server (MCP keys only)
                                   ├─ /console/*, /zen/go/v1/usage: opencode sign-in and usage
                                   └─ /skills, /skill.md, /llms.txt, /.well-known/skills/*
           inference path (internal/proxy/inference.go, serveInference):
             read body (cap) → extract model → session ctx (opencode headers,
             DSH pseudo-session) → protocol translation (chat ↔ responses) →
             clamp output cap → sanitize tool flow → context guard (truncate
             oldest turns over the window) → cache guard block check →
             peak-hour pause (hold or 429) → API-user limits → tool-result
             aging → vision bridge → image shrink → quota wait → router
             candidates → failover loop (internal/proxy/failover.go) →
             backend per provider (request shape, auth, model id) → upstream
             transport (one connection per in-flight request, VPN tunnel per
             account when enabled) → relay (SSE / JSON, translation back,
             token accounting) → request record, session stats, cache watch

admin listener :4881 ──► web UI (/) and /api/* (web login, admin token, device tokens)
DSH gateway   :4882 ──► /pc/{id}/dsh/ only: a PC's DSH web UI over SSH, own cookie
background ──► quota poller, catalog refresh (stale-on-error), PC status checks
               (driven by the web UI while the Remote PCs page is open), VPN
               containers (Docker), notifications, low-write flusher
```

Ports are defaults (`settings.proxyPort`, `adminPort`, `dshGatewayPort`).
Non-loopback binds need auth configured (`SECURITY.md`).

---

## 3. Code map

`AGENTS.md` has the full layout table. Size (non-test / test lines of Go) and
where to start reading:

| Package | Lines | Start with |
|---|---|---|
| `internal/proxy` | 10.0k / 13.7k | `inference.go` (serveInference), `failover.go`, `backend_*.go`, `transport.go`, `sessions_peak.go`, `context_guard*.go` |
| `internal/admin` | 8.8k / 12.7k | `admin.go` (route table), `machines.go`, `mcp.go`, `dshproxy.go`, `settings*.go`, `state.go`, `openapi.json` |
| `internal/upstream` | 6.2k / 4.4k | `client.go`, `open_design*.go`, `command.go`, `transport.go`, `exclusive.go` |
| `internal/machines` | 5.3k / 4.1k | `machines.go`, `actions.go`, `status.go`, `dsh.go`, `dshpatch.go`, `dshplugin.go` (+ `dshplugin/` JS), `mcp.go`, `grants.go` |
| `internal/store` | 3.3k / 2.6k | request log, bodies log, `state.json` |
| `internal/stt` | 3.3k / 1.9k | dictation for the tray (FLAC encoder) |
| `internal/config` | 2.8k / 3.4k | `config.go` (Config, Settings, Validate, Normalize), `mcp.go`, `model_facts.go`, `prices.go` |
| `internal/vpn` | 2.3k / 0.8k | `docker.go` (DockerManager), `image.go`, `country.go`, `nord.go`, `entrypoint.sh`, `Dockerfile` |
| `internal/vision` | 2.1k / 1.4k | image bridge for text-only models |
| `cmd/goproxyd` | 1.3k / 0.5k | `main.go`: flags, secrets, listeners, wiring |
| others | < 1.2k each | `sshx`, `accounts`, `console`, `aging`, `mcp`, `imageshrink`, `quota`, `users`, `router`, `sessions`, `web`, `cachewatch`, `terminal`, `trayclient`, `usagepool`, `pricing`, `peak`, `netguard`; `cmd/goproxy-tray` (cgo) |

Web UI: `core/internal/web/web/` (`app.js` ~10k lines, `styles.css`,
`mobile.css`, `api.js`, `state.js`, `charts.js`), about 14k lines in all,
embedded into the binary. There are about 1600 Go test functions.

Docs: `docs/architecture.md`, `docs/runbook.md` (operations, every feature),
`docs/API.md` (phone API), `docs/docker.md`, `docs/adr/` (3 ADRs),
`docs/design/` (requirement docs), `docs/superpowers/specs/` (design specs
of the features built since 2026-12-15), `docs/releases/`, `CHANGELOG.md`,
`SECURITY.md`.

---

## 4. Features (what to know before changing them)

### 4.1 Accounts, routing, failover, quota

- The router (`internal/router`) orders candidate accounts per model; the
  failover loop (`internal/proxy/failover.go`) tries them in order.
- Accounts out of quota or rate-limited are **benched** until their window
  resets (`CooldownReason`); the quota poller reads usage per provider.
  `settings.switchThreshold` (default 0.8) benches an account early.
- Limit errors bench and fail over silently: the owner never wants to see
  "insufficient balance" while another account can serve.
- When every account is limited, a streaming request **waits** for the
  first account to come back (`settings.quotaWaitHours`, default 12; SSE
  comments every 15 s keep it open). Longer waits are answered at once with
  429 and the reset time.
- Since 2026-12-21: a failing account's **real** error goes to the client
  (not "all accounts out of quota" because another account is benched); the
  all-limited reply is kept for a fallback to another provider after the
  pinned provider is limited (test `TestFailoverLastAccountAuthErrorAfterLimitGivesCleanMessage`).
- Open-Design's 400 `[code=upstream_error] The request could not be
  completed.` is treated as a temporary provider error: next account, or
  one retry on the same account, then 502 (clients retry 5xx, not 400).
- Every failed try is logged: account, HTTP status, error text, Open-Design
  `x-request-id` and `cf-ray`, seconds until failure, and the request's
  shape (size, est. tokens, messages, tool results, images, tools, output
  limit, effort, stream). Never request text.
- Cross-provider failover is a setting (`settings.crossProviderFailover`).

### 4.2 Upstream transport

- HTTP/2 is forced to providers (`upstream.NewTransport`). Since
  2026-12-21 inference requests go through `upstream.ExclusiveTransport`:
  **one connection per in-flight request**, reused afterwards. Reason and
  numbers in section 10.1. Usage polls and catalogs keep the shared
  transport.
- Per-account VPN egress goes through the account's Docker tunnel proxy
  (`internal/proxy/transport.go`, `sendViaTunnel`), also exclusive per request.

### 4.3 Sessions, peak-hour pause, cache guard, context guard

- `internal/sessions` tracks opencode sessions (opencode sends
  `x-opencode-session-id`; DSH sends no session id, so all DSH traffic of a
  PC is one pseudo-session "DeepSeek Harness on <PC>").
- **Pause in peak hours** (per session; default for new sessions in
  `settings.peakHours.pauseNewSessions`): DeepSeek's peak windows
  (`internal/peak`, default Mon–Fri 01:00–04:00 and 06:00–10:00 UTC). A
  streaming request is held open (visible notice chunk, then SSE comments
  every 15 s) until the window ends, at most `peakStreamHoldMax` (12 h since
  2026-12-21). Non-streaming requests are held 280 s then answered 429 with
  Retry-After 900 (tuned to opencode, section 10.4).
- **Cache guard** (`internal/cachewatch`): blocks a session whose prompt
  cache keeps missing (expensive on long contexts); unblock in the UI.
- **Context guard** (`internal/proxy/context_guard*.go`): truncates the
  oldest turns when a request exceeds the model window (keeps system,
  newest, tool-turn atomicity; stable cut point so the provider cache keeps
  hitting). Big sessions live here: see section 8.2.

### 4.4 Statistics, dashboard, request log

- Request records (`internal/store`) feed Statistics (`/api/stats/*`):
  totals, speed, first token, sessions, provider limits, failed requests,
  per user. Request bodies are stored only with `captureBodies` on.
- Dashboard: provider cards with percent, 5-minute health line, live
  requests with speed.

### 4.5 Remote PCs (`internal/machines`, `internal/sshx`, `internal/terminal`)

- Add a Linux/macOS PC over SSH (host key pinned after the owner compares
  the fingerprint; GoProxy installs its own SSH key). Status check, activity
  log, browser terminal (websocket → SSH PTY), Models per PC, wait for the
  first answer per PC.
- **Setup OpenCode**: installs/updates opencode 2, connects it to GoProxy
  (own API user per PC), default model, web UI with password, optional MCP
  access (own MCP key).
- **Set up DSH** ("Connect to GoProxy" when installed but not connected):
  installs Node 24 + DSH under `~/.local/share/goproxy/dsh` (~1.1 GB, no
  sudo, nodejs.org checksums), writes GoProxy's entries into
  `~/.dsh/cordis.patch.yml` (provider `goproxy`, default model, MCP server
  `goproxy-pcs`, the quota plugin row), the key into `~/.dsh/.env`, a user
  service `goproxy-dsh.service` running `dsh --profile web`. Update DSH,
  Restart web UI, Disconnect. Since 2026-12-21 every DSH action and the
  Models / wait save rewrite GoProxy's provider settings and the plugin
  (`dshRefresh`), so a new GoProxy reaches DSH without manual edits.
- **Open DSH** goes through the DSH gateway port: GoProxy signs in to DSH
  server-side; the browser never sees DSH's token; DSH pages never share an
  origin with the admin UI (its localStorage holds the login).
- **Quota plugin** (`internal/machines/dshplugin/`): a DSH client plugin in
  the composer bar showing `51% · 69%` (5-hour · 7-day), each coloured
  (green < 50, amber 50–68, red ≥ 69 or full), panel with windows, resets,
  accounts. Numbers come from `goproxy/quota.json`, answered by the gateway
  behind its cookie (`serveDSHQuota` in `internal/admin/dshproxy.go`).
- GoProxy warns when DSH's own web-profile patch
  (`~/.dsh/profiles/web/cordis.patch.yml`) defines a provider named
  `goproxy`, which would replace GoProxy's (`dshOverrideSh`).

### 4.6 MCP server for Remote PCs (`internal/mcp`)

- `POST /mcp`, stateless JSON-RPC, off by default. Tools `list_pcs`,
  `run_command`, `get_ssh_access` (temporary `authorized_keys` line with
  expiry), 4 commands at a time, activity log with the key's name.
- MCP keys (`gpm_…`, stored as SHA-256) list PCs or have `allMachines`
  (every PC, also ones added later). Turning on all-PCs needs the password
  re-check; narrowing ends calls and revokes SSH access on removed PCs.

### 4.7 VPN (`internal/vpn`)

- Global VPN (NordVPN service credentials) or per-account `.ovpn`; each
  enabled account gets its own Docker container (`goproxy-vpn` image, OpenVPN
  + tinyproxy, max 3). GoProxy builds the image itself (embedded Dockerfile
  and entrypoint, label `goproxy.vpn.hash`).
- Exit country for the Global VPN (`settings.globalVpn.country`, list from
  `GET /api/vpn/countries`, NordVPN API, cached a day). With a country set,
  no fallback to other countries; containers carry `goproxy.vpn.country` and
  are replaced when it changes.
- A tunnel counts as connected only once `tun0` is up; until then its account
  is "connecting" and gets no requests. A reconciler looks every 30 s and
  replaces dead containers, waiting longer after each failure (30 s to 10 min).
  Containers have no docker restart policy: docker would publish a new port that
  GoProxy does not know. No docker call or wait may run under `m.mu`: every
  proxied request takes that lock.
- The NetNS code path is legacy.

### 4.8 Other

- Docker image of GoProxy itself, **low-write mode** for SD cards (logs and
  caches in RAM, 200 MB cap, usage summary every 30 min), `docs/docker.md`.
- Tray app `cmd/goproxy-tray` (standalone, cgo, push-to-talk dictation via
  `internal/stt`).
- Vision bridge, tool-result aging, image shrink, notifications, API users
  with limits, device tokens for the phone, opencode sign-in server
  (`/console/*`), OpenAPI at `/api/openapi.json`.

---

## 5. Build, test, run, release

```bash
./goproxy.sh build        # go vet + build goproxyd (and the tray if gtk is there)
make check                # gofmt check, go vet, golangci-lint v2, race tests, docs check, version test
cd core && go test ./internal/proxy -run TestName -count=1
```

- Go module `github.com/goproxy/goproxy-core` in `core/`. `go.mod` has one line,
  `go 1.27.5`: the full version, so that an older installed Go downloads it. With
  `go 1.27`, a PC with 1.27.1 builds on the older standard library. Keep it equal
  to `GO_IMAGE` in the `Dockerfile`.
- Tests are hermetic: `httptest` fakes, `internal/upstream/upstreamtest`,
  `internal/sshx/sshtest` (a real SSH server running scripts as the current
  user with `HOME` and `PATH` of its own; it now ships stub `systemctl`,
  `launchctl`, `loginctl`, see section 10.6). Never use ports 4880–4882 in
  tests.
- Version: `scripts/version.sh` (`1.0.0-dev+<commit>` for dev builds).
- CI (`.github/workflows/ci.yml`, pull requests only): make check, `go mod
  tidy -diff`, Windows/macOS compile check, govulncheck, gitleaks (with
  `.gitleaksignore`). Release files are built only for a `v*` tag
  (`release.yml`); see `docs/runbook.md` "Release" and `scripts/release.sh`.

---

## 6. Current state (2026-12-22)

### 6.1 Branches and pull requests (GitHub `armen181/go-proxy`, public)

- `main` = release 1.0.0 (`0460ee6`).
- **PR #3** `feature/dsh-remote-pcs` → `main`, open, checks green: DSH on
  Remote PCs, MCP all-PCs keys, wait for quota, clear errors, failed card,
  Open-Design benching, CI fixes. The owner merges; agents cannot push to
  `main`.
- **`fix/vpn-image`** (local only, not pushed): 11 commits on top of PR #3:
  VPN image build, exit country, one connection per request, DSH override
  warning, hermetic test stubs, quota colours and numbers-only control,
  real-error-instead-of-all-limited, upstream_error retry, failure logging,
  12 h DSH hold and `dshRefresh`. Next step: push it and open a PR (ask
  first), or add it to PR #3 if the owner prefers.
- Old branches: `backup/docker-low-write-original` and `feature/remote-pcs`
  are for this computer only: **never push them**. The repository is public:
  look through every new commit for names, addresses and secrets before a push.
- Many `.claude/worktrees/agent-*` worktrees are leftovers of earlier agent
  runs; ask before removing any.

### 6.2 The live install on the owner's PC

- Runs as the systemd **user** service `goproxy.service` via `goproxy.sh
  run`, binary `core/goproxyd` in the **main folder**
  `~/IdeaProjects/go-proxy` (branch `feature/mcp-and-skills`, fast-forwarded
  to `7113dfb`). Live version `1.0.0-dev+7113dfb`.
- Config and data in `~/.config/goproxy/`: **agents must not read, print or
  change it** (AGENTS.md).
- Deploy (only with the owner's yes, every time), from the main folder:

```bash
set -e
cd ~/IdeaProjects/go-proxy
test -z "$(git status --short)"                 # main folder must be clean
git merge --ff-only <feature-branch>            # stop and ask if this fails
V=$(scripts/version.sh)
(cd core && go build -trimpath -ldflags "-s -w -X main.Version=$V" -o goproxyd.new ./cmd/goproxyd)
cp -p core/goproxyd core/goproxyd.bak-$(date +%Y%m%d-%H%M%S)
mv core/goproxyd.new core/goproxyd
systemctl --user restart goproxy.service
```

  Chain with `&&` / `set -e`: once a failed fast-forward chained with `;`
  deployed someone else's commit. Other sessions commit in the main folder
  too, so a fast-forward can fail: stop and ask.
- Rollback: `cp --remove-destination core/goproxyd.bak-<stamp> core/goproxyd
  && systemctl --user restart goproxy.service`. Recent backups exist for
  each deploy of 2026-12-19…21. Swap only the binary, never the checkout: the
  current `goproxy.sh` works with older binaries too.
- Rolling back to `7113dfb` or older, which know only a plaintext web UI
  password:
  - They start on the migrated `admin-credentials.json` as it is. Its
    `password` value (`rollback-only-…`) is then the web UI login. To keep the
    old password instead, before the restart:
    `cp -p ~/.config/goproxy/admin-credentials.json.bak ~/.config/goproxy/admin-credentials.json`
    (the `.bak` exists until the password is changed). Updating again later
    brings the real login back.
  - With an encrypted config they need the password passed to them.
    `goproxy.sh run` does that; the unit in `packaging/systemd` and Docker do
    not (set `GOPROXY_PASSWORD` there).
- A restart cuts in-flight requests; opencode retries.

### 6.3 Other machines

- **HP** (the owner's PC, also a Remote PC in GoProxy): opencode and DSH set
  up by GoProxy. DSH web UI service `goproxy-dsh.service`. Pending: press
  **Restart web UI** (or Set up DSH) once so DSH gets the 12 h 30 min idle
  limit and the numbers-only quota plugin. The owner's old DSH experiment
  (`~/.local/bin/dsh-deepseek`, `dsh-qwen`, `~/.dsh/profiles/web/…`,
  `~/.dsh/overlays/…`) was edited on 2026-12-21 so its provider is called
  `goproxy-messages` (backups next to the files).
- **i5** test PC: opencode and DSH were set up for testing. Use only with
  the owner's permission.
- **Orange Pi 5**: a second, separate GoProxy in Docker (release image,
  low-write mode) next to Home Assistant and another container. Never touch
  Home Assistant, the other container or Docker settings; ask before every
  change there.

---

## 7. Recent work (2026-12-15 … 2026-12-21), newest first

| Commit | What and why |
|---|---|
| `7113dfb` | DSH waits 12 h 30 min between reply parts; GoProxy holds a paused stream up to 12 h. A peak pause ended DSH turns after 15 min ("pi-ai stream idle timeout after 900000ms"): GoProxy's keep-alive SSE comments are skipped by DSH. `dshRefresh` on every DSH action. |
| `8dba2e4` | Failed tries log provider ids, time, request shape (section 4.1). |
| `132c7cc` | Open-Design `upstream_error` 400: retry once / next account, else 502. |
| `e6eb23a` | A failing account's real error instead of "all accounts out of quota" when another account is benched (that reply said "next available in 31 h" and made opencode stop). |
| `d0dbe28`, `af7b193` | DSH quota control: numbers only, own colours. |
| `d048ea0` | Test fake PC gets stub service managers: admin DSH tests had stopped and disabled the owner's real DSH service three times. |
| `f075814` | Warn when DSH's web-profile patch replaces GoProxy's provider (it made DSH never reach GoProxy). |
| `03a2fdc` | One connection per in-flight upstream request (section 10.1). |
| `1d8e3ea`, `a7df9d9` | VPN exit country; GoProxy builds the `goproxy-vpn` image itself (enabling a VPN failed with "Unable to find image"). |
| `342bc13` … `3842d87` | CI: Go toolchain from go.mod's toolchain line, flaky state tests wait for background refresh, gitleaks ignores six verified false positives. |
| `596874b` | MCP keys for all PCs (`allMachines`, `mcpAllMachines`). |
| `498ae7b`, `5f83b32` | DSH quota plugin, Connect to GoProxy UX. |
| earlier (PR #3) | DSH on Remote PCs (install, gateway, MCP, sessions), Setup OpenCode MCP, wait for quota, clear errors, failed card, Open-Design threshold benching, dashboard health. |

Full detail: `CHANGELOG.md` (Unreleased) and the commit messages, which
always explain why.

---

## 8. Known problems and open questions

### 8.1 Open-Design `upstream_error`

400 `[code=upstream_error] The request could not be completed.` after ~25 s,
about 4 in 4000 requests, always with same-size requests succeeding right
before and after. Root cause unknown (Open-Design side). The new failure log
(`./goproxy.sh logs 500 | grep -E "retrying once|failed \(HTTP"`) records
request ids, timing and shape; collect several, compare shapes with working
requests, and give the owner the request ids for an Open-Design report. The
owner explicitly does **not** accept "we just retry" as the solution.

### 8.2 Very large sessions are slow

One opencode session reached ~1.04M estimated tokens; the context guard cut
each request to ~670k. Measured directly on Open-Design (no GoProxy):
first token after ~13–14 s per 100k input tokens (78 s at 590k), and a full
cache hit saves cost but **not** time. `settings.compactAtTokens` starts the
clients' own compaction earlier (e.g. 150–200k), trading early history for
speed and cost:

- **opencode** gets a smaller `limit.input` (`console/document.go`). opencode
  2.5.1 keeps 15% of that window free, and at least 16000 tokens when it is
  32000 or larger.
- **DSH** gets one policy per model in the home patch, row `compaction-basic`,
  marked `# set by GoProxy`. Each has a `retainRatio` too: DSH refuses the
  whole plugin when a threshold is not above it. The owner's own policies stay
  and win. **This does not reach the DSH web UI:** its agent presets
  (`preset-standard` …) bring their own compaction plugin, which no home patch
  row can address without copying the whole preset (checked with DSH
  0.2.2-rc.1's own patch code). It works for profiles that use DSH's base row.

### 8.3 Smaller items

- PC status is checked by the web UI while the Remote PCs page is open; right
  after a GoProxy restart PCs show offline until a check runs.
- Job history of Remote PCs is in memory only; a restart loses it.
- A PC's old MCP key is retired when Setup's job starts, not when it ends.
- Sessions from operator-token tickets last 12 h.
- Go's HTTP/1.1 client is reset by Open-Design's Cloudflare front (Python's
  HTTP/1.1 works); HTTP/2 is used, so this is only a curiosity.
- Unclear: something on the owner's PC probes a local Python service on
  port 8000 (`/health`, `/v1/models`); not GoProxy.
- Offered to the owner and not answered: a "Change password" button in
  Settings; a release text for the Orange Pi; removing leftover worktrees.
- Credentials were pasted into chat sessions during debugging; the owner
  was advised to rotate them. Do not ask for them again unless needed.

---

## 9. Rules, safety and owner preferences

Binding (from `AGENTS.md` and the owner):

- Never read, print or change `~/.config/goproxy/` or `~/.commandcode/`.
- Do not start, stop, restart or rebuild a live service without the owner's
  explicit yes **each time**. This includes `goproxy.service`,
  `goproxy-dsh.service`, Docker containers on any machine.
- Tests and scripts never call a running daemon's ports or provider APIs.
  Real requests (direct to a provider or through the live GoProxy) only
  when the owner asks, with a cost estimate first.
- Never push to `main`/`master`, never force-push, never delete remote
  branches; push only with the owner's yes; changes reach `main` through a
  PR the owner merges.
- Never log keys, tokens, passwords, prompts or responses (ids, counts,
  sizes, model names are fine). Secrets only via 0600 files or env vars,
  never in argv. No real-looking keys in code, docs or commits (`sk-test-…`).
- JSON additions backward compatible (`omitempty`); old `config.json` and
  `state.json` must load.
- Commit messages `<type>(<area>): <summary>`, body explains why.

How the owner likes to work:

- Short, plain English answers; the owner writes informal English with
  typos. Lead with the result; tables for comparisons.
- Everything through GoProxy's own flows and one-button UX: no manual steps
  on PCs. A fix that needs a manual edit is not finished.
- Mobile-friendly web UI (every page also at 390 px wide); the phone API
  must cover what the web UI can do (the codeview app uses it).
- Test-first; mutation-check new rules (break the rule, see a test fail);
  check UI changes in a real browser (Playwright is installed) at desktop
  and phone size; verify on real devices only with permission.
- Ask before installing or restarting; report rollback commands.
- Root causes over workarounds (see 8.1). Measure before concluding.

---

## 10. Measured facts and traps

### 10.1 Shared HTTP/2 connection (fixed in `03a2fdc`)

Go puts parallel requests to one host on one HTTP/2 connection. Through
Open-Design's Cloudflare front, parallel uploads on one connection crawl:
three ~147k-token requests plus a ~98k-token probe: shared connection, probe
upload 35 s, first token 39 s; separate connections, 4.5 s and 11 s; through
GoProxy after the fix, 9.6–15 s. Keep `ExclusiveTransport` for inference.

### 10.2 Open-Design

- Model plane `…/v1` is OpenAI-compatible; errors are
  `{"error":{"code","message":"[code=…] …","type"}}`; known codes:
  `tier_limit_exceeded` (concurrency), `tier_request_kind_not_entitled`
  (plan gate), `upstream_error` (backend failure).
- Responses carry `x-request-id` and `cf-ray`.
- `deepseek-v4.1-flash-1214`: output 120–170 tokens/s at any context size;
  prefill dominates large prompts (8.2).

### 10.3 DSH (DeepSeek Harness 0.3.0-rc.4)

- Node `^24.22.3 || >=26.13.1`; home `~/.dsh`; config is layered YAML
  patches: bundles, then `~/.dsh/cordis.patch.yml` (GoProxy's entries live
  here, the owner's entries are kept), then the profile's own
  `~/.dsh/profiles/web/cordis.patch.yml`, which **wins** over the home patch.
- pi-ai provider options: `timeoutMs` = SDK timeout until the response
  starts; `streamIdleTimeoutMs` = max gap between reply parts (SSE comments
  do not count); DSH accepts up to 2^31−1 ms.
- Web UI token is new at each start; cookie SameSite=Strict, 30 days.
- No session id in requests; 2 requests per prompt (title + main); sends
  `max_completion_tokens` 128000 unless the model has `maxTokens`.
- Client plugins: `window.__ModuleLoader__.load({id, factory})`, React via
  `require("react")`, slot `conversation.composer.dock` (DSH's own items are
  order 0 and 1).

### 10.4 opencode (2.5.x)

Waits 5 minutes for response headers; honors Retry-After up to 15 minutes;
gives up after 11 retries; retries 5xx and 429 but not 400. Reads usage and
quota from GoProxy's `/zen/go/v1/usage` and the console API.

### 10.5 CI

Both workflows install the version in go.mod's `go` line, a full version such
as 1.27.5 (govulncheck failed on Go's own source when the `go` on PATH was
older). gitleaks findings are allow-listed by fingerprint in
`.gitleaksignore` (only verified false positives).

### 10.6 Tests that touch the real machine

`sshtest` runs scripts as the developer's user; scripts default
`XDG_RUNTIME_DIR` to the real one, so a real `systemctl --user` reaches the
developer's services. `sshtest.Start` now puts stub `systemctl`,
`launchctl`, `loginctl` first on the fake PC's PATH. Keep it that way; a
test that needs behaviour installs its own fake over the stub.

---

## 11. Improvement backlog (suggested order)

1. **Ship what exists**: push `fix/vpn-image`, open a PR (or add to PR #3),
   get checks green, owner merges. Then plan release 1.1.0
   (`docs/runbook.md` "Release").
2. **Find the `upstream_error` cause** from the new logs (8.1). If failing
   requests share a shape (size, images, tool results), work around it in
   GoProxy; otherwise prepare the report for Open-Design.
3. **Earlier auto-compaction for long sessions** (8.2): per-PC or global
   "compact at N tokens", written into opencode's provider config by Setup
   OpenCode and into DSH's models by Set up DSH; show estimated speed/cost
   impact in the UI.
4. **Server-side PC status checks** after a restart and on an interval,
   instead of relying on an open browser page (8.3).
5. **Persist Remote PC job history** (small JSON ring, respecting low-write
   mode).
6. **DSH plugin/settings version check**: show "DSH settings are older than
   this GoProxy, press Restart web UI" when the plugin hash or provider
   settings on a PC differ from GoProxy's.
7. **Peak-hold keep-alive that clients count** (e.g. empty-delta chunks for
   chat clients) so idle limits do not need to be hours long; measure with
   opencode and DSH first.
8. **Security hygiene**: plaintext config warning (encrypt with
   `--password-file`), data files with mode 0644 (the daemon warns at start),
   key rotation after the debugging sessions.
9. Remove the legacy NetNS VPN path once Docker egress has been the only
   path for a while (`docs/adr/0002`).
10. Tidy leftover worktrees and stale branches (ask first).

---

## 12. Glossary

- **Bench / benched**: an account taken out of rotation until a time (limit
  reset or cooldown).
- **Pinned provider**: a request to `/<provider>/v1/*` or a model id with a
  provider prefix; it only uses that provider (plus cross-provider fallback
  when enabled).
- **Home patch / profile patch**: DSH's `~/.dsh/cordis.patch.yml` and
  `~/.dsh/profiles/<profile>/cordis.patch.yml`.
- **DSH gateway**: GoProxy's third listener that serves a PC's DSH web UI.
- **Low-write mode**: keeps logs and caches in memory for SD-card machines.
- **Owner**: the single user of this GoProxy; all decisions about pushes,
  restarts, remote machines and spending are theirs.
