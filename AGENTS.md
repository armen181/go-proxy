# GoProxy — guide for contributors and coding agents

New here? `docs/HANDOVER.md` has the project overview, the current state
(branches, the live install), recent work, known problems and the improvement
backlog. This file stays the binding set of rules.

## What it is

GoProxy is a local proxy in front of three LLM providers. Clients (opencode,
Codex, Claude Code, phone apps) send requests to GoProxy. GoProxy picks an
account, rewrites auth, forwards the request, and fails over to another
account or provider when one is out of quota.

- **OpenCode Go** (`https://opencode.ai/zen/go`): subscription accounts with
  rolling, weekly and monthly dollar windows.
- **Command Code GOAT** (`https://api.commandcode.ai`): accounts on the GOAT
  plan. Requests go through the gateway `POST /alpha/generate` and are converted
  to OpenAI chat.
- **Open-Design** (Coding Plan): an OpenAI-compatible model plane
  (`https://amr-link.open-design.ai/v1`) plus a control plane
  (`https://amr-api.open-design.ai`) that reports plan limits. Its reading counts
  for the switch threshold and the full-limit check like any other (an account
  without a control key is not judged), but its polls never lift a bench the
  provider caused. Signing in for usage uses a device flow
  (`core/internal/upstream/open_design_device.go`).

The daemon `goproxyd` runs the proxy, the quota poller, the admin REST/SSE API
and the embedded web UI. It is single-user and designed for one machine. LAN
access is possible only with auth configured (see `SECURITY.md`).

## Layout

| Path | Contents |
|---|---|
| `core/cmd/goproxyd/` | daemon entry: flags, secret resolution, listeners, wiring |
| `core/cmd/goproxy-tray/` | standalone tray and push-to-talk (cgo). The daemon never starts it; `--url` points it at any GoProxy |
| `core/internal/trayclient/` | the tray's event client: device token, `/api/events` ticket, reconnect (no cgo) |
| `core/internal/proxy/` | hot path: inference routing, retries, translators, cache guard, replay |
| `core/internal/router/`, `accounts/`, `quota/` | account selection, cooldowns and benches, usage windows, poller |
| `core/internal/upstream/` | provider clients, catalogs (stale-on-error cache), Command Code conversion |
| `core/internal/config/` | `Config`, `Settings`, validation, encrypted save/load, price and model facts |
| `core/internal/admin/` | admin REST, SSE, web login, device tokens, OpenAPI |
| `core/internal/sshx/` | Remote PCs: GoProxy's SSH identity, local-network address check, host-key pinning, `sh -s` runs |
| `core/internal/machines/` | Remote PCs registry (in `config.json`), status check, activity log, opencode setup, DeepSeek Harness setup (`dsh.go`, `dshpatch.go`), MCP command runs and temporary SSH grants (`mcp.go`), long jobs that outlive the connection (`jobs.go`, their shell side `jobscripts.go`), reading and writing files (`files.go`), web apps on the PC's localhost (`apps.go`) |
| `core/internal/mcp/` | MCP server for Remote PCs on `/mcp`: stateless JSON-RPC, MCP keys, tools `list_pcs`, `run_command`, `get_ssh_access`, `start_job`, `job_status`, `job_output`, `stop_job`, `list_jobs`, `read_file`, `write_file`; 4 commands at a time; saved history of the calls (`history.go`, `mcp-history.log`) |
| `core/internal/terminal/` | Remote PC terminal: websocket to SSH PTY bridge; shells that go on without a browser (24 h, `history.go` has their last output); limits (8 shells, 30 min idle), no keystroke logging |
| `core/internal/web/web/` | embedded web UI (vanilla JS, no build step): `app.js` and, in their own files, the Models (`models.js`) and Routing (`routing.js`) pages and the Versions card (`about.js`) |
| `core/internal/netguard/` | Host and Origin guard for both listeners |
| `core/internal/store/` | request log, bodies log (both rings), `state.json` |
| `core/internal/backup/` | full encrypted backup: file format (`seal.go`, `archive.go`), restore in two halves (`restore.go`: staged while running, put in place at the next start), nightly backup |
| `core/internal/pricing/`, `peak/`, `sessions/`, `cachewatch/`, `users/` | cost, peak windows, sessions, cache-miss detection, API users |
| `core/internal/console/` | opencode sign-in server (`/console/*`): device codes, tokens, provider config, budgets |
| `core/internal/usagepool/` | pool meters and per-model budgets from account quota windows (opencode usage) |
| `core/internal/vpn/` | per-account Docker VPN egress (NetNS code is legacy) |
| `core/internal/vision/`, `aging/`, `notify/` | image bridge, tool-result aging, desktop notifications |
| `core/internal/imageshrink/` | screenshot shrink before sending (`settings.shrinkImages`): JPEG/PNG rewrite of base64 images in request bodies, in-memory cache by SHA-256 |
| `core/internal/stt/` | dictation support for the tray |
| `core/internal/logbuf/` | the daemon log kept in memory (Settings → Log, `GET /api/logs`); quiet mode writes only warnings and errors to stderr |
| `core/cmd/measure-aging/` | command that measures the bytes and tokens saved by tool-result aging |
| `docs/` | `architecture.md`, `runbook.md`, `API.md` (phone API), `adr/`, `design/`, `archive/` |
| `goproxy.sh` | build, run, start, stop, status, logs, autostart |
| `packaging/` | Linux packages (.deb, AppImage) and the systemd unit |

