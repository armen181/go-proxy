# GoProxy runbook

How to build, run, configure and smoke-test the daemon. The design is in
`docs/architecture.md`; the contributor guide is `AGENTS.md`; the threat model
and secret handling are in `SECURITY.md`.

Placeholders in angle brackets (`<token>`, `<key>`) are yours to fill in. Never
paste real keys into shell history, tickets or commits.

## 1. Build and test

Requirements: Go 1.24 (`core/go.mod`). On Linux the tray needs the ayatana
appindicator shim, which `goproxy.sh` creates for you.

```bash
./goproxy.sh build            # go vet + go build; builds the tray too when gtk+-3.0 is present
make check                    # gofmt check, go vet, race tests, docs check
```

`make check` sets `PKG_CONFIG_PATH` and `CGO_CFLAGS` for the tray package
(`TRAY_ENV` in the Makefile). Running `go test ./...` by hand without those
variables fails on `cmd/goproxy-tray` with `ayatana-appindicator3-0.1 not found`.

Tests use `httptest` fakes and recorded fixtures in `core/testdata/`. They do not
call provider APIs.

## 2. Run

Recommended, through the helper script (it reads secrets from files, never argv):

```bash
./goproxy.sh start            # build if needed, start in background, wait for /healthz
./goproxy.sh status
./goproxy.sh logs [N|follow]
./goproxy.sh restart
./goproxy.sh stop
./goproxy.sh autostart on|off # systemd user unit goproxy.service
```

`goproxy.sh run` is the foreground entry point used by the systemd unit. It
rebuilds first when the sources are newer than the binary. That rebuild
behaviour is planned to change (see *Open items*).

Open the web UI at `http://127.0.0.1:4881/` (default admin listener).

### Direct invocation

```bash
cd core && go build -trimpath -ldflags '-s -w' -o goproxyd ./cmd/goproxyd
./goproxyd --config ~/.config/goproxy/config.json \
           --data-dir ~/.config/goproxy \
           --admin-token-file ~/.config/goproxy/admin-token
```

### Flags

| Flag | Meaning |
|---|---|
| `--config` | config file (default `~/.config/goproxy/config.json`) |
| `--data-dir` | `state.json`, `requests.log`, `request_bodies.log` directory |
| `--password-file` | file with the config password (mode 0600). Env `GOPROXY_PASSWORD` also works. `--password` is deprecated (visible in argv) |
| `--admin-token-file` | file with the admin token (mode 0600). Env `GOPROXY_ADMIN_TOKEN` also works. `--admin-token` is deprecated; without it the first stdin line is read |
| `--upstream` | OpenCode Go base URL (default `https://opencode.ai/zen/go`) |
| `--commandcode-upstream` | Command Code gateway base URL (default `https://api.commandcode.ai`) |
| `--open-design-upstream` | Open-Design AMR link API base URL |
| `--open-design-api-key-file` | Open-Design model-plane key file. Env `OD_API_TOKEN` also works |
| `--open-design-control-upstream` | Open-Design control-plane base URL (limits and billing, advisory only) |
| `--open-design-control-api-key-file` | Open-Design control key (`vela_ctrl_…`) file. Env `OD_CONTROL_TOKEN` also works |
| `--mem-limit` | soft heap limit, for example `128MiB` |

Keys passed as `--*-api-key` / `--admin-token` flags on the command line are
deprecated because `/proc/<pid>/cmdline` exposes them to other local users.

### Ports and binds

- Proxy listener: `settings.proxyBind` : `settings.proxyPort` (default `127.0.0.1:4880`).
- Admin listener and web UI: `settings.adminBind` : `settings.adminPort` (default `127.0.0.1:4881`).
- A non-loopback bind is honoured only when auth is configured. Otherwise the
  daemon falls back to `127.0.0.1` and reports a warning in `GET /api/state`
  (`warnings`). Details are in `SECURITY.md`.

