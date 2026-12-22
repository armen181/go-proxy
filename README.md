# GoProxy

GoProxy is a program that runs on your own computer. Your AI coding tools
(opencode, Codex, Claude Code, or a phone app) send their requests to GoProxy
instead of to each provider. GoProxy keeps several accounts and providers
behind one address. For each request it picks an account. When an account runs
out of quota, it uses the next one.

Supported providers:

- **OpenCode Go** (`opencode.ai/zen/go`): subscription accounts with rolling,
  weekly and monthly dollar limits.
- **Command Code GOAT** (`api.commandcode.ai`): GOAT plan accounts. GoProxy
  converts their requests to the OpenAI chat format.
- **Open-Design** (Coding Plan): a model address, plus a control address that
  shows your plan limits. You can connect usage with a device sign-in.

The program has two parts. `goproxyd` is the daemon. It runs the proxy, checks
quotas in the background, serves the admin API and serves the web UI. The web
UI works in a desktop browser and on a phone.

## What it can do

- **Failover.** When an account is out of quota or rate-limited, GoProxy waits
  for it to reset and uses another account or provider.
- **Quota and statistics.** The dashboard shows quota meters. The Statistics
  page shows totals, speed, time to first token, sessions, provider limits and
  failed requests.
- **Sessions.** Each opencode session is listed. You can pause a session during
  peak hours. GoProxy warns when a session keeps missing its prompt cache, which
  costs more on long chats.
- **Remote PCs.** Add Linux or macOS computers on your local network over SSH.
  Use a button to install or update opencode on a PC, connect it to GoProxy and
  turn on its web UI. Open a terminal to a PC in the browser.
- **AI access to Remote PCs (MCP).** AI clients can list your PCs, run commands
  and long jobs on them, read and write files and get a short SSH login. Each client gets its own key, and each key
  lists the PCs it may use. This is off by default. See `SECURITY.md` before you
  turn it on.
- **Phone.** The web UI has a phone layout with a tab bar at the bottom. You can
  add it to the home screen. A phone app can use the admin API with a device
  token.
- **Low-write mode.** For SD cards, as small ARM boards use them. Usage is
  saved every 30 minutes, and the request list and daemon log stay in memory.
  It is off by default.
- **Smaller screenshots.** Optional. GoProxy can shrink screenshots before it
  sends them. It is off by default.
- **API users.** Give a token to another person or device. Usage is counted per
  user.
- **Dictation tray.** A separate program, `goproxy-tray`, shows a tray icon and
  push-to-talk dictation. The daemon does not start it.

## Quick start from source

You need Go 1.21 or newer. `core/go.mod` asks for Go 1.27.5, and an older Go
downloads it for you.

```bash
./goproxy.sh build        # build goproxyd
./goproxy.sh start        # start in the background; waits for /healthz
```

- Web UI and admin API: `http://127.0.0.1:4881/`
- Proxy: `http://127.0.0.1:4880`
- `./goproxy.sh status | logs | restart | stop` manage the daemon.
- `./goproxy.sh autostart on` starts GoProxy at login (systemd user unit).

The data is in `~/.config/goproxy` by default. `goproxy.sh help` lists all
commands and environment variables.

## Quick start from a release file

Each release has these files (see `docs/releases/`):

| File | For |
|---|---|
| `goproxy_<version>_linux_amd64.tar.gz`, `_linux_arm64.tar.gz`, `_linux_armv7.tar.gz` | Linux programs: 64-bit Intel/AMD, 64-bit ARM, 32-bit ARM |
| `goproxy_<version>_amd64.deb` | Debian and Ubuntu (amd64) |
| `goproxy_<version>_docker_amd64.tar.gz`, `_docker_arm64.tar.gz`, `_docker_armv7.tar.gz` | container images, for `docker load` |
| `SHA256SUMS` | checksums |

Check a file before you use it:

```bash
sha256sum -c SHA256SUMS --ignore-missing
```

**Linux archive** (no installation):

```bash
tar -xzf goproxy_<version>_linux_amd64.tar.gz
cd goproxy_<version>_linux_amd64
./goproxy.sh start
```

**Debian and Ubuntu:**

```bash
sudo apt install ./goproxy_<version>_amd64.deb
goproxy start             # also: stop, status, logs, restart
goproxy autostart on      # start at login
```

The tray program `goproxy-tray` in the package also needs `libgtk-3-0` and
`libayatana-appindicator3-1`. GoProxy itself does not.

**Container** (amd64, arm64 or armv7). The archive above has the `docker/`
folder; run these in it:

```bash
docker load -i goproxy_<version>_docker_arm64.tar.gz   # or amd64, armv7
cp docker/.env.example docker/.env                     # set GOPROXY_ADMIN_PASSWORD in it
docker/goproxy-docker.sh up
```

More in [`docs/docker.md`](docs/docker.md), also how to build the image yourself.

## First sign-in