## Build and test

```bash
./goproxy.sh build      # go vet and build goproxyd (and goproxy-tray when gtk+-3.0 exists)
make check              # gofmt check, go vet, golangci-lint, race tests, docs check
```

`make check` needs golangci-lint v2 on `PATH` or in `~/go/bin` (config:
`.golangci.yml`). It exports the tray variables (`PKG_CONFIG_PATH`, `CGO_CFLAGS`)
only when the native ayatana library is missing. Run
`go` by hand only with the same variables, or `./...` fails on the tray package.
The tests are hermetic: they use `httptest` servers and the fakes in
`core/internal/upstream/upstreamtest`, with recorded data in `core/testdata/`.

## Endpoints

Proxy listener (default `127.0.0.1:4880`):

- Unscoped: `/v1/responses`, `/v1/chat/completions`, `/v1/messages`,
  `/v1/models`, `/v1/usage`. The provider comes from the model id.
- Provider-scoped: `/opencode-go/v1/*`, `/commandcode/v1/*`, `/open-design/v1/*`.
  Each serves models and the three inference paths, pinned to that provider.
- Discovery: `/healthz`, `/skills`, `/skill.md`, `/llms.txt`, `/.well-known/skills/index.json`
  and `/.well-known/skills/<name>/SKILL.md` (GET and HEAD, public, no secrets). The
  Remote PCs skill (`goproxy-remote-pcs`) is served only while the MCP server is on.
  The text is in `core/internal/proxy/skills_doc.go`; the facts come from live state.
- MCP: `/mcp` (POST only, Streamable HTTP, stateless). Its own MCP key, off by default (404). See SECURITY.md.
- opencode sign-in and usage: `/console/*` (device sign-in, Console API) and
  `/zen/go/v1/usage`. Never forwarded upstream. See `docs/API.md`.

Model ids may carry a provider prefix (`opencode-go/`, `commandcode/`,
`open-design/`). The prefix pins the provider and is stripped before the
upstream call.