## 3. Configure opencode (one time)

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "opencode-go": { "options": { "baseURL": "http://127.0.0.1:4880" } }
  }
}
```

The key stored by opencode (`/connect`) is accepted when no proxy token is set.
With `proxyToken` set, opencode must send that token as its API key (Bearer or
`x-api-key`). Provider-scoped base URLs are listed in `AGENTS.md`.

## 4. Admin API

All routes are under the admin listener. Send `Authorization: Bearer <admin-token>`,
a web session token (from `POST /api/auth/login`), or a device API token. SSE
clients get a one-time ticket from `POST /api/auth/sse-ticket` and connect with
`?ticket=`. Tokens in the URL are not accepted.

| Path | Purpose |
|---|---|
| `/api/auth/login`, `/api/auth/logout`, `/api/auth/session`, `/api/auth/change-password`, `/api/auth/sse-ticket` | web login (lockout after 5 failures within 15 min), session, must-change, SSE ticket |
| `/api/state` | snapshot: settings, routing, accounts with quota and cooldowns, `warnings` |
| `/api/events` | SSE stream (ticket or Authorization header) |
| `/api/accounts`, `/api/accounts/{id}`, `/api/accounts/{id}/…`, `/api/accounts/order` | account CRUD, probes, ordering |
| `/api/routing` | pins, preferred account |
| `/api/groups`, `/api/groups/{id}` | provider groups |
| `/api/settings` | settings (patch semantics) |
| `/api/cache-guard`, `/api/cache-guard/{id}` | cache guard |
| `/api/sessions`, `/api/sessions/defaults`, `/api/sessions/{id}` | sessions, pause defaults, per-session pause |
| `/api/requests`, `/api/requests/{id}` | request log |
| `/api/users`, `/api/users/{id}` | API users (proxy keys) |
| `/api/tokens`, `/api/tokens/{id}` | device API tokens (phone app) |
| `/api/stats`, `/api/stats/timeseries`, `/api/stats/series`, `/api/stats/failed`, `/api/stats/providers`, `/api/stats/providers/requests` | statistics |
| `/api/actions/recheck`, `/api/actions/refresh-models`, `/api/actions/refresh-catalog`, `/api/actions/pause`, `/api/actions/resume`, `/api/actions/aging/purge` | actions |
| `/api/export/config`, `/api/import/config`, `/api/export/requests`, `/api/export/bodies`, `/api/export/stats.json` | export and import |
| `/api/vpn/status`, `/api/metrics` | VPN status, metrics |
| `/api/openapi.json` | OpenAPI description (no auth) |

The authoritative list is the route table in `core/internal/admin/admin.go`
(`routes`). The phone API walkthrough is in `docs/API.md`.

## 5. Smoke test after a deploy

Run these after `./goproxy.sh restart` (or after updating the unit). Use your own
key and never print it.

```bash
# 1. Health
curl -s http://127.0.0.1:4880/healthz

# 2. Catalogs: expect 200 for each
curl -s -o /dev/null -w "v1/models %{http_code}\n" http://127.0.0.1:4880/v1/models
curl -s -o /dev/null -w "opencode-go %{http_code}\n" http://127.0.0.1:4880/opencode-go/v1/models

# 3. One tiny chat per provider (a real request, counts against quota)
curl -s -w "\nHTTP %{http_code}\n" http://127.0.0.1:4880/opencode-go/v1/chat/completions \
  -H "Authorization: Bearer <proxy-token-or-any>" -H "Content-Type: application/json" \
  -d '{"model":"<opencode-model-id>","messages":[{"role":"user","content":"ping"}],"max_tokens":8}'
# repeat with /commandcode/v1/chat/completions and /open-design/v1/chat/completions

# 4. Admin state: warnings must be empty
curl -s http://127.0.0.1:4881/api/state -H "Authorization: Bearer <admin-token>" | jq '.warnings'
```

Expected: `healthz` returns 200; both catalogs return `200`; each chat returns
`200`, or a documented limit error (`429` with `retry-after`) when that account
is exhausted; `warnings` is empty or lists only things you intend.

## 6. Test fixtures

`core/testdata/` holds recorded upstream responses used by the tests:
`models.json`, `models_v2.json`, `models_v2_bad.json`, `opendesign_models.json`,
`usage.json`, `golimit.json` and `golimit.headers.txt`, `go-docs.html`, and
`requests_torn.log`.

## 7. Open items

- Packaging still contains Flutter-era scripts (`packaging/macos/build-macos.sh`,
  `packaging/windows/build-windows.ps1`, `packaging/windows/installer.nsi`).
  Decide whether to delete them or rewrite them daemon-only.
- `goproxy.sh run` rebuilds when sources are newer than the binary. Planned: the
  run path should not build; building happens only through `./goproxy.sh build`.
- The reference systemd unit is not in the repo yet; the unit installed on a
  machine is managed outside it.