1. Open `http://127.0.0.1:4881/`.
2. On the first start GoProxy makes a random password and writes it once to
   `admin-initial-password.txt` in the data folder (mode 0600); only its hash is
   stored in `admin-credentials.json`. Sign in with it and choose a new password
   (the initial-password file is then removed).
3. Go to **Accounts** and add an account. Each account has a provider, a key and
   an on/off switch. Use **Settings → Config encryption → Encrypt config** (or
   `./goproxy.sh encrypt`) to encrypt `config.json`; keys are then encrypted at
   rest (see `SECURITY.md`).

Five wrong passwords in 15 minutes lock the sign-in for 15 minutes.

## Connect opencode

Use one of these three ways.

**1. Sign-in (recommended, no key copied by hand).** The web UI shows the command
for your address. It looks like this:

```bash
opencode auth login opencode --method device --answer server=http://<address>:4880/console
```

opencode shows a code. Approve it in the web UI. GoProxy then sends opencode its
provider block. The address must be on your local network. You can set it in
**Settings → opencode**.

**2. Remote PC.** Add the PC under **Remote PCs**, then use **Setup OpenCode**
on its page. GoProxy installs opencode there, connects it, and checks it.

**3. Manual provider block.** Use this only when sign-in is not possible. The
exact block for your instance, with its provider id and model list, is in
`/skill.md` on the proxy address (`http://127.0.0.1:4880/skill.md`). This is the
shape only; copy the real block from there:

```jsonc
{
  "provider": {
    "goproxy": {
      "package": "@ai-sdk/openai-compatible",
      "settings": { "baseURL": "http://127.0.0.1:4880/v1" },
      "models": { "<model id>": { "name": "<model id>" } }
    }
  }
}
```

Model ids pick the provider when you use a prefix: `opencode-go/<model>`,
`commandcode/<model>` or `open-design/<model>`. Model ids without a prefix are
routed across all providers.

### Codex and Claude Code

`/skill.md` on the proxy address has the current setup for both:

- **Codex:** a provider block in `~/.codex/config.toml` with `wire_api = "responses"`
  and the base URL `http://127.0.0.1:4880/v1`. The key is read from the
  `GOPROXY_API_KEY` environment variable.
- **Claude Code:** set `ANTHROPIC_BASE_URL` to `http://127.0.0.1:4880` (without
  `/v1`) and `ANTHROPIC_AUTH_TOKEN` to your proxy key.

## Network access and security

- By default GoProxy listens only on this machine (`127.0.0.1`).
- To reach it from other devices on your network, set the bind address in
  Settings. GoProxy accepts an address other than `127.0.0.1` only when a password
  or a token is set up.
- Keys are never shown in full. Prompts are not stored unless you turn on
  **Capture request bodies**. Stored text is always redacted.
- Do not put the admin port on the internet.

Read [`SECURITY.md`](SECURITY.md) for the full model. To report a problem, use the
private route described there.

## Documentation

| Document | What it covers |
|---|---|
| [`AGENTS.md`](AGENTS.md) | guide for contributors and coding agents: layout, providers, endpoints |
| [`docs/runbook.md`](docs/runbook.md) | build, run, flags, Remote PCs, MCP, smoke test |
| [`docs/docker.md`](docs/docker.md) | running GoProxy in a container (amd64, arm64, 32-bit ARM) |
| [`docs/API.md`](docs/API.md) | API for phone apps and scripts |
| [`docs/architecture.md`](docs/architecture.md) | design (partly historical; see its status note) |
| [`SECURITY.md`](SECURITY.md) | threat model, network exposure, secrets, reporting |
| [`CHANGELOG.md`](CHANGELOG.md) | changes per version |
| [`docs/releases/`](docs/releases/) | release texts for GitHub |
| [`docs/adr/`](docs/adr/) | architecture decision records |
| [`docs/design/`](docs/design/) | requirement and design notes (each has a status line) |
| [`docs/superpowers/`](docs/superpowers/) | plans and specs written during development |
| [`docs/archive/`](docs/archive/) | old reviews, notes and bug lists (not maintained) |

## Build and test

```bash
make check      # gofmt check, go vet, golangci-lint, race tests, docs check
```

`make check` needs golangci-lint v2 (`PATH` or `~/go/bin`). The tests do not call
provider APIs. They use `httptest` servers and recorded data in `core/testdata/`.

GitHub runs the same checks for a pull request (`.github/workflows/ci.yml`); this
builds no files. The release files are built only when a version tag such as
`v1.0.0` is pushed (`.github/workflows/release.yml`). A push to `main` starts
nothing.

## Known limits

Not tested yet, or tested only in part:

- The arm64 and armv7 files (archives and container images) have been built, but
  not run on a real device.
- macOS as a Remote PC has not been tested.
- The daemon has not been run on Windows or macOS. It is only checked that it compiles.
- The AppImage build (`packaging/linux/build-appimage.sh`) is best effort and has
  not been tested as a release file.
- Remote PCs: Windows is not supported.
- The web UI is for one admin user. There are no separate admin roles.
