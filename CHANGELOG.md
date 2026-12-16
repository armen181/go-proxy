# Changelog

Entries follow the phases of the hardening plan
(`docs/superpowers/plans/2026-12-14-goproxy-hardening-and-improvements.md`).
Commit subjects are the detailed record: `git log --oneline`.

## Unreleased

### opencode: wait time for the first answer, general and per PC

- opencode gave up after its own 300 s when a request was large (many
  screenshots), and GoProxy logged 499 "client canceled". The sign-in config now
  sets `settings.headerTimeout`. The default is 600 s.
- Settings → opencode → Wait for the first answer: 5, 10, 15, 20 or 30 minutes.
  `settings.opencode.headerTimeoutSec` (0 or missing = 600; 60 to 3600).
- Remote PC page → opencode → Wait for the first answer, "Same as Settings" first.
  `PUT /api/machines/{id}/header-timeout` stores it and runs a job that restarts
  opencode on the PC and checks the running opencode's value. Offline PCs keep
  the value until opencode next starts.
- The PC detail shows `headerTimeoutSec` and `headerTimeoutEffectiveSec`;
  `GET /api/settings` shows the general value.

### Screenshots: shrink before sending (off by default)

- New setting `settings.shrinkImages` (`""` off, `"medium"` to 1024 px, `"small"` to
  768 px), in Settings under "Screenshots" (on phones in the Connection group). It
  shrinks the base64 screenshots of a request before the account is picked, so every
  retry sends the smaller body. The captured body keeps the originals.
- The shrink is JPEG quality 60, area-averaged, transparency on white, never
  enlarged, used only when at least 10 % smaller. Deterministic output keeps the
  provider's prompt cache working. Images above 20 million pixels and anything that
  does not decode are left as they are.
- Results are cached in memory by SHA-256 (at most 32 MB). Requests record
  `imagesShrunk` and `imageBytesSaved`.

### Web UI: aligned account cards and Remote PC checks

- Dashboard account cards keep the same six parts in the same order (head, key,
  bench line, plan text, tracked usage, bars) and use subgrid, so the parts of
  cards in one row start at the same height. A bench line takes its space only
  where a card in that row has one. Without subgrid the bars sit at the bottom.
- The plan text now shows only the plan and balance. The credits are shown once,
  by the bars, and the text is in the normal font.
- Remote PCs: an **Open web UI** button (primary blue) next to **Open terminal**
  in the list and on the PC page. It opens the PC's web UI in a new tab, and it is
  disabled with a reason when the PC is offline, not confirmed or not reachable
  from the network. The old Open link in the Web UI section is gone.
- Settings → **Check Remote PCs** (`settings.machineCheckSec`, default 60, 0 =
  never, or 15 to 3600). The list and an open PC page re-check at that interval
  while the tab is visible. Automatic checks are marked `auto` and add no activity
  entry.

### Fixed: account menu

- Accounts: Edit, VPN, Pause and Delete in an account's menu did nothing after a
  live usage update had replaced the row. An open menu stays open over such an
  update, and it opens upwards near the end of the page.

### Removed: mirror requests, response cache, webhook alerts

- Removed three features that were unused and off by default: traffic
  mirroring (settings `mirror*`), the local response cache (`responseCache`,
  `responseCacheMaxMB`, header `X-GoProxy-Cache`) and webhook alerts
  (`webhook*`, header `X-Webhook-Secret`). Replay of a captured request stays.
- Settings page: the "Redaction" card is gone and redaction is now always on.
  Before, error texts in the request log and responses shown by Inspect were
  scrubbed only with that switch or body capture on. `redactEnabled` is ignored;
  `redactPatterns` and `redactReplacement` still work. The card "Request
  capture & mirroring" is now "Request capture".
- Old `config.json` files with these keys still load. A save drops them. A PUT
  with a removed key is ignored. Old request-log lines with `cacheHit` or
  `mirrored` still load.
- Removed metrics: `goproxy_cache_hits_total`, `goproxy_mirrored_total`.
  `GET /api/state` no longer has the removed keys.

### Phone layout (web UI)

- On phones (up to 720 px wide, or a short landscape screen with touch) the web UI has
  a bottom tab bar (Dashboard, Sessions, Statistics, Remote PCs, More), dialogs open as
  sheets above the on-screen keyboard, the terminal fits the space above the keyboard
  and has Left, Right, Ctrl+C and Paste keys, and buttons, fields and small text reach
  phone sizes. The desktop layout is unchanged.
- "Add to Home Screen" works: a web app manifest and icons (GoProxy opens without
  browser bars). The login hint now states the real lockout (5 failures in 15 minutes,
  15-minute block).

### Phone layout: statistics, models, sessions

