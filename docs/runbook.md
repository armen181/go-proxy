# GoProxy runbook

How to build, run, configure and smoke-test the daemon. The design is in
`docs/architecture.md`; the contributor guide is `AGENTS.md`; the threat model
and secret handling are in `SECURITY.md`.

Placeholders in angle brackets (`<token>`, `<key>`) are yours to fill in. Never
paste real keys into shell history, tickets or commits.

## 1. Build and test

Requirements: Go 1.26 or newer (`core/go.mod`). On Linux the tray needs the ayatana
appindicator shim, which `goproxy.sh` creates for you.

```bash
./goproxy.sh build            # go vet + go build; builds the tray too when gtk+-3.0 is present
make check                    # gofmt check, go vet, golangci-lint, race tests, docs check, web JS checks
```

CI (`.github/workflows/ci.yml`) runs on every branch push and pull request,
with actions pinned by commit SHA, Go read from `core/go.mod`, a pinned
`govulncheck`, and Dependabot weekly for Go, actions, Docker and the DSH plugin.
The `main`/`master` branch ruleset (require the checks job and a review before
merge) is a repository setting under Settings → Rules; it is not stored in the
tree.

`make check` sets `PKG_CONFIG_PATH` and `CGO_CFLAGS` for the tray package
(`TRAY_ENV` in the Makefile). Running `go test ./...` by hand without those
variables fails on `cmd/goproxy-tray` with `ayatana-appindicator3-0.1 not found`.

### Tray program (standalone)

`goproxy-tray` is not part of the daemon: goproxyd never starts it. Run it on
the desktop and point it at a GoProxy with `--url` (default
`http://localhost:4881`). A GoProxy in a container on another machine works too.
With `--token-file` (a device token from Settings, file mode 0600) it shows
desktop notifications from `/api/events`; `--admin-port` is kept as an alias for
`--url http://localhost:PORT`. Without a token it only shows the menu.

```bash
./goproxy.sh tray start          # detached; URL from GOPROXY_TRAY_URL, token from ~/.config/goproxy/tray-token if present
./goproxy.sh tray stop
./goproxy.sh tray autostart on   # XDG autostart entry for the tray only
```

On the same PC as the daemon both can show a desktop notification. Turn off
**Desktop notifications** in Settings if you use the tray's.

A 401 (token removed or changed) is logged once and retried once a minute.
Other stream errors reconnect with backoff from 1 s up to 60 s.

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
never builds: run `./goproxy.sh build` after a code change, then restart the
service. `./goproxy.sh encrypt` creates `config-password` (0600); the next
start/restart migrates a plaintext `config.json` to encrypted and keeps the old
file as `config.json.bak`. The same one-click action is in **Settings → Config
encryption** (it needs a recent admin password and writes the same file). The
daemon reads `<data-dir>/config-password` itself when no password is given, so
Docker, the reference unit and a direct start work after encryption too.
`./goproxy.sh install` copies the built daemon to `~/.local/bin/goproxyd`
and keeps the previous five binaries as `goproxyd.1` … `goproxyd.5`.
A reference unit is in `packaging/systemd/goproxy.service`.

The service is made for running all the time:

- systemd starts it again 5 seconds after any end, without giving up.
- **Watchdog:** goproxyd reports to systemd every 45 seconds, but only while its
  own `/healthz` answers and the locks that every request needs are free. After
  3 minutes without a report systemd ends it (the log then shows where it hung)
  and starts it again. A unit from before this has no watchdog; Self-check says
  so. `./goproxy.sh autostart on` writes the new one, which counts from the next
  restart.
  **Going back to a version from before the watchdog** needs the old unit, too
  (`./goproxy.sh autostart on` of that version): it does not report, and systemd
  would restart it every 3 minutes.
- **Stop:** everything is saved first. Open requests get 7 seconds to end, then
  they are cut with an error that clients try again. VPN containers are removed
  last, with a limit of 10 seconds. The unit allows 45 seconds in all
  (`TimeoutStopSec`), because some systems (CachyOS) allow only 10.
- **Restart:** paused routing and the preferred account stay as they were.
- **Ports first:** a second goproxyd ends at once when its ports are taken,
  before it writes a file or calls a provider.
- **Full disk:** GoProxy starts and works; Self-check and the log say what could
  not be saved.
- **Log:** `goproxyd.log` over 10 MB is moved to `goproxyd.log.1` … `.5`, at the
  start and every hour.
- A bug in a background task (usage readings, PC checks, notifications, backups)
  is written to the log with "panic", and the task goes on with its next round.

The web UI login is stored hash-only in `admin-credentials.json`; on first start
the generated password is in `admin-initial-password.txt` (mode 0600) until the
first password change removes it. A file from an older version, with the
password in plaintext, is migrated at the first start; the old file stays as
`admin-credentials.json.bak` until the password is changed (a warning in
Settings says so). The `password` value left in the new file
(`rollback-only-…`) is no login here: versions up to `7113dfb` refuse to start
without one, and after a rollback to them it is the login.

**Config file safety.** Every save that changes something keeps the previous
file as `config.json.bak` and as one of five `config.json.bak-<time>`. A damaged
`config.json` is replaced with `config.json.bak` at the start and kept as
`config.json.corrupt-<time>`. When that backup cannot be used either, or when
`config.json` is missing while copies exist, the daemon stops and changes
nothing; the last log line gives the `cp` command for the newest copy that
opens. It starts with an empty config only when no copy is left in the folder.

The daemon log (`<data-dir>/goproxyd.log`) is rotated on start at 10 MB, keeping
`.log.1` … `.log.5` (override the size with `GOPROXY_LOG_MAX_BYTES`). The
generated user unit runs with `UMask=0077`, so state and logs stay owner-only.

Open the web UI at `http://127.0.0.1:4881/` (default admin listener).

**Slow uploads on a line that loses packets.** With long sessions most of the
time to the first word is the upload. Linux slows down for every lost packet;
`bbr` does not. To try it until the next restart of the computer:

```bash
sudo modprobe tcp_bbr
sudo sysctl -w net.ipv4.tcp_congestion_control=bbr
```

Compare "first token" under Statistics before and after. `cubic` instead of
`bbr` in the second line goes back.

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
| `--password-file` | file with the config password (mode 0600). Env `GOPROXY_PASSWORD` also works. Without either, `<data-dir>/config-password` is read if it exists. `--password` is deprecated (visible in argv) |
| `--admin-token-file` | file with the admin token (mode 0600). Env `GOPROXY_ADMIN_TOKEN` also works. `--admin-token` is deprecated; without it the first stdin line is read |
| `--upstream` | OpenCode Go base URL (default `https://opencode.ai/zen/go`) |
| `--commandcode-upstream` | Command Code gateway base URL (default `https://api.commandcode.ai`) |
| `--open-design-upstream` | Open-Design AMR link API base URL |
| `--open-design-api-key-file` | Open-Design model-plane key file. Env `OD_API_TOKEN` also works |
| `--open-design-control-upstream` | Open-Design control-plane base URL (plan limits and billing; they count for the switch threshold) |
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

A coding agent can set itself up from `GET /skill.md` on the proxy listener. The
document is built from this instance: its base URL, whether a key is needed, the
providers with an enabled account, the current models, and the sign-in command.
When the MCP server is on, `/.well-known/skills/goproxy-remote-pcs/SKILL.md` covers
the Remote PCs tools. Both documents are public and hold no key.

### Connect opencode to GoProxy

GoProxy can act as opencode's OpenCode Console sign-in server. The owner
signs in once per opencode installation; no key is copied by hand.

1. Make sure the PC can reach the proxy listener on the LAN. A non-loopback
   bind needs auth configured (see section 2, "Ports and binds").
2. On the PC, run one command. `<GoProxy LAN address>` is the address of the
   GoProxy host and `<proxy port>` is its proxy port (default 4880). Settings,
   then opencode, shows the same command with the address filled in.

   ```bash
   opencode auth login opencode --method device --answer server=http://<GoProxy LAN address>:<proxy port>/console
   ```

   opencode prints `Enter code: XXXX-XXXX` and a verification link, then waits.
3. Open the verification link from the command's output. It opens the approve
   page of the web UI (admin listener). Sign in to the web UI if asked, check
   the code and the requesting address, and choose Approve. Pick an existing
   API user to reuse it, or let GoProxy create "opencode on <PC>". Codes expire
   after 10 minutes. Deny rejects the sign-in. Approval needs a web login; a
   phone or device token cannot approve.
4. Once approved, opencode stores the sign-in and the command finishes. The
   PC is an API user, so its usage appears in the per-user statistics.
