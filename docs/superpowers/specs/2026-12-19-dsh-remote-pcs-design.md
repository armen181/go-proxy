# DeepSeek Harness (dsh) on Remote PCs

Approved in conversation on 2026-12-19. Facts checked on a real install
(dsh 0.3.0-rc.4, Node 24.24.0, the i5 test PC) against a test GoProxy.

## Why
Remote PCs can only set up opencode. The owner also uses DeepSeek Harness
(`@deepseek-ai/dsh`, a developer preview) and wants the same flow: install,
update, connect to GoProxy, a web UI to open from other devices, and an API
for the Android app. Native dsh API support comes later.

## Goals
- One "Set up DSH" button per PC: install, connect, default model, web UI
  service, check. Finished steps are skipped, so it can be run again.
- Update, Restart (also applies a new port or "this PC only"), Disconnect.
- "Open DSH" opens the web UI signed in.
- Admin API for all of it (Android app), documented.

## Non-goals
Windows. dsh's own API (`/connect`, `remote.mux`). Removing dsh from a PC.
HTTPS for the dsh listener.

## Facts the design rests on (measured)
- Node: dsh needs `^24.22.3 || >=26.13.1`; the i5 had Node 22 (nvm). An
  install is 1.1 GB.
- `dsh --profile web --host <one local address> --port N --no-open`.
  Wildcards are refused. The printed line is `dsh web: http://IP:PORT/?token=…`.
- The token is new at every start; the 30-day browser cookie survives
  restarts. Another Host name than the bound address gets 403 unless given
  with `--trusted-host`.
- `$DSH_HOME` = `~/.dsh`. The home patch `~/.dsh/cordis.patch.yml` (a YAML
  list of `{id, config}` entries) is where dsh's own Settings write, and it
  outranks the profile layer. A `llm-pi-ai` entry with
  `providers.goproxy` (`api: openai-completions`, `baseURL`,
  `apiKeyEnv`) and an `agent-default-model` entry were picked up
  (`dsh --profile web --dump-config`), and `dsh headless` reached GoProxy.
- Keys: `apiKeyEnv` is resolved from `~/.dsh/.credentials.yaml`, the
  launch environment, the project `.env`, then `~/.dsh/.env`.

## Approaches considered
- **Config:** edit the home patch (picked: dsh's Settings show and edit it)
  vs. a `--patch` overlay (dsh refuses UI edits that an overlay overrides, and
  a terminal `dsh` would not see it).
- **Node:** a private Node 24 from nodejs.org, checksum checked (picked: no
  sudo, never touches nvm or the system Node) vs. the package manager (sudo).
- **Web UI access:** dsh on the PC's LAN address with its own token (picked:
  same model as the opencode web UI) vs. GoProxy proxying it over SSH (no LAN
  exposure, much more code; possible later).

## Design
On the PC (all under the owner's account, no sudo):
- `~/.local/share/goproxy/dsh/node` (Node 24 LTS, `latest-v24.x`, sha256
  from SHASUMS256.txt), `…/npm` (`npm install -g --prefix …
  @deepseek-ai/dsh@latest`), `…/web.log` (this run's output, 0600).
- `~/.local/bin/dsh`: a wrapper using that Node, written only when absent or
  GoProxy's own.
- `~/.dsh/cordis.patch.yml`: GoProxy owns `llm-pi-ai.config.providers.goproxy`
  and, at setup, the `agent-default-model` entry. Everything else is kept.
  Parsed and written with gopkg.in/yaml.v3 (new dependency).
- `~/.dsh/.env`: the line `GOPROXY_API_KEY=…` (0600), edited on the PC; other
  lines are kept and never read by GoProxy.
- Web UI service: systemd user unit `goproxy-dsh.service` (Linux; linger is
  turned on when possible) or LaunchAgent `ai.goproxy.dsh` (macOS, untested).
  Bound to the PC's address GoProxy uses, or 127.0.0.1 for "this PC only";
  port 3080 by default; `--trusted-host` for a PC added by name.

GoProxy side:
- An API user "dsh on <PC>" per PC (`Machine.DSHUserID`); its key is written
  to the PC and never stored in clear. "Connected" = the sha256 of the PC's
  key equals the user's token hash (the status script prints only the hash).
- Models: the PC's model list (as for opencode), with context size, image
  input and reasoning levels from GoProxy's model facts; no `maxTokens`
  (dsh would send it as a per-request cap).
- Login link: read from `web.log` over SSH on demand, never stored or logged.

API (admin, web login or device token):
- `POST /api/machines/{id}/actions/dsh-setup|dsh-update|dsh-restart|dsh-disconnect`
  (setup and restart take `{port, localOnly, defaultModel}`), progress via
  the existing jobs endpoint.
- `GET /api/machines/{id}/dsh`: status plus `url`, the current login link.
- The PC's status carries the dsh fields (`dshVersion`, `dshConnected`, …).

## Risks
dsh is a developer preview: config keys and flags may change. Setup ends by
waiting for the login line and a 303 from the token link, so a config dsh
refuses shows up as a failed setup, not a silent one.
