# GoProxy

A local proxy and account manager for AI coding agents. Point opencode (or
Codex, Claude Code, or a phone app) at GoProxy once. GoProxy keeps several
subscriptions and providers behind that one address, picks an account for each
request, and fails over to the next one when a quota runs out.

Providers:

- **OpenCode Go** (`opencode.ai/zen/go`): subscription accounts with rolling,
  weekly and monthly dollar windows.
- **Command Code GOAT** (`api.commandcode.ai`): accounts converted from the
  gateway format to OpenAI chat.
- **Open-Design** (Coding Plan): model plane plus a control plane that reports
  plan limits. Usage can be linked with a device sign-in.

The daemon `goproxyd` serves the proxy, the quota poller, the admin REST/SSE API
and a web UI. The UI works in a desktop browser and on phones.

## Quick start

Requirements: Go 1.26 or newer (see `core/go.mod`; Go downloads the exact version it needs).

```bash
./goproxy.sh build        # build goproxyd
./goproxy.sh start        # start in the background; waits for /healthz
```

- Web UI and admin API: `http://127.0.0.1:4881/`. On first start a random web
  password is written to `admin-credentials.json` in the data directory (mode
  0600). Sign in with it, then change it when prompted.
- Proxy: `http://127.0.0.1:4880`.
- `./goproxy.sh status | logs | restart | stop` manage the daemon.
  `./goproxy.sh autostart on` installs the systemd user unit `goproxy.service`.

Add accounts in the **Accounts** view. Each account has a provider, a key and
an enabled flag.

To run GoProxy as a container on a PC or a Raspberry Pi, see
[`docs/docker.md`](docs/docker.md).

## Point opencode at the proxy

Add this once to `~/.config/opencode/opencode.json`:

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "opencode-go": {
      "options": { "baseURL": "http://127.0.0.1:4880" }
    }
  }
}
```

Model ids select the provider:

- `opencode-go/<model>` pins OpenCode Go.
- `commandcode/<gateway-slug>` pins Command Code, for example
  `commandcode/deepseek/deepseek-v4-flash`.
- `open-design/<model>` pins Open-Design.
- Unprefixed ids are routed across all providers.

Provider-scoped base URLs (`/opencode-go/v1`, `/commandcode/v1`,
`/open-design/v1`) are also served, so each provider can get its own `baseURL`.

## Web UI

Views: **Dashboard** (live quota gauges, routing target, usage), **Accounts**,
**Routing** (pins and order), **Models** (OpenCode, Command Code, Open-Design and
a best-price view), **Sessions** (per-session pause in peak hours, cache-miss
warnings), **Statistics** (speed, sessions, provider limits, failed requests),
**Settings** (ports, binds, tokens, users, device API tokens, capture and
retention).

## Phone app

The admin API is available to a phone app. Create a device API token in
**Settings**, then use `Authorization: Bearer <token>` against
`http://<this-machine-LAN-IP>:4881/api/...`. The endpoints are described in
`docs/API.md`, and `GET /api/openapi.json` returns the OpenAPI description.
LAN access requires authentication to be configured (see `SECURITY.md`).

## Security

- Defaults are loopback only (`127.0.0.1`). LAN binds are honoured only when
  auth is configured. Full model: `SECURITY.md`.
- Keys can be encrypted at rest with a password file (Argon2id, AES-256-GCM).
  Without one, the config is plaintext and the daemon says so at startup.
- Prompts are not stored unless **Capture request bodies** is enabled. Captured
  bodies are redacted and kept for a limited time (`bodiesRetentionHours`).
- Report a vulnerability privately; see `SECURITY.md`.

## Agent skills API

Coding agents can discover GoProxy and configure themselves:

- `GET http://127.0.0.1:4880/skills`: skill index (JSON)
- `GET http://127.0.0.1:4880/skill.md`: the Agent Skill document (markdown)
- `GET http://127.0.0.1:4880/llms.txt`: llms.txt index
- `GET http://127.0.0.1:4880/.well-known/skills/index.json`: skill discovery index,
  with `/.well-known/skills/<name>/SKILL.md` for each skill

The documents use this instance's address (or its public URL), its auth rule,
its enabled providers and its current model list. They hold no key and no name
of an account, a PC or a user.

Model catalogs, with context length, output limit and vision flags:

- `GET /v1/models`: merged catalog, scoped ids
- `GET /opencode-go/v1/models`: OpenCode Go only
- `GET /commandcode/v1/models`: Command Code only
- `GET /open-design/v1/models`: Open-Design only

These documents are generated from live settings and catalogs, and they can be
read without a proxy token.

## Build and test

```bash
make check      # gofmt check, go vet, golangci-lint, race tests, docs check (sets the tray build variables)
```

Tests are hermetic: they use `httptest` servers and recorded fixtures in
`core/testdata/`. The CI workflow (`.github/workflows/ci.yml`) runs `make check`,
`go mod tidy -diff`, govulncheck and gitleaks on Linux, and vets and builds the
daemon on Windows and macOS. It has not run yet: the repository has no GitHub
remote. `make check` is the local gate.

## Documentation

| Document | What it covers |
|---|---|
| `AGENTS.md` | guide for contributors and coding agents: layout, providers, endpoints, conventions |
| `docs/architecture.md` | design and architecture (partly historical; see its status note) |
| `docs/runbook.md` | build, run, flags, admin API, smoke test after a deploy |
| `docs/API.md` | phone app API |
| `SECURITY.md` | threat model, exposure, secrets, reporting |
| `CHANGELOG.md` | changes by plan phase |
| `docs/adr/` | architecture decision records |
| `docs/design/` | requirement and design notes (each has a status line) |
| `docs/archive/` | superseded reviews, notes and bug lists |

## Packaging

`packaging/linux/build-deb.sh` builds a `.deb` (and, best effort, an AppImage).
Scripts for macOS and Windows are in `packaging/` and are being reviewed.