5. Remove the hand-made `goproxy` provider block from opencode's config. Keep
   `"model": "goproxy/<model id>"`. The provider block that GoProxy sends to
   opencode after sign-in replaces the hand-made one. The provider id comes from
   Settings → opencode (default `goproxy`); change it there, not in opencode.
6. Check: `/usage` in the opencode TUI shows the pool meters (5-hour, weekly,
   monthly) and the per-model budgets. The web app shows the same under "View
   usage".

Notes:

- Each opencode installation has one OpenCode Console sign-in. Running the
  command again (for example after a reinstall) adds a new token pair to the
  PC's user and keeps the newest 8 per user. Older tokens stay valid until the
  user is revoked. A TUI and a background opencode on the same PC do not sign
  each other out.
- To revoke a PC, call `POST /api/users/{id}/console-revoke` with a web login
  (see `docs/API.md`). All of that user's sign-in tokens stop working at once,
  and opencode then shows "Reconnect OpenCode Console". Reconnecting runs the
  command again and can reuse the same user, so its statistics and limits are
  kept.
- Sign-in starts are limited to 10 per minute per client address and 50
  pending codes in total. A refused start creates no code.

#### Manual check with an isolated opencode profile

Use this to test the flow without touching the owner's opencode setup. The
profile needs its own HOME and XDG directories, and its own background
service port. Without its own port it collides with the default background
server port (49374).

```bash
PROFILE=<profile-dir>
mkdir -p "$PROFILE/home" "$PROFILE/config" "$PROFILE/data" "$PROFILE/state" "$PROFILE/cache"
export HOME="$PROFILE/home" XDG_CONFIG_HOME="$PROFILE/config" \
  XDG_DATA_HOME="$PROFILE/data" XDG_STATE_HOME="$PROFILE/state" XDG_CACHE_HOME="$PROFILE/cache"
opencode service set port <port>          # a free port, not 49374
opencode auth login opencode --method device --answer server=http://<GoProxy LAN address>:<proxy port>/console
```

Approve the code in the web UI, then check `/usage` in that profile's TUI. When
done, revoke that test sign-in's user (`POST /api/users/{id}/console-revoke`) and
delete the profile directory.

## 4. Admin API

All routes are under the admin listener. Send `Authorization: Bearer <admin-token>`,
a web session token (from `POST /api/auth/login`), or a device API token. A
device token expires after 90 days without use; one created with
`readOnly: true` gets reads and the SSE ticket only. Raw provider keys, Remote
PC changes, config import and sign-in approvals need a web session or the
operator token. SSE clients get a one-time ticket from `POST /api/auth/sse-ticket`
and connect with `?ticket=`. Tokens in the URL are not accepted.

| Path | Purpose |
|---|---|
| `/api/auth/login`, `/api/auth/logout`, `/api/auth/session`, `/api/auth/change-password`, `/api/auth/verify-password`, `/api/auth/sse-ticket` | web login (lockout after 5 failures within 15 min), session, must-change, recent-password re-check, SSE ticket |
| `/api/state` | snapshot: settings, routing, accounts with quota and cooldowns, `warnings` |
| `/api/events` | SSE stream (ticket or Authorization header) |
| `/api/accounts`, `/api/accounts/{id}`, `/api/accounts/{id}/…`, `/api/accounts/order` | account CRUD, probes, ordering |
| `/api/models`, `/api/models/pin` | all models by family, most used first: limits, prices and allowance per provider, the account that is next; pinned models |
| `/api/routing`, `/api/routing/preview` | exceptions for models, the account to use first; who is next for a model and why |
| `/api/groups`, `/api/groups/{id}` | provider groups |
| `/api/settings` | settings (patch semantics; `lowWrite` is section 4b) |
| `/api/cache-guard`, `/api/cache-guard/{id}` | cache guard |
| `/api/sessions`, `/api/sessions/defaults`, `/api/sessions/{id}` | sessions, pause defaults, per-session pause |
| `/api/requests`, `/api/requests/{id}` | request log; the filters `account` and `user` take a name or an id |
| `/api/about` | this version, a newer release (GitHub is asked at most once a day, when the web UI is opened), and the health and version of the GoProxys in `settings.otherGoProxies` (`[{name, address}]`, at most 8, local network only; asked for `/healthz` without a key) |
| `/api/selfcheck`, `/api/actions/fix-permissions` | self-check (files, disk, clock, accounts, VPN, phone tokens, Remote PCs) and its Fix button for file modes (web login) |
| `/api/audit` | history of changes: who, what, when (`audit.log` in the data folder; at most 1 MB and one year; names, never values) |
| `/api/mcp`, `/api/mcp/keys`, `/api/mcp/keys/{id}` | AI access to Remote PCs: switch, keys (web login only) |
| `/api/mcp/history` | what MCP keys did on the Remote PCs, newest first; filters `pc`, `key` (ids) and `limit` (web login only) |
| `/api/users`, `/api/users/{id}` | API users (proxy keys) |
| `/api/users/{id}/console-revoke` | revoke opencode sign-in tokens (web login only) |
| `/api/opencode/signins`, `/api/opencode/signins/approve`, `/api/opencode/signins/deny`, `/api/opencode/connect` | opencode sign-in approval and connect command (web login only; device tokens get 403, see `docs/API.md`) |
| `/api/tokens`, `/api/tokens/{id}` | device API tokens (phone app) |
| `/api/machines`, `/api/machines/{id}`, `/api/machines/ssh-key` | Remote PCs: list and read (device tokens allowed); add, rename, remove (web login only) |
| `/api/machines/{id}/hostkey`, `/api/machines/{id}/install-key`, `/api/machines/{id}/check` | Remote PCs: confirm host key, install GoProxy's key, check status (web login only) |
| `/api/machines/{id}/terminal-ticket`, `/api/machines/{id}/terminal` | Remote PCs: terminal ticket (web login only) and the terminal websocket (ticket only) |
| `/api/machines/{id}/actions/{action}`, `/api/machines/{id}/webui`, `/api/machines/{id}/webui/password`, `/api/machines/{id}/jobs/{jobId}` | Remote PCs: opencode install, update, connect, disconnect; web UI settings and password; job status (web login only) |
| `/api/stats`, `/api/stats/timeseries`, `/api/stats/series`, `/api/stats/failed`, `/api/stats/providers`, `/api/stats/providers/requests` | statistics |
| `/api/actions/recheck`, `/api/actions/refresh-models`, `/api/actions/refresh-catalog`, `/api/actions/pause`, `/api/actions/resume`, `/api/actions/clear-errors`, `/api/actions/aging/purge` | actions |
| `/api/export/config`, `/api/import/config`, `/api/export/requests`, `/api/export/bodies`, `/api/export/stats.json` | export and import. Import needs a web login (device tokens get 403); `export/config?keys=1` and `state?showKeys=1` need a web login with the admin password entered in the last 10 minutes (or the operator token). Exports leave out remote PCs, GoProxy's SSH key and opencode sign-ins; an import keeps the ones this GoProxy already has. |
| `/api/backup`, `/api/backup/create`, `/api/backup/check`, `/api/backup/restore`, `/api/backup/nightly` | full encrypted backup, restore and the nightly backup (section 4a8). Web login only; all but the first need the admin password entered in the last 10 minutes (or the operator token) |
| `/api/vpn/status`, `/api/vpn/countries`, `/api/metrics` | VPN status, NordVPN's countries (the Global VPN's exit country), metrics for Prometheus (counters start at 0 with GoProxy and only go up; read them with `rate()` or `increase()`) |
| `/api/logs?n=500` | newest daemon log lines (1 to 5000). Web login or operator token; device tokens get 403 |
| `/api/openapi.json` | OpenAPI description (no auth) |

The authoritative list is the route table in `core/internal/admin/admin.go`
(`routes`). The phone API walkthrough is in `docs/API.md`.

## 4a. Remote PCs

The **Remote PCs** menu in the web UI adds Linux and macOS computers on your
local network over SSH, so GoProxy can check them and, later, configure them.
Only Linux and macOS are supported. A PC with Windows' own SSH server is recognised
by its greeting and refused with that reason; nothing runs on it.

### Requirements on the PC

- The SSH server (`sshd`) is running and reachable from GoProxy's machine.
- The PC has a loopback, private (LAN) or link-local address. Public addresses
  are refused. A hostname must resolve only to such addresses.
- `sh` is present. The remote login shell may be anything (for example fish);
  GoProxy runs its scripts with `sh -s`.