- On phones (same breakpoint as the rest of mobile.css) the statistics tables, the
  model price list and the Sessions card read as cards: the name on top, the most
  important values visible, the rest behind "Show details". Filters stick under the
  top bar, provider windows show a used-share bar, the models page has a search
  field and a price-list select, and the chart shows a bar's values on tap. Desktop is
  unchanged.

### Phone layout: settings, accounts, Remote PC page

- On phones the Settings cards become a list of sections in five groups (Connection,
  Accounts and quota, AI access and PCs, Storage, Advanced). Each opens and closes on a
  tap and shows its current value (On/Off, 98%, Every minute, 2 keys) when closed; the
  open ones stay open through redraws. "Pause routing" stays visible at the top. Labels
  stand above full-width fields. Desktop keeps its cards in their order.
- Accounts on phones: the drag handle is hidden; every account's menu has "Move up"
  and "Move down" (also on desktop), with the same save as a drop, the list kept in
  place and a toast with the new place. Badges wrap onto their own line.
- Remote PCs on phones: the buttons sit two in a row with Check now below; the PC page
  sections open and close (Overview and opencode open first); the Models list scrolls
  inside its card, rows are 48 px and "Default" is a 44 px target.

### AI access to Remote PCs (web UI)

- Settings card "AI access to Remote PCs (MCP)": on/off switch, the MCP address with
  a copy button, keys with their PCs and last use, and create, edit and delete dialogs.
  A new key is shown once with setup text for opencode, Claude Code and Codex.
- PC page: command and SSH-grant entries in Activity open on click, and a line shows
  which keys may use the PC.
- Dialogs with `dismissible: false` now also ignore Escape.

### Agent skill documents

- `/skill.md`, `/skills`, `/llms.txt` and the new `/.well-known/skills/` routes
  (GET and HEAD) are built from the live instance: the public URL or the address
  the caller used, whether a key is needed (the real auth rule), the providers with
  an enabled account, the current model list (each model once, bare ids, default
  first), the sign-in command, and the error meanings. A browser gets the markdown
  as text.
- The documents no longer tell an agent to read the admin token, and they no longer
  list LAN addresses. When the MCP server is on, a second skill describes the
  Remote PCs tools.

### MCP server for Remote PCs

- `POST /mcp` on the proxy listener (MCP Streamable HTTP, stateless). Off by
  default; switched on in Settings or with `PUT /api/mcp` (password needed).