Admin listener and web UI (default `127.0.0.1:4881`): `/` (the UI), `/api/*`.
Gateway for the pages of a PC (admin bind, one port per page from
`settings.dshGatewayPort` on, default admin port + 1; `core/internal/admin/gateway.go`):
`/pc/{id}/dsh/` is the PC's DeepSeek Harness web UI (`dshproxy.go`, port in the PC's
`dshGatewayPort`), and each app on the PC's localhost has a port for itself
(`pcapps.go`, port in `machines[].apps[].gatewayPort`). Each has its own cookie from
a one-time ticket. The separate ports keep these pages off the admin UI's origin,
whose localStorage holds the login, and apart from each other.
The route table is in `core/internal/admin/admin.go`. The groups are:
`/api/auth/*`, `/api/state`, `/api/events`, `/api/accounts*`, `/api/models*`, `/api/routing*`,
`/api/groups*`, `/api/settings`, `/api/sessions*`, `/api/cache-guard*`,
`/api/requests*`, `/api/users*`, `/api/opencode/*`, `/api/tokens*`, `/api/stats*`,
`/api/actions/*`, `/api/export/*`, `/api/import/config`, `/api/backup*`, `/api/machines*`, `/api/mcp*` (state, keys, history), `/api/vpn/status`,
`/api/metrics`, `/api/logs`, `/api/audit`, `/api/selfcheck`, `/api/openapi.json`. Full details: `docs/runbook.md` section 4.
The phone API is `docs/API.md`.

## Auth model (short)

- **Proxy:** `settings.proxyToken`, or a per-user token of an enabled API user
  (stored as SHA-256). Accepted as `Authorization: Bearer` or `x-api-key`.
  When auth is required and the key does not match, the request gets 401.
- **Admin:** an admin token (`--admin-token-file` or `GOPROXY_ADMIN_TOKEN`), a web
  session from `POST /api/auth/login` (lockout after 5 failures in 15 minutes;
  a forced password change on first use), or a device API token. Credentials
  travel in headers only. SSE uses a one-time ticket.
- **MCP:** keys are `gpm_` + 32 random bytes, stored as SHA-256, with an explicit list of PCs. They work only on `/mcp`; a key on `/v1/*` or `/api/*` gets 401.
- **Binds:** `settings.proxyBind` and `settings.adminBind` may be non-loopback
  only when auth is configured. Otherwise the daemon uses loopback and reports
  a warning in `GET /api/state`.

## Features that matter when changing code

- **Failover:** the router picks the first eligible account. Accounts that are
  out of quota, rate-limited or under a manual cooldown are benched until their
  window resets (`CooldownReason`). A client disconnect never triggers failover.
- **Cache guard:** `cachewatch` flags sessions whose prompt cache keeps missing,
  which is expensive on long contexts. Settings live in `settings.cacheGuard`.
- **Sessions and peak pause:** `sessions` tracks opencode sessions. "Pause in
  peak hours" is per session. `settings.peakHours.pauseNewSessions` sets the
  default for new sessions. The peak windows are in `peak/`.
- **Pricing:** `core/internal/pricing` computes cost per request (input, cached
  input, output) and Open-Design plan credits: its public price list (read without
  a key) × the published plan share, rounded up per request (`open_design.go`).
- **Catalogs and facts:** provider catalogs are fetched live and cached with
  stale-on-error. `config/model_facts.go` keys model facts by the bare model
  name (vendor prefix dropped, lowercased).
- **Statistics:** `/api/stats/*` covers totals, speed and first-token time,
  sessions, provider limits and failed requests.
- **Request bodies:** stored only when `captureBodies` is on. They are redacted
  when stored and kept for `bodiesRetentionHours`.

## Conventions

- Never log keys, tokens, passwords, prompts or responses. Log ids, counts,
  sizes and model names.
- Secrets reach the daemon through files (mode 0600) or environment variables.
  Do not add flags that take secret values.
- Keep JSON additions backward compatible (`omitempty`). Existing `config.json`
  (plaintext or encrypted) and `state.json` must still load.
- Commit messages: `<type>(<area>): <summary>`, with the body explaining why.

## Safety rules for agents

- Do not read, print or change `~/.config/goproxy/` or `~/.commandcode/`.
- Do not start, stop, restart or rebuild a live service.
- Do not send requests to a running daemon's ports or to provider APIs from
  tests or scripts. Tests use fakes.
- Do not put real-looking keys in code, docs or commit messages. Use
  placeholders such as `<key>`, or test values such as `sk-test-…`.
- Do not force-push, rewrite history or push to `main` or `master`.