- A user account you can log in to, with a home directory where `~/.ssh` can be
  created.

### Add a PC

1. Remote PCs → **Add PC**. Enter a name, the host (LAN address or hostname),
   the port (default `22`) and the user.
2. GoProxy connects only far enough to read the PC's host key and shows its
   fingerprint, `SHA256:…`. Compare it with the fingerprint the PC shows (for
   example, `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` on Linux, or the
   same command on macOS) and press **Confirm** only if they match. Nothing else
   runs on the PC until the key is confirmed.
3. Choose how GoProxy gets its key onto the PC:
   - **Use my SSH password once.** Type the password and press **Install**. GoProxy
     logs in once with that password, appends its public key to
     `~/.ssh/authorized_keys` and checks that key login works. The password is
     used for that request only. It is not stored, logged or shown again.
   - **I'll add GoProxy's key myself.** The dialog shows the command from
     `GET /api/machines/ssh-key`. Run it on the PC (copy it with the Copy button),
     then press **Check now**.
4. The PC shows **Online** when its status check succeeds. A status check reads
   the OS, the architecture, the OS version and the installed opencode version.
   A version outside the tested 2.5.x line gets an "untested version" badge.
5. **How often the PCs are checked.** Settings → **Check Remote PCs** sets how
   often GoProxy checks every confirmed PC, also with no browser open: Off, every
   30 seconds, every minute (default), 2, 5 or 15 minutes. The setting is
   `settings.machineCheckSec` in the API: `0` means never (only **Check now**, and
   no PC alerts), otherwise 15 to 3600 seconds. The web UI shows the results: it
   reads them at the same interval while the tab is visible, and at once when
   something about a PC changed. It checks a PC itself only when there is no
   recent result, for example right after GoProxy started. What you are typing on
   a PC page stays when the page updates. An automatic check does not add an entry
   to the PC's activity list.
6. **Open web UI.** The blue **Open web UI** button (in the list, next to
   **Open terminal**, and in the PC page's Overview) opens the PC's web UI in a
   new tab. It is disabled, with the reason as its tooltip, until the PC is
   online and its host key is confirmed, and the Web UI section has "Reachable
   from the local network" on.

GoProxy's SSH key is created on first use and stored in `config.json` (see
`SECURITY.md`). A second install does not add a duplicate line to
`authorized_keys`.

### Changed host key

If a PC is reinstalled, its host key changes. GoProxy then refuses every action
on that PC and shows a red banner: "This PC's identity changed. Confirm only if
you reinstalled it." Compare the new fingerprint, then press **Confirm**. Do not
confirm a key you did not expect.

### Remove a PC

Open the PC, choose **Remove**. Tick **Also remove GoProxy's key from the PC** to
delete GoProxy's line from the PC's `authorized_keys` first. If that cannot be
done, the PC is kept in the list, so nothing is forgotten silently. Without the
tick, GoProxy only forgets the PC; the key stays on the PC until you remove it.

### Activity and limits

Each PC has an activity log (newest first) with the action, the result and a
short detail. It never contains passwords, keys or script output. The log is in
memory and is lost on restart.

The opencode, Web UI and Usage sections of a PC are described in the next
subsection. The terminal is described after it.

### Set up opencode on a PC from GoProxy

A PC's page has actions for opencode. Each one runs as a job: the page shows a
live log of the job's lines and the result. Only Linux and macOS are supported.
Only a web login can start an action; phone (device) tokens get 403. One action
runs at a time per PC. A second one is refused with "another action is running
on this PC" until the first ends. Actions on different PCs run in parallel.

**Setup OpenCode** is the one button for a PC in any state. It asks for a web UI
password of your choice (8 to 128 plain characters; the user name is
`opencode`) and a default model, then does four steps and skips the ones already
done:

1. installs OpenCode 2, or updates an older opencode to it;
2. connects opencode to GoProxy;
3. makes the chosen model opencode's default (`deepseek-v4.1-flash` unless you
   pick another), after backing up the config file it changes;
4. turns on opencode's web UI on the local network and checks from GoProxy that
   it opens with that login and that opencode has the chosen models.

It ends with the address to open. If GoProxy cannot reach the web UI, the PC
probably has a firewall: allow the port there, for example
`sudo ufw allow 49374/tcp` in the PC's terminal. Installing needs about 1 GB of
free disk space; with less, it says how much is free and changes nothing.
Pressing it again later is safe; leave the field empty to keep the current
password. The single steps below are under **Single steps**.

**AI access to Remote PCs from this PC's opencode.** Setup can also add GoProxy's
MCP server to opencode on the PC, so an agent there can list the Remote PCs, run
commands on them and get short SSH logins (see "MCP server" below). Tick the PCs
it may use; with any ticked, Setup has a fifth step before the web UI:

- it makes the PC's own MCP key, named "opencode on <PC name>", for exactly the
  ticked PCs, or for **All PCs, also ones added later** (then the single ticks are
  hidden, and a PC you add later is reachable without running Setup again, once
  its host key is confirmed). Running Setup again replaces the key: the old one is
  deleted, its running calls end and its SSH logins are taken back;
- it writes the key to `goproxy-mcp.key` next to opencode's config (mode 600)
  and adds the server `goproxy-pcs` under `mcp.servers` in the config, which
  reads the key with `{file:<absolute path>}`. A backup is written first, and
  every other byte of the config is kept;
- the web UI step restarts opencode's service, which loads the server.

It needs the MCP server on (Settings → AI access to Remote PCs) and the admin
password when your last entry is over 10 minutes old, like **New key**. Ticking
no PCs (API: `"mcpMachines": []`) takes the access away again: the key is
deleted, and the server and the key file are removed from the PC. API: the
`mcpMachines` (or `"mcpAllMachines": true`) and `adminPassword` fields of
`POST /api/machines/{id}/actions/setup`.

**Models.** The **Models** section of a PC turns models on and off for opencode on
that PC and sets its default. Every model is listed once, whichever providers
serve it: GoProxy picks the provider and moves to the next one when it runs
out. A new setup turns on only the default model. A PC without its own choice
follows **Show in opencode** on the Models page.

**Save** applies the choice at once: GoProxy writes the default, restarts
opencode's background service on the PC, then asks the running opencode for its
models and default until both match (up to 30 seconds). The line under the button
says what is live, or what is not and why. Open opencode windows stay open, but a
prompt that is running stops; tell that session to continue. Save again to repeat
the check. An opencode started with `--standalone` does not use the background
service and has to be restarted by hand.

**Install.** Downloads and runs the OpenCode 2 installer,
`https://opencode.ai/v2/install`, on the PC (it needs `curl` there). The plain
`opencode.ai/install` only installs OpenCode 1, which cannot work with GoProxy.

**Update.** On OpenCode 2 it runs `opencode upgrade` (time limit 5 minutes). On
OpenCode 1 it asks first, then installs OpenCode 2 and keeps the old program as
`~/.opencode/bin/opencode-<version>.bak`. Connect, Disconnect and Web UI need
OpenCode 2 and say so on an older one.

**Connect.** Signs opencode on the PC in to GoProxy, so the PC uses GoProxy
without a copied key (time limit 2 minutes). GoProxy:

1. finds the opencode binary: `~/.opencode/bin/opencode` first, then `opencode`
   on the PC's `PATH`;
2. runs `opencode auth login opencode --method device` on the PC, with the
   GoProxy address as its server (`<GoProxy address>/console`);
3. reads the one-time code that command prints and approves that code for the
   PC's GoProxy user. It approves no other pending sign-in, so a sign-in you
   started elsewhere stays pending;
4. removes the old hand-made `goproxy` provider block from the PC's opencode
   config (details below).

The PC's GoProxy user is named `opencode on <PC name>`. It is created the first
time and reused after that. If the sign-in fails after the approval, the user's
sign-in tokens are revoked, so a retry starts clean.

**Disconnect.** Runs `opencode auth logout` on the PC for the sign-in labelled
with your workspace name, then revokes the PC's GoProxy sign-in tokens (time
limit 30 seconds). Use it to stop a PC from using GoProxy. It does not remove
opencode.

**What Connect changes on the PC:**

- It runs the opencode sign-in command above. This writes opencode's own sign-in
  credential on the PC. Disconnect removes it.
- In `${XDG_CONFIG_HOME:-~/.config}/opencode/`, it looks at `opencode.json`,
  `opencode.jsonc` and `config.json`. For each file that has a
  `provider.goproxy` block, it:
  - writes a backup next to it, named `<file>.bak-goproxy-<YYYYMMDD-HHMMSS>`
    (mode 600), before any change;
  - removes only the `goproxy` member and keeps every other byte of the file, such
    as other providers and key order;
  - writes the file through a temporary file and a rename, so it is never half
    written.