- MCP keys (`gpm_`, stored as SHA-256, shown once) each list the PCs they may use.
  Tools: `list_pcs`, `run_command` (as the PC's user, through `sh -c`), and
  `get_ssh_access` (a restricted, expiring SSH line for the client's own key).
- Commands and grants appear in the PC's activity log with the key's name; device
  tokens do not see the command text.

### Low-write mode and the daemon log

- Low-write mode (Settings → Low-write mode, off by default) keeps SD card
  writes low: usage totals and quota state are saved every 30 minutes, and the
  request list, recorded bodies, retained tool results and the daemon log stay
  in memory (lost on restart) within a memory total of 32 to 200 MB.
- The daemon log is kept in memory and shown in Settings → Log (newest 500
  lines, `GET /api/logs`; web login or operator token only).
- The preferred account and the kill switch are saved at once in both modes.

### Docker

- GoProxy runs as a container (`docker/goproxy-docker.sh up`): one image for PC
  and Raspberry Pi, all state in `docker/data`, first admin password from
  `docker/.env`, and `docs/docker.md` for setup, import and updates.

- The tray is a standalone program (`goproxy-tray --url … [--token-file …]`):
  goproxyd no longer starts, stops or knows about it, and the Settings "Tray icon"
  switch is gone. Old `trayEnabled` values still load and save and do nothing.
  Desktop notifications from a device token come from `/api/events`; use
  `goproxy.sh tray start|stop|autostart`.

### Models in opencode

- Open-Design models offer the thinking efforts of the same model in the
  OpenCode Go list (for example low, high and max for DeepSeek V4.1 Flash).
- Every model shows up once in opencode. GoProxy picks the provider and moves to
  the next one when it runs out.
- **Open terminal** is next to **Check now** in the Remote PCs list. The terminal is
  now a window over the page: it no longer opens out of view, Full screen covers
  the whole window, and after a session ends Enter starts a new one.
- The log of a finished setup job has a **Close** button.
- Each remote PC has a **Models** section: which models its opencode lists, and
  its default. Setup OpenCode sets the default and starts with just that model.
- Saving a PC's models restarts opencode there and checks that the running
  opencode really has the new list and default; the result shows under **Save**.
- Terminal colours are readable on the dark background.
- Fixed: complete answers were logged with the error "context canceled" when the
  client closed the connection at the end marker, before the provider closed its
  side, as opencode does. A connection closed in the middle of an answer now says
  "the client closed the connection before the answer ended".
- Fixed: the web UI sent its security headers (Content-Security-Policy,
  X-Frame-Options and others) only on the first compressed load of each page after
  a start. They are now on every load.
- Fixed: with that policy in place the terminal lost its font, colours and cursor.
  It now styles itself in a way the policy allows; the policy is unchanged.

### Setup OpenCode

- One button on a PC's page installs OpenCode 2 or updates to it, connects it to
  GoProxy and turns on its web UI with a password you choose, then checks that
  it opens.

### Changed behaviour to know about

- Importing a config needs a web login; phone (device) tokens get 403.
- A restore keeps this GoProxy's remote PCs, SSH key and opencode sign-ins.
  Exports leave them out.
- The address opencode uses (Settings → opencode) must be on the local network,
  and only a web login can change it.

### Phase 0: foundation and the outage

- `make check` (gofmt check, vet, race tests) and hermetic tests: the admin
  tests use upstream fakes instead of the real OpenCode host.
- The OpenCode catalog decodes per entry. Object-shaped `modalities` no longer
  fail the whole `/v1/models` list.

### Phase 1: security

- Secrets are read from files, `LoadCredential` or environment variables, not
  argv. The committed admin token was removed.
- Proxy auth runs before the request body is parsed. Non-loopback binds need
  auth. A Host and Origin guard covers both listeners.
- Web login: no default password in code, a generated first-run password that
  must be changed, lockout by client address and username, one-time SSE tickets.
  `?token=` is no longer accepted in URLs.
- Settings, import, mirror, webhook and OpenVPN config validation. Import keeps
  device tokens.
- Prompt capture is off by default. Captured bodies are redacted, pruned on a
  schedule and purged when capture is turned off.
- VPN egress fails closed. Transports are cached and have timeouts.
- Config uses a versioned Argon2id envelope with authenticated header data.
  The data directory permission is checked.

### Phase 2: correctness

- Failover only uses eligible accounts. Client cancellation does not fail over.
- The context guard truncates without panicking. Sanitizer fixes are kept.
- Legacy provider paths work. Unknown paths return 404. Methods are honoured.
- Streams report truncation and cap line sizes. Muse-spark replies are translated
  back to chat format with usage. Command Code tool-call indexes are correct.
- Usage is read from large, tiny and Anthropic streaming replies.
- Quota and rate-limit responses are told apart. Local window expiry and named
  benches survive restarts.
- Open-Design errors are classified. Keys are validated per key.
- Config saves are serialized and atomic, with a backup. Accounts without an id
  are kept.
- Request-log rings are atomic and repair torn tails. A durable daily usage
  ledger feeds budgets.
- Router and registry races are fixed. The poller is cancellable, parallel and
  uses the live interval. The mirror runs asynchronously.
- Tray: PCM alignment, map and settings races, command timeouts.
- Tool-result aging runs without retention settings.

### Phase 3: catalog-derived model facts

- Typed catalogs with stale-on-error caching and persistence for every provider.
- A facts registry (`core/internal/config/model_facts.go`) feeds protocol, vision,
  context and output limits.
- Prices come from the catalog, including peak and context tiers.
- Command Code converter keeps more request fields. Unknown fields are logged and
  dropped instead of failing the request.
- Open-Design: control-plane fixes, per-model plan gates fail over without
  flagging the account, and credit calibration in `core/internal/pricing`.

### Product changes (not in the hardening plan)

- Embedded web UI replaces the desktop app (`docs/adr/0001-web-ui-replaces-flutter.md`).
- Statistics: speed and first token, sessions, provider limits, failed requests.
- Sessions: pause in peak hours per session, a default for new sessions, compact
  idle cards.
- Mobile and tablet layout.
- Device API tokens and the OpenAPI description for a phone app
  (`docs/API.md`).

### opencode sign-in through GoProxy

- opencode can sign in to GoProxy with `opencode auth login opencode --method
  device --answer server=http://<GoProxy LAN address>:<proxy port>/console`.
  Approve the code in the web UI. No key is copied by hand.
- Each signed-in PC is an API user, so its usage shows in the per-user
  statistics. Revoke a PC's sign-in from the admin API.
- opencode shows GoProxy's pool usage (`/usage` in the TUI, "View usage" in the
  web app): 5-hour, weekly and monthly meters, and per-model budgets.
- The model list opencode sees is the set marked "Show in opencode" in settings.
- Settings → opencode: provider id (default `goproxy`), workspace name, and the
  address opencode uses to reach GoProxy.
- Sign-in tokens are stored as SHA-256 hashes only.

### Remote PCs

- New **Remote PCs** menu: add Linux and macOS computers on the local network
  over SSH, confirm each PC's host key fingerprint, and check its state (OS,
  opencode version). Windows is not supported yet.