- The model ids of the old `goproxy` block are copied into GoProxy's
  **Show in opencode** list, but only while that list has never been set. Later
  changes to the list in GoProxy are not overwritten.
- A `.jsonc` file without comments is edited like a `.json` file. One with
  comments is left alone, because removing a block would mean rewriting them;
  the job then tells you which block to remove by hand.

**Web UI.** opencode can serve its web UI from a background service on the PC.
The **Web UI** section of a PC turns it on or off:

- **Reachable from the local network** writes `hostname` `0.0.0.0` (on) or
  `127.0.0.1` (off) into the service settings file
  `${XDG_CONFIG_HOME:-~/.config}/opencode/service.json`. The **port** is kept
  unless you change it; the default is `49374`. The **password** is kept unless you
  rotate it. Other keys in `service.json` are kept.
- GoProxy writes the file itself, with mode 600. The password is never put on a
  command line, so it does not show in the PC's process list or shell history.
- Then GoProxy restarts the service (`opencode service restart`).
- **Show password** asks for the admin password again if the last entry is more
  than 10 minutes old, the same as the terminal. **New password** creates a
  new random password of 20 letters and digits.
- GoProxy never shows the password in the PC list or in job logs.

> **Risk.** Anyone with the web UI password can run commands on that PC as the
> user that runs opencode. Turn the web UI on the local network only when you
> need it, use a password you generated, and turn it off again when you are done.

The **Usage** section shows the PC's GoProxy user, its requests and tokens for
today and its cost for the week, from the existing per-user statistics. It also
has **Revoke sign-in** (the same as `/api/users/{id}/console-revoke`) and
**Reconnect** (runs Connect again).

**Requirement for Connect: the PC must reach GoProxy.** The address GoProxy gives
the PC is, in order:

1. the opencode address in **Settings → opencode** if you set one;
2. the proxy's bind address, if the proxy listens on one specific address;
3. this computer's address on the network route to that PC.

The proxy listens on `127.0.0.1` by default. A PC on the local network cannot
reach that address. Either make the proxy listen on the LAN (`proxyBind`, which
needs an admin password or token, see section 2) or set the address in **Settings
→ opencode**. Otherwise Connect stops with "this PC cannot reach GoProxy" and
changes nothing.

**Troubleshooting**

- **"this PC cannot reach GoProxy".** See the requirement above. Check that the
  PC can open `http://<GoProxy address>:4880/healthz` (the default proxy port).
- **"opencode is not installed; use Install first".** Run Install, or install
  opencode on the PC yourself and check again.
- **Two opencode installs.** If the PC has opencode both in `~/.opencode/bin` and
  elsewhere on its `PATH`, GoProxy uses `~/.opencode/bin/opencode`. Remove the other
  install, or make sure the one you want is in `~/.opencode/bin`.
- **"the sign-in code is not pending" or "could not approve the sign-in".** The
  sign-in took too long or was already used. Press Connect again.
- **"sign-in did not print a code".** opencode did not start a sign-in. Run
  `opencode auth login opencode --method device` on the PC yourself and read its
  output.
- **"opencode 1.x on this PC is too old".** Press **Update to OpenCode 2** on the
  PC's page first.
- **A `.jsonc` file still has the goproxy block.** The file has comments, so
  GoProxy left it alone. Remove the block by hand.
- **Job log lines are missing.** GoProxy hides any line that looks like it
  contains a password, token or secret. Only the last 100 lines are kept.
- **The job is still running.** Install and Update can take up to 5 minutes. The
  page shows the job until it ends, then keeps its log until you press
  **Close**. A second action on the same PC is refused
  with 409 until then.

### Set up DeepSeek Harness (DSH) on a PC

DeepSeek Harness (`@deepseek-ai/dsh`, a developer preview by DeepSeek) is a
coding agent with a web UI. A PC's page has a **DeepSeek Harness (DSH)**
section next to opencode.

**Set up DSH** does everything in one job and skips finished steps:

1. Installs Node 24 (from nodejs.org, checked against its `SHASUMS256.txt`) and
   DSH (npm) under `~/.local/share/goproxy/dsh`, about 1.1 GB, and writes
   `~/.local/bin/dsh` so `dsh` works in a terminal (an existing `dsh` of your
   own there is left alone). No sudo; nvm or the system's Node are not touched.
   It needs `curl` and 1.5 GB free in the home folder.
2. Creates the GoProxy user **dsh on <PC>** and writes its key to
   `~/.dsh/.env` as `GOPROXY_API_KEY` (mode 600; other lines stay). GoProxy keeps
   only the key's hash, as for every user. Adds GoProxy's provider (OpenAI chat,
   `http://<GoProxy>:4880/v1`, the PC's Models list with context size, image
   input and reasoning levels) and the default model to `~/.dsh/cordis.patch.yml`,
   the file DSH's own Settings write; your other entries and comments stay.
3. Runs the web UI as the user service `goproxy-dsh.service` (systemd; on macOS
   the LaunchAgent `ai.goproxy.dsh`, untested) on 127.0.0.1, port 3080 by
   default, or on the PC's local-network address with "reachable from the local
   network" on. It turns on lingering when the PC allows it, so the web UI also
   runs after a reboot without a login. Where lingering is off, the section says
   that the web UI stops at logout, with the button **Keep it running**.
4. Waits for DSH's login line and checks that the web UI answers.

**Open DSH** (on the PC page and in the PC list) shows DSH's web UI through
GoProxy, at `/pc/<id>/dsh/` on GoProxy's DSH gateway: the admin address at a
port of the PC's own. The first Open DSH gives the PC the first free port from
`settings.dshGatewayPort` on (default admin port + 1, so 4882, 4883, …; set in
`config.json`, applies after a restart). The PC keeps its port (`dshGatewayPort`,
shown in the PC's DSH section) until it is removed; when another program took
it, Open DSH moves the PC to the next free one. A firewall on GoProxy's machine
must allow one port per PC. The separate ports keep a PC's pages away from the
admin UI's login and from the other PCs' DSH. GoProxy
reaches the web UI over its SSH connection to the PC, reads DSH's login token
there and signs in itself; the browser gets only a GoProxy cookie for that
path, in exchange for a one-time link (`POST /api/machines/{id}/dsh/open`, the
admin password again after 10 minutes). It works with the web UI on the PC
only, from any device that reaches GoProxy, and ends with the GoProxy login
(logout also closes open DSH connections). **Copy login link** (single steps)
gives DSH's own link, for a browser on your network without GoProxy; a link
opened from another site's page needs one reload there (DSH's cookie is
`SameSite=Strict`).

**AI access to Remote PCs:** tick PCs in the DSH section (or **All PCs, also
ones added later**) and press Set up DSH: DSH on that PC gets its own MCP key
("dsh on <PC>", in Settings → MCP keys) for those PCs, or for every PC now and
later (API: `"mcpAllMachines": true`), and GoProxy's MCP server as `goproxy-pcs` in its MCP servers
(the list DSH's settings show). The key is only in `~/.dsh/.env`
(`GOPROXY_MCP_KEY`). Same rules as Setup OpenCode: MCP on, admin password
again after 10 minutes; untick all to take it away. Disconnect and removing
the PC delete the key (removing a PC also deletes opencode's key of that PC).

**GoProxy's quota in DSH:** Set up DSH also installs a small plugin
(`~/.local/share/goproxy/dsh/plugin`, an `insert` row in
`~/.dsh/cordis.patch.yml`) that puts GoProxy's quota into DSH's composer bar as
two numbers, **5-hour · 7-day** (for example `51% · 69%`), next to DSH's own
activity and usage (they show once a chat has a turn); hovering names them.
Each percentage has its own colour: green under 50%, amber 50 to 68%, red from
69% or when the window is full. Clicking it shows each window with its reset time, the accounts (benched
ones with the time they are back) and a link to the GoProxy dashboard. The
numbers are GoProxy's pool meters, the same as opencode gets; a benched account
counts as used. They come from `goproxy/quota.json` on the DSH gateway, so the
plugin shows them when DSH is opened with Open DSH; opened directly it shows
"GoProxy" only. Disconnect removes the plugin; Update DSH rewrites it.

**DSH's own settings win:** DSH applies its web-profile file
`~/.dsh/profiles/web/cordis.patch.yml` after GoProxy's `~/.dsh/cordis.patch.yml`.
If that file defines a provider named `goproxy` (an older manual setup may), it
replaces GoProxy's, and DSH never reaches GoProxy: the model does not answer
and GoProxy records no request from the PC's dsh user. The PC check notices it
and the DSH section shows a warning; rename or remove that provider in the
file (GoProxy does not change it), then use Restart web UI.

**Not connected:** when DSH is installed but not connected (after Disconnect,
or after Restart web UI without setup), the main button reads **Connect to
GoProxy** and a warning says what is missing; Open DSH offers to connect first.

**What GoProxy sends DSH:** the PC's Models list (or all models) with each
model's context size, real output limit (without it DSH asks for 128000
tokens on every request), image input and reasoning levels; `store` off; the
PC's wait for the first answer as the request timeout (saving it on the PC
page updates DSH); and a wait of 12 h 30 min between two parts of a reply
(`streamIdleTimeoutMs`), so a turn held by Pause in peak hours (GoProxy holds
a paused streaming request up to 12 hours) or by the wait for quota is not
ended by DSH.

**GoProxy's part stays up to date by itself:** the models, limits, compaction
settings and the quota plugin that GoProxy writes carry a mark on the PC
(`~/.local/share/goproxy/dsh/goproxy.rev`). When a check of a connected PC finds
another mark than this GoProxy would write (a new GoProxy, a changed setting or
model list), GoProxy writes its part again ("Brought DSH up to date with
GoProxy" in the Activity). It restarts nothing: DSH reads the settings on its
next request, and a new quota plugin with its next start. When this fails, it
tries again after an hour. Every DSH button writes the same part.

**Versions and going back:** *Update DSH* installs the new version in a folder
of its own (`~/.local/share/goproxy/dsh/versions/<version>`) while the old one
goes on running, then switches (`npm` is a link to the one in use) and restarts
the web UI. When the new one does not start, GoProxy goes back to the old one and
the job says so. The previous version stays on the PC (about 1 GB):
*Go back to <version>* (single steps) uses it again. GoProxy remembers the version
you went back from, and Update everything leaves it out until you press *Use
<version> again* or a newer one comes out.

**Sessions:** DSH sends no session id (measured with 0.3.0), so GoProxy shows
all DSH traffic of one PC as one session, "DeepSeek Harness on <PC>", with its
statistics and Pause in peak hours. Single DSH chats are not told apart, and
the cache guard does not see DSH. DSH has no place to show GoProxy's quota;
the GoProxy dashboard shows it. The link holds a
token that DSH makes new at each start of the web UI. It is read from the PC on
each click, never stored, logged or shown, and needs the admin password again
after 10 minutes, as the terminal does.

**Single steps:** *Restart web UI* applies a new port or the local-network
switch. *Update DSH* updates Node 24 and DSH and restarts the web UI; when both
are the newest already, nothing restarts.
*Disconnect* stops the web UI, removes GoProxy's provider, default and key, and
revokes the key; DSH, its sessions and your own settings stay.

Saving the PC's **Models** also updates a connected DSH; it reads the change on
its next request, without a restart.

The PC's status shows DSH's version, its Node, whether it is connected (the key
in `~/.dsh/.env` is its user's; the PC sends GoProxy only the key's hash) and
whether the web UI runs and answers. A `GOPROXY_API_KEY` saved in DSH's own
settings, set in the environment DSH starts in, or in a project's `.env` wins
over `~/.dsh/.env`; GoProxy does not see those.

Disconnect revokes the key on GoProxy's side first, so it stops working even
when the PC is offline or its files cannot be edited; removing a PC from
GoProxy revokes it too. Two PCs never share a DSH user, even with the same
name.

API: `POST /api/machines/{id}/actions/dsh-setup` (`{port, localOnly,
defaultModel}`), `dsh-update`, `dsh-restart` (`{port, localOnly}`),
`dsh-rollback`, `dsh-linger`, `dsh-refresh`, `dsh-disconnect`;
`GET /api/machines/{id}/dsh` (status);
`POST /api/machines/{id}/dsh/login` (`{password?}`, the link). See `docs/API.md`.

### Restarts, updates and work on the PC

A restart of opencode or DSH stops the answer that is running there. GoProxy
knows which requests each program has open, so before an action that restarts
one (update, web UI settings, Models, the wait, Disconnect, the DSH steps) it
asks when that program works or had a request in the last 5 minutes:

- **When idle:** the action waits and starts by itself after 5 minutes without
  a request, within 24 hours. The PC's page shows it with **Do it now** and
  **Cancel**. Other actions can run meanwhile; one action can wait per PC. A
  waiting action is lost when GoProxy restarts.
- **Do it now:** the restart happens at once.

The setups and Disconnect DSH cannot wait. Only requests through GoProxy
count: a tool that runs longer than 5 minutes without a request looks idle.

**Update everything** (the PC list) shows for every PC what would change, then
updates opencode and DSH on all PCs that are online, side by side, with one
progress line per PC. What is the newest already is not touched. The list and
the PC page show "<version> available" when there is a newer one. GoProxy asks
for the newest versions once a day, at `opencode.ai` and `registry.npmjs.org`,
when it has Remote PCs; the request carries nothing about you or your PCs.

API: `whenIdle: true` in the action's body; `work`, `job` and `waitingJob` in
`GET /api/machines/{id}`; `POST /api/machines/{id}/jobs/{jobId}` with
`{"do": "now"}` or `{"do": "cancel"}`; `POST /api/machines/update-all`.

### Wait for the first answer

opencode gives up on a request whose reply has not started after a set time.
Large requests (many screenshots: each step resends the earlier ones) can need
longer. The wait is 600 s (10 minutes) by default.

- **General:** Settings → opencode → Wait for the first answer (5, 10, 15, 20 or
  30 minutes; a stored value of another length is listed too). It is saved with
  the other opencode settings. It also covers computers that sign in to GoProxy
  but are not Remote PCs.
- **Per PC:** the PC's page → opencode → Wait for the first answer. "Same as
  Settings" uses the general value. Save stores the value and runs a job that
  restarts opencode on the PC (a prompt that is running there stops) and checks
  that the running opencode has the value. Its last line says what is live, for
  example "opencode on pc-b now waits up to 10 minutes for the first answer."
- An offline PC, or one without opencode or without a sign-in, keeps the value;
  it applies at the next start of opencode.
- opencode reads the value when it starts. Changing the general value does not
  restart anything.
- Limits: 60 to 3600 seconds (config `headerTimeoutSec`, API `headerTimeoutSec`).

### Terminal

**Open terminal** (the dark button next to **Check now**, in the list and on a PC's
page) opens a login shell on that PC in a window over the page, the same as `ssh`
would. It needs an online PC with a confirmed host key. When the session ends,
the window says why; press Enter or **Reconnect** to start a new one.

- **It goes on without the browser.** Close the window, reload the page or let the
  phone sleep: GoProxy keeps the shell and what runs in it for 24 hours. **Back to
  terminal** opens it again, from any browser, with its last output (up to 256 KB).
  When the connection breaks, the page connects again by itself. One browser at a
  time: the newest one gets the terminal, the other one says so. The PC's Overview
  lists the kept terminals.
- **What ends it:** **End**, `exit`, signing out in the browser that used it last,
  a new admin password, removing the PC, 24 hours without a browser, and a restart
  of GoProxy. For work that must survive that too, use `tmux` on the PC. A terminal
  nobody typed into is not kept.
- **Password re-check.** A web login must have entered the admin password in the
  last 10 minutes. If it has not, the dialog asks for the password once, then the
  terminal opens. A wrong password is refused and counts toward the same login
  lockout as a failed sign-in. The operator admin token never asks.
- **Phone tokens cannot open a terminal.** A device (phone) token gets 403.
- **One use, one PC.** Each terminal gets a ticket that is valid for 60 seconds,
  works once, and only for the PC it was issued for. A reused, expired or
  other-PC ticket is refused.
- **Origin.** The browser must load the admin page from the same origin. Other
  origins are refused at the websocket upgrade.
- **Limits.** At most 8 terminals at once across GoProxy, kept ones included; one
  more says "Too many terminals open". A window with no traffic in either direction
  for 30 minutes closes with "Closed after 30 minutes idle"; its shell is kept.
- **Errors.** If the PC's host key has changed, the terminal closes with "This
  PC's identity changed" and nothing is run. If GoProxy cannot connect, it closes
  with "Couldn't connect".
- **Recorded.** The PC's activity log gets "Terminal opened" and "Terminal closed"
  with the session length, and "Terminal opened again". Keystrokes and command text
  are never logged or stored; the last output of a kept terminal is only in memory.
  The terminal runs as the SSH user set for the PC, not as root.
- **Not recorded anywhere else.** The ticket is not logged. The activity log is in
  memory, like the rest of it.

### Apps on a PC

**Apps on this PC** (on the PC's page) opens web apps that run there, such as a dev
server, in this browser, also when they answer only on the PC itself (`localhost`).

1. GoProxy looks which programs listen on the PC and shows them. Click one, or enter
   its port and a name, and press **Add and open**. A PC can have 20 apps.
2. The app opens in a new tab, on a port of GoProxy's own that it keeps (from the
   same range as Open DSH: `settings.dshGatewayPort` up to 127 ports more). A firewall
   on GoProxy's machine must allow that port; the card names one.
3. The admin password is asked again after 10 minutes, as for the terminal. The page
   ends with the GoProxy login, or when you remove the app.

- To the app, GoProxy looks like a browser on the PC: `Host` and `Origin` are
  `localhost:<port>`. Live reload (websockets), event streams, cookies and redirects
  work.
- **"… is not running"**: nothing on the PC answers on that port. Start the app; the
  page tries again every 5 seconds.
- **"… does not allow connections to its programs"**: `AllowTcpForwarding` is off in
  the PC's `sshd_config`.
- **Not supported:** apps that only speak https; a page that calls another port of
  `localhost` from the browser (add that port as an app, or let the dev server proxy
  it); service workers; and, over plain http from another device, what browsers allow
  only on https, such as the camera.
- API: `GET`/`POST /api/machines/{id}/apps`, `DELETE …/apps/{app}`,
  `POST …/apps/{app}/open`. Config: `machines[].apps`.

### MCP server (AI access to Remote PCs)

Lets an AI client (for example Claude Code or Codex) run commands and long jobs on a
PC, read and write files there, or get a short SSH login for its own key. See
SECURITY.md before you turn it on.

1. Open Settings and find "AI access to Remote PCs (MCP)". Turn the switch on (the
   admin password is asked if the web login is older than 10 minutes). The card shows
   the address to give the client, with a copy button. API: `PUT /api/mcp` with
   `{"enabled": true, "password": "<admin password>"}`.
2. Create a key with "New key": give it a name and tick the PCs it may use (none is
   ticked by default), or tick **All PCs, also ones added later**: the key then
   reaches every Remote PC, also one you add later as soon as its host key is
   confirmed, and the key list shows "All PCs". The key is shown once, with a copy button and setup text for
   opencode, Claude Code and Codex. Store it in the client's own secret store. The
   setup text reads it from the environment variable `GOPROXY_MCP_KEY`; set it with
   `export GOPROXY_MCP_KEY=<key>` in the shell (or the service) that starts the client.
   API: `POST /api/mcp/keys`.
3. Connect a client:
   - opencode (`opencode.json`): `{"mcp":{"servers":{"goproxy-pcs":{"type":"remote","url":"<address>","headers":{"Authorization":"Bearer {env:GOPROXY_MCP_KEY}"},"timeout":{"execution":620000}}}}}`.
     Restart opencode afterwards (`opencode service restart`); the variable must be set where its service starts.
   - Claude Code: `claude mcp add --transport http goproxy-pcs <address> --header "Authorization: Bearer $GOPROXY_MCP_KEY"`.
   - Codex (`~/.codex/config.toml`): `[mcp_servers.goproxy-pcs]`, `url = "<address>"`,
     `bearer_token_env_var = "GOPROXY_MCP_KEY"`, `tool_timeout_sec = 620`.
4. Change a key with "Edit" (name, PCs; adding a PC or turning on All PCs may ask
   for the admin password; going back from All PCs to a list ends the key's
   commands and SSH logins on the PCs the list leaves out).
   The key itself cannot be shown again: make a new key if it is lost.

To take access away: "Delete" the key (its running commands and jobs end and its
temporary logins are taken back), remove a PC from a key, or switch the whole server
off. The PC page lists commands, jobs, files and SSH grants with the key's name under
Activity (in memory only).

**History.** "Show what AI tools did" in the same card lists every tool call, refused
ones too, newest first, by PC and by key: when, the tool, the command or path (the
first 300 characters, without the secrets GoProxy recognizes), the exit code or why
it did not work, and how long it took. Output and contents of files are never in it. The
file is `mcp-history.log` in the data folder (mode 0600): at most 2 MB and 90 days.
In low-write mode new calls wait in memory for up to 30 minutes. Requests without a
valid key, or while the server is off, are not in it.

**Jobs.** `run_command` ends after 600 seconds at most. `start_job` is for longer
work: the command runs on the PC in a session of its own (`setsid`; a process group
of its own where that is missing, as on macOS) and goes on when the connection or
GoProxy ends. Its state is on the PC only, in `~/.local/share/goproxy/jobs/<job id>/`
(mode 700): `cmd`, `out` (the output), `pid`, `exit`. Limits per PC: 4 running jobs
over all keys, 10 MB of output per job (the job goes on, its further output is
dropped and the output says so), ended jobs are removed after 7 days, or when there
are more than 50. The clean-up runs when a job is started or listed.
- "lost" means the job ended without an exit code: the PC restarted, or something
  killed it. If jobs are lost as soon as they start, look at the PC's
  `/etc/systemd/logind.conf`: with `KillUserProcesses=yes` systemd ends everything of
  a user who logs out. `loginctl enable-linger <user>` on the PC avoids it.
- Stopping ends the job's process group and what descends from it. A service the
  job started through systemd or Docker goes on.
- A PC that cannot be reached when a key loses its access is tried again for 8 hours,
  as long as GoProxy runs. After that, or after a restart of GoProxy, such a job runs
  to its end.

**Files.** `read_file` reads text (64 KB per call at most) and refuses binary files.
`write_file` writes at most 256 KB per call to a temporary file next to the old one,
which then takes its place with the same mode, owner and group. A file whose owner or
group the PC's user cannot keep is refused.

What the PC needs for `get_ssh_access`: sshd, `awk`, `cmp`, `mv`, and GNU or BSD
`date`. The expiry is written in the PC's local time. A PC without these answers with
an error and its `authorized_keys` is not changed. GoProxy only removes expired lines
when it next connects to that PC; sshd refuses an expired line by itself.

Turning the server off, deleting a key, or taking a PC from a key ends the running
calls and jobs and removes the SSH lines in the background; a line that could not be removed
ends at its expiry. This also finds logins given before a restart: each line carries
the id of its key, so in the first 8 hours after a start (the longest access) GoProxy
asks every PC the change is about. Later it asks only PCs with a login it gave. Keys,
the switch and the PC lists live in `config.json`; a restart keeps them.

Checks: `POST /mcp` with a wrong key gives 401 (server on or off); a GET gives 405;
after a key is deleted its requests give 401.

## 4a0. Routing and Models pages

**Routing** has everything that decides which account answers:

- **Who is next?** Choose a model. The router says which account gets the next
  request and why, and gives every other account its place and reason. The same
  answer is on the Models page and in `GET /api/routing/preview`.
- **My order.** *Use up what expires first* (the default): the order says which
  provider goes first; of a provider's accounts the one whose quota resets first is
  used first. *Exactly my order*: always the first account that has quota
  (`settings.exactAccountOrder`). *Use first* puts one account before all others.
- **Exceptions for a model.** The accounts for one model (or for all models without
  their own exception), top first, and what happens when these are out: use the other
  accounts, or stop. An exception counts for every name of the model: with a provider
  or a maker in front, and for a dated build such as `-1214`. Provider groups are
  shown here too and are changed on the Accounts page.
- **When quota runs low.** The switch threshold, whether other providers may help out
  (`settings.crossProviderFailover`), and how long a request waits.

**Models** shows each model once, by family, the most used of the last 30 days first,
the rest behind **Show all models** or the search. A star keeps a model on top. Each
provider's line has its price per 1M tokens (the one GoProxy counts with), peak price
and build date. A click opens the limits, the plan's allowance, the address and id for
a client, and **Show in opencode**. The list comes from `GET /api/models`.

## 4a1. When all accounts are out of quota

GoProxy normally moves to the next account or provider. When none is left, a
streaming request (opencode's normal replies) waits: GoProxy sends the reply
headers at once, opencode shows "all accounts are out of quota, the first one is
back at …", an SSE comment every 15 seconds keeps the connection open, and the
request is sent when an account can take it again. A request without streaming
waits up to 280 seconds and then gets `429` with `Retry-After`.

The longest wait is **Routing → When quota runs low → When all accounts are out of quota**
(`settings.quotaWaitHours`, 1 to 72 hours, default 12; 0 answers at once). A
limit that resets later than that, for example a weekly window, is answered at
once with the reset time. The kill switch never waits. The time a request waited
is left out of the first-token time in Statistics and on the dashboard.

The note in opencode names the real reason: out of quota, rate-limited, or busy.
Busy means that every Open-Design account has 10 requests running, which is all
the plan allows at once. GoProxy takes the first account that is free, waits up
to 30 seconds for one, then asks other providers' accounts, and after that waits
as above. A request without streaming gets `429` with `Retry-After: 5`. Being
busy never benches an account and never raises the "all accounts limited" alert.

That alert (web UI, desktop, phone) comes when the wait starts, once per model,
and again only after an account has served the model in between.

## 4a2. When a provider's reply breaks off

| What the client has seen so far | What GoProxy does |
|---|---|
| Nothing but headers, keep-alives or the start of a message | Asks the next account; the client notices nothing. The try is listed in the request's details. Without another account: the provider's own error, or a 502. |
| Text, reasoning or a tool call | Ends the stream with one error event in the client's own format ("upstream stream interrupted"), so the client retries instead of taking half an answer as complete. |
| The end of the answer (`finish_reason`, `[DONE]`, `message_stop`, `response.completed`) | Nothing: the answer is complete, whatever happens after it. |

To make the first line possible, a stream is held until its first content, for
at most 60 seconds; a reply without streaming is held until it is complete (up
to 4 MB). A provider that sends no content within 4 minutes, or goes silent for
5 minutes in the middle of an answer, counts as broken off.

## 4a3. When a conversation is longer than the model's context window

GoProxy drops the oldest turns (never the system prompt or the newest turn) and
puts a note in their place. It estimates the tokens itself and learns from the
provider's counts how far off the estimate is, for each session separately. The
cut stays where it is for many turns, because moving it costs the prompt cache.

If the provider still answers "too long", GoProxy cuts tighter, sends the request
once more, and remembers the correction. The client sees an error only when the
newest turn alone does not fit.

## 4a4. Open requests, Cancel and speed

The dashboard's **Now** list (`GET /api/requests/active`) shows every open
request: paused for peak hours, waiting for quota, uploading, waiting for the
first token, streaming, with the account that is asked. "Uploading" ends when the provider has the whole
request. **Cancel** ends it in any of these phases. The client gets the error
"This request was cancelled in GoProxy", which opencode, Claude Code and Codex
do not repeat; the request log has status 499 and "cancelled in GoProxy". No
account is benched for it. A client that leaves by itself is a 499 too. Neither
counts as a failed request.

**Short outages.** When the connection breaks before any part of the answer
arrived, when the provider answers 502 to 504 (or Cloudflare's 520 to 530), when
the internet is gone, or when an account's VPN tunnel is still starting, GoProxy
sends the request again by itself: after 1, 5, 15 and then every 30 seconds.
Without any connection it keeps trying for 10 minutes (2 minutes for a tunnel; a
request without streaming for less than 5 minutes in all). A provider that had
received the request is asked four times more. After that the client gets the
real error. The Now list says "could not be reached; trying again", the request
log lists every try, and after 30 seconds the chat shows one line about it.

**Slow answers.** opencode and DSH give up 5 minutes after they sent a request
when no answer has begun. A streaming request that waits longer than 2 minutes
gets its headers and an empty event every 15 seconds until the answer begins. An
error after that arrives as an event in the stream, not as an HTTP status. An
upload may take as long as it needs; a provider that has begun to answer has 4
minutes for the first content.

**Speed** is output tokens divided by the time from the first to the last token
of the answer, in every place that shows it. The wait for the first token is a
number of its own and leaves out time held for peak hours or quota. An answer
without streaming, or one that is too short (under 32 tokens or 250 ms), has no
speed and shows "—". Reasoning tokens count when the answer contains the
reasoning; when the provider only reports their number, they are left out,
because they were written before the first token that can be seen. The live
number is an estimate from the text (4 characters per token) and comes after the
first second of answer.

A request is priced, and counted in the provider's usage window, at the time it
was sent (`sentAt`), not at the time it arrived.

## 4a5. What happens at a stop or restart

1. GoProxy writes the usage totals and the state to disk.
2. Requests that wait for peak hours or quota end with "GoProxy is restarting;
   retry", which clients send again. Open web UI, tray and DSH pages are closed
   and connect again by themselves.
3. Answers that are being written may finish, for up to 7 seconds. What is still
   open then ends with the same retry error (status 503 in the request log).
4. GoProxy writes the totals and the state again and removes its VPN containers.

GoProxy can restart itself (after a restore, section 4a8). It does the same steps
and then starts its own program file again as the same process, with the same
options and environment, so systemd, Docker and `goproxy.sh` do not notice. When
that fails it ends with an error: systemd and Docker then start it, after
`goproxy.sh start` you do. A stop signal during the restart stops it.

`goproxy.sh stop` and `docker/compose.yaml` wait 30 seconds before they kill the
daemon. A container started before this setting existed gets it at the next
`docker/goproxy-docker.sh up`.

## 4a6. Notifications

The bell in the web UI lists the last 50 alerts since the start
(`GET /api/events/history`). With a channel set in **Settings → Phone
notifications** (ntfy, Gotify or a webhook) each of them is also sent there. An
alert is something to act on or to wait for:

| Alert | When |
|---|---|
| Account key rejected | the provider does not accept an account's key |
| All accounts limited | no account can serve; once, until an account serves again, with the time it goes on |
| Session waiting | a request is held for peak hours or quota longer than the time set in the card (default 10 minutes) |
| Request failed after failover | a request failed on more than one account. A request you stopped and a usage limit do not count |
| Remote PC offline | a PC has not answered the automatic check for the time set in the card (`settings.machineAlertMinutes`, default 5 minutes). Only the automatic check decides this. A PC whose host key is not confirmed, or has changed, is never reported as offline |
| Remote PC disk almost full | the home disk is 90 % full |
| DeepSeek Harness stopped | its service failed on a PC |
| Remote PC job done / failed | a job on a PC page ended. A switch in the card keeps these in the bell only |
| Session stopped (cache guard) | the cache guard stopped a session |
| Nightly backup failed | the nightly backup did not work; once, until one works again (section 4a8) |

One account on the bench is not an alert: GoProxy moves to the next one.

The ntfy topic URL, the webhook URL and the Gotify token are secrets: who has one
can read or send the notifications. The web UI, the API and an export never show a
saved one. In Settings leave the field empty to keep it, or press **Remove** and
save. An import of an export keeps the ones that are saved.

## 4a7. Self-check and history of changes

**Settings → Self-check** (`GET /api/selfcheck`) lists what is wrong, the worst
first, and then what is fine: warnings of the start, the last save, files other
users can read (**Fix** makes them private), free disk space (warning under 1 GB,
error under 200 MB), the clock (compared with the time in the providers' normal
answers; warning from 30 seconds, error from 10 minutes), refused keys and old
usage readings, VPN tunnels, phone tokens unused for 30 days, and Remote PCs
(changed host key, stopped DSH, opencode too old, disk 90 % full), and the nightly
backup when it is on. It asks no
provider and no PC. Accounts that are off and PCs that are asleep are no problem.

**Settings → History of changes** (`GET /api/audit`) lists logins (failed ones
too) and every change: when, by whom (web login, admin token, or the name of a
phone token), from which address. "not done" marks a change that was refused or
failed. It has names of accounts, PCs and settings, never their values. The file
is `audit.log` in the data folder: at most 1 MB and one year.

## 4a8. Backup and restore

**Settings → Backup → Back up now** (`POST /api/backup/create`) makes one
encrypted file, `goproxy-backup-<date>.gpbackup`, with everything needed to bring
GoProxy back or to move it. You choose a passphrase of at least 10 characters.
Nobody can open the file without it, and GoProxy cannot show it again.

| File in the data folder | In a backup | Why |
|---|---|---|
| `config.json` | yes | accounts with keys, users, phone tokens, MCP keys, Remote PCs, GoProxy's SSH key, settings, prices. It is stored without the config password, inside the encrypted file |
| `admin-credentials.json` | yes | the web login |
| `state.json` | yes | quotas, benches, the preferred account, the pause switch |
| `sessions.json` | yes | names and switches of the sessions |
| `requests.log`, `usage-ledger.json`, `usage-hours.jsonl` | yes | Statistics and the request list. In low-write mode the list comes from memory |
| `audit.log`, `mcp-history.log` | yes | History of changes, and what AI tools did on Remote PCs |
| `backup-passphrase` | yes, if there | so that the nightly backup goes on after a move |
| `open-design-control-key` | yes, if there | written by hand and used by `goproxy.sh`, from its next `start` |
| `config-password`, `admin-token`, `tray-token` | no | they belong to this computer; the new one has its own |
| `admin-initial-password.txt` | no | only for the first login |
| `*.bak`, `config.json.bak-*`, `*.corrupt-*` | no | old copies |
| `request_bodies.log`, `retained-tool-results/` | no | prompts and answers |
| `catalog/`, `vpn/` | no | fetched or made again |
| `goproxyd.log`, `*.pid`, temporary files, `backups/`, `before-restore-*` | no | no use on another computer |

The exports below it stay as they are: parts of this, not encrypted.

**Restore a backup**, on the same card or on the first page of an empty GoProxy:

1. Choose the file and enter its passphrase. GoProxy reads it to the end and
   shows its date, version, computer (known only when GoProxy has an SSH key), and
   the number of accounts, users, PCs and requests. Nothing changes yet. A wrong
   passphrase, a damaged or cut file, a file of a newer format and a file with
   anything foreign in it are refused with the reason.
2. **Restore and restart** unpacks the files into `restore-pending`, encrypts the
   config with this installation's config password (if it has one), and restarts
   GoProxy as in section 4a5. The start puts the files in place before it reads
   any. A start that is cut off there goes on at the next one, so GoProxy never
   runs with some old and some new files.
3. Log in with the user name and password from the backup.

Everything is replaced, not merged. Only the addresses of the proxy and the web UI
stay those of this computer, so that you find it again; the preview says when the
backup has others. After a move, stop the old GoProxy: two of them would use the
same accounts and log in to the same PCs.

**To go back**, stop GoProxy and move the files from
`before-restore-<date>` in the data folder back into it (`config.json` to where it
was). GoProxy never deletes this folder. It has keys: delete it when you do not
need it. If a restore could not be done, GoProxy starts as it was and says so in a
warning. If the start says "the restore is not finished", solve the cause it names
(a full disk, for example) and start again.

**The nightly backup** (`PUT /api/backup/nightly`, `settings.nightlyBackup`) is off
by default. It runs at 3:00, or as soon as GoProxy runs again after that, and once
when you turn it on. The files are named `goproxy-nightly-<date>.gpbackup` with
mode 0600 and go to `backups` in the data folder or to a folder you choose. That
folder must exist: when its disk is not connected, the backup fails and does not
fill the disk below. GoProxy keeps the newest 7 (1 to 365) and deletes only files
with exactly this name. A backup on the same disk does not help when the disk
breaks.

The passphrase of the nightly backup is in `backup-passphrase` in the data folder
(mode 0600), because nobody is there to type it at night. The API never shows it.
Whoever can read the data folder has the keys anyway; the passphrase protects the
copies elsewhere. When a backup fails, GoProxy sends one notification, shows the
reason in Self-check and on the card, and tries again every hour.

All of it needs a web login with the admin password entered in the last 10 minutes
(or the operator token). Phone tokens are refused.

## 4b. Low-write mode and the daemon log

Low-write mode keeps writes to the disk low, for an SD card or
any disk you do not want to wear. It is off by default. Turn it on in
**Settings → Low-write mode (SD card)**, or with
`PUT /api/settings {"lowWrite":{"enabled":true}}`. It applies at once, with no
restart. `memoryMB` (32 to 200, default 200) is the total kept in memory while
the mode is on; a value outside that range is a 400. A partial body keeps the
stored `memoryMB`.

| Data | Normal mode | Low-write mode |
|---|---|---|
| settings, accounts, Remote PCs, users | at once | at once |
| usage totals (ledger) and quota state (`state.json`) | every minute at most | every 30 minutes, and at a clean stop |
| sessions (`sessions.json`) | every 30 s when changed | only at a clean stop |
| what AI tools did on Remote PCs (`mcp-history.log`) | at once | every 30 minutes, after 1000 calls, and at a clean stop |
| request list, recorded bodies, retained tool results, daemon log | files | memory only, lost on restart |
| nightly backup (when it is on) | one file a night | the same: one file, and the totals and state are saved with it. The request list goes into the encrypted backup only |

The memory total is shared: request list 15% (at most 8 MB), retained tool
results 20%, daemon log 5% (at most 2 MB), captured bodies the rest. The state snapshot
(`GET /api/state`, `settings.lowWrite`) shows the resolved values.

Turning the mode on loads what the files hold; turning it off writes the memory
content back. A power cut in low-write mode loses at most 30 minutes of totals
and state; the configuration is always on disk.

**Daemon log.** The log is kept in memory in both modes and is shown at the
bottom of Settings (**Log**, loaded when you open it, with Refresh). In
low-write mode only warnings and errors also go to stderr, so `journalctl` or
`docker logs` show them and not the rest. The first lines of a start are kept.

## 4c. Web UI on a phone

Open the web UI in the phone browser at the daemon's address (LAN access needs auth
configured, see `SECURITY.md`). The bottom bar switches pages; More opens the rest.

To put GoProxy on the home screen: in Chrome on Android use the menu, "Add to Home
screen"; in Safari on iPhone use the Share button, "Add to Home Screen". It then opens
without browser bars, with the GoProxy icon.

## 4d. Screenshots: shrink before sending

opencode sends every earlier screenshot again with each step, so a long session
uploads 15 to 18 MB per step. **Settings → Screenshots → Shrink screenshots before
sending** makes them smaller before GoProxy sends them: "To 1024 px" (longest side,
about 40 % of the size) or "To 768 px" (about 25 %). Off is the default. The same
API: `PUT /api/settings {"shrinkImages":"medium"}` ("small", or `""`/`null` for off).

- Applies at once, to every retry and failover of a request. The captured request
  body (Inspect, Replay) keeps the original screenshots.
- Only base64 images in chat, Responses and Anthropic shapes are changed. A result
  is used only when it is at least 10 % smaller. Remote image URLs are never fetched.
- Results are kept in memory (at most 32 MB, least recently used first), so the same
  screenshot costs nothing on the next step, and the bytes stay the same for the
  provider's prompt cache.
- The request list shows `Screenshots: N shrunk, X MB saved` for a changed request.
  The daemon log gets one line per changed request: count, image bytes before and
  after, time, model. No image content or file names are logged.
- The model sees less fine detail; keep it off when small text in screenshots matters.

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

## 6a. Release

The version is the one number in the root `VERSION` file. Every build stamps it
into the binaries through `scripts/version.sh`: `1.0.0` when HEAD is the tag
`v1.0.0`, `1.0.0-dev+<commit>` for any other commit, `1.0.0-dev` without git.
`goproxyd --version` and `goproxy-tray --version` print it and exit.

Steps, in order:

1. Write the `## <version>` section in `CHANGELOG.md` and the release text
   `docs/releases/<version>.md`, and update `README.md`.
   Commit everything. `scripts/release.sh` refuses a dirty tree and a missing section.
2. Run `make check` (includes `scripts/version_test.sh`).
3. Tag the commit: `git tag -a v<version> -m "GoProxy <version>"`.
4. Build the files: `scripts/release.sh` (add `--no-docker` to skip the images).
   It writes `dist/` (gitignored): one `goproxy_<v>_linux_{amd64,arm64,armv7}.tar.gz`,
   `goproxy_<v>_amd64.deb`, `goproxy_<v>_docker_{amd64,arm64,armv7}.tar.gz` (skipped
   with a message when docker or buildx is missing) and `SHA256SUMS`.
   Check: `(cd dist && sha256sum -c SHA256SUMS)`.
5. Check the amd64 archive: unpack it elsewhere, run `./goproxyd --version`.
6. Push the tag: `git push origin v<version>`. This starts `.github/workflows/release.yml`,
   the only place where GitHub builds files: it checks the tag against `VERSION`, runs
   the tests, builds the same files and keeps them as an artifact of that run. A push
   to `main` builds nothing; a pull request runs the checks only (`ci.yml`).
7. Publish: `gh release create v<version> dist/goproxy_<version>_* dist/SHA256SUMS --title "GoProxy <version>" --notes-file docs/releases/<version>.md`
   (review with `--draft` first). Nothing is published automatically.

`scripts/release.sh` prints these commands at its end; it never tags, pushes or uploads.
A release archive has no source tree: its `goproxy.sh` runs `status`, `start`,
`logs` and the rest, and refuses `build`.