- GoProxy installs its own SSH key on a PC with a password that is used once and
  never stored, or you can add the key by hand with a copied command.
- Removing a PC can also remove GoProxy's key from it.
- Admin API: `/api/machines*`. Phone (device) tokens can read PCs; writes need a
  web login. A `machine.updated` SSE event is sent on each change.
- Remote PCs in the web UI menu. The opencode, Web UI and Usage sections of a
  PC are placeholders for now.
- Browser terminal on a PC (**Open terminal** on the PC's page): a login shell
  over SSH with a PTY. A web login re-enters the admin password after 10
  minutes. Limits: 4 open terminals, 30 minutes idle. Only "opened" and
  "closed" are logged; keystrokes and output are not.
- Admin API: `POST /api/machines/{id}/terminal-ticket` (web login only) and the
  websocket `GET /api/machines/{id}/terminal?ticket=…`.
- Docs: `docs/runbook.md` section 4a, `docs/API.md`, `SECURITY.md` (Remote PCs).
- Set up opencode on a PC from its page, as jobs with a live log: Install,
  Update, Connect (signs the PC in to GoProxy and approves only its own sign-in
  code), Disconnect (signs out and revokes GoProxy's tokens for it).
- Connect removes the old hand-made `goproxy` provider block from the PC's
  `.json` config files after writing a backup. `.jsonc` files with comments are never edited;
  GoProxy names the lines to remove.
- opencode's web UI on a PC can be turned on for the local network with a
  generated or chosen password. The password is kept in `config.json` and is
  shown only after a password re-check.
- Admin API: `/api/machines/{id}/actions/*`, `/webui`, `/jobs/{jobId}` and
  `/webui/password` (web login only), and a `machine.job` SSE event.

### Phase 4: structure and performance

- Requests are parsed once (`core/internal/proxy/envelope.go`): an untouched body
  is forwarded byte for byte, large integers keep their digits and top-level key
  order is kept. On a 4.5 MB chat, memory per request fell from about 7.9x to
  2.8x the body size. The `/v1/responses` context guard, the translators and the
  session and cache-guard readers still decode the whole body.
- `route.go` is split by provider behind a `Backend` interface
  (`backend_opencode.go`, `backend_commandcode.go`, `backend_opendesign.go`), with
  the failover verdicts in a pure `classifyAttempt` pinned by a table test.
- `admin.go` is split into area files. `/api/state` reads cached catalogs and
  refreshes them in the background (at most one refresh per source), so a hung
  upstream no longer stalls it; `catalogStale` marks stale lists. A golden test
  pins the response's key set.

- Failover: the 5xx / connection-reset budget (three failures) is per provider,
  not per request. A provider that keeps failing is skipped and the request
  moves on to the next provider instead of returning 502.
- The vendor-prefix strip and the Open-Design effort repair edit the request
  through the envelope too, so only the model or effort value changes.

### Phase 5: tooling and hygiene

- CI: Linux `make check`, `go mod tidy -diff`, govulncheck, gitleaks and a .deb;
  vet and build on Windows and macOS (the tray and NetNS VPN are Linux-only).
- golangci-lint in `make check`; dead code removed or moved into test files.
- Timing tests use clocks, channels and barriers instead of sleeps; the flaky
  mirror and midnight peak-hour tests are fixed.
- `goproxy.sh run` no longer builds; `./goproxy.sh install`; a reference systemd
  unit in `packaging/systemd/`; the tray shim lives in the repo.
- Tests for `Registry.Test`, `pipeCommandAsResponses`, `Config.Validate`, the
  response capture, the push-to-talk state machine and password change.
- Translated streams (Command Code as Responses, chat as Responses, Responses as
  chat) always send `text/event-stream` and `no-cache`.

### Left to the operator (plan Part B)

- Dependency bumps (`x/crypto`, `x/sys`, `godbus`) and a Go toolchain update for
  the standard-library findings govulncheck reports.
- Rotating the admin token and the NordVPN password; rewriting git history that
  still holds old credential literals.
- The four `//go:build freewip` test files and `stash@{0}`; `internal/stt/hotkey`.
- The Flutter-era packaging scripts for macOS and Windows.

### Docs and hygiene

- AGENTS.md and README.md rewritten to match the code. `SECURITY.md` added.
- Docs moved into `docs/` (`architecture.md`, `runbook.md`, `adr/`, `design/`,
  `archive/`). Credential literals removed from tracked docs. Git history still
  contains them (operator step).
