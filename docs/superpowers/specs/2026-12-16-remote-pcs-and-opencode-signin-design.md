# Remote PCs and the opencode sign-in: design

Date: 2026-12-16. Status: approved by the owner on 2026-12-16 (implementation via subagents). Builder-check answers folded in.

## Why

GoProxy serves opencode on several PCs on the home network. Today each PC
needs a hand-edited `goproxy` provider block in opencode's config: 15 models,
their reasoning variants, image support and limits. Every model change
means editing it again; the owner's opencode folder holds about 20 backup
copies from such edits. opencode also cannot see GoProxy's quota, so the
owner opens GoProxy's web UI to find out how much is left.

The goal: set up a PC once from GoProxy, never touch its opencode by hand
again, and see GoProxy's remaining quota inside opencode (TUI and web app)
using opencode's own built-in usage screens, not a plugin.

## What the owner gets

- In opencode, `/usage` (TUI) and "View usage" (web app) show three meters,
  5-hour, Weekly and Monthly, for the whole GoProxy pool. Below them is a
  "$ left · resets at" line per model. opencode's own "Running low on <model>"
  and "<model> limit reached" pop-ups work for the model in use.
- opencode gets GoProxy's model list from GoProxy itself. New or renamed
  models, limits, prices and variants change in GoProxy only.
- A new **Remote PCs** menu in GoProxy's web UI lists the PCs and connects
  to each one over SSH. Each PC has a page with setup options: connect its
  opencode to GoProxy, turn opencode's web UI on with a password, install or
  update opencode, see and revoke its sign-in, and open a terminal in the
  browser that works like `ssh`.

## Goals

1. GoProxy acts as opencode's sign-in server ("OpenCode Console"
   compatible), supplying the provider config and usage data.
2. Remote PCs: add a PC by SSH, check its state, remove it.
3. Browser terminal to any added PC.
4. Per-PC setup options that drive opencode's own CLI over SSH.

## Non-goals

- Windows PCs (planned later; keep OS-specific commands behind one seam so
  Windows can be added).
- PCs outside the local network.
- Managing anything on a PC other than opencode and GoProxy's own SSH key.
- Replacing opencode's other settings (MCP servers, skills, agents, other
  providers such as `local-vllm` or `zen-go-direct`).

## Anti-goals (would make this a failure even if it works)

- Inference breaks or slows down because a sign-in endpoint is slow or
  failing. Usage endpoints must answer from cached data, never wait on an
  upstream call.
- GoProxy's token is ever sent to opencode.ai.
- GoProxy stores SSH passwords, runs `sudo`, or runs commands the owner did
  not trigger.
- A phone or other device token gives a shell on a PC.
- A setup action silently destroys an existing opencode config (every edit
  keeps a backup).

## Constraints

- opencode 2.5.1 is the tested version. opencode marks the usage API as
  "experimental", so record each PC's opencode version and show "untested
  opencode version" when it differs from 2.5.x.
- PCs run Linux or macOS. opencode is installed per user in
  `~/.opencode/bin`; no root needed.
- The remote login shell may be fish (it is on the owner's main PC). Every
  remote script runs as `sh -s` with the script on stdin, so the login
  shell's syntax never matters.
- Only private-network or loopback addresses: 10/8, 172.16/12, 192.168/16,
  link-local, IPv6 ULA, 127/8 and ::1 (so the GoProxy host itself can be
  added when it runs sshd). A hostname must resolve to one of those, checked
  at every connect.
- Project conventions (AGENTS.md) hold: never log keys, tokens, passwords,
  prompts or responses; JSON additions are `omitempty`; existing
  `config.json` and `state.json` still load; tests are hermetic.
- New dependencies: one small permissively licensed (MIT/ISC/BSD) websocket
  library, and xterm.js plus its fit add-on vendored into the embedded web
  UI (MIT, pinned, with license files). SSH uses `golang.org/x/crypto/ssh`, already a dependency.

## Verified facts about opencode 2.5.1

Checked on 2026-12-16 by reading the installed binary's bundled code. Then
proved end to end with an isolated opencode profile against a throwaway
fake server. The fake is kept at
`/tmp/claude-1000/s/201020516176/scratchpad/tools/fake_console.py`; port its
request shapes into test fixtures, since the scratchpad is temporary.

- `opencode auth login opencode --method device --answer server=<url>`
  signs in to a Console at any URL, with no prompts and no browser. It
  prints `Enter code: XXXX-XXXX` and the verification URL, then polls.
- Requests opencode makes, all JSON:
  1. `POST {server}/auth/device/code`, body
     `{"client_id":"opencode-cli","supports_org_scope":true}`.
     Reply: `{device_code, user_code, verification_uri_complete, expires_in, interval}`.
  2. `POST {server}/auth/device/token`, body
     `{"grant_type":"urn:ietf:params:oauth:grant-type:device_code","device_code","client_id"}`.
     Reply while waiting: 400 `{"error":"authorization_pending"}` (also
     `slow_down`). Reply on success:
     `{access_token, refresh_token, expires_in, org_id}`.
     Refresh uses `grant_type=refresh_token`. A 400 with
     `{"error":"invalid_grant"}` signs opencode out ("Reconnect OpenCode
     Console").
  3. `GET {server}/api/user` returns `{id, email}`. `GET {server}/api/orgs`
     returns `[{id, name}]`. Both use the Bearer token.
  4. `GET {server}/api/v2/config` (Bearer, `x-org-id`) returns a config
     document. A 404 means none; a 401 with `{"_tag":"Unauthorized"}`
     signs out.
  5. `GET {server}/api/policies/current-budgets` (Bearer, `x-org-id`) returns
     per-model dollar limits. A 403 means none.
  6. `GET {origin of server}/zen/go/v1/usage` (Bearer, `x-opencode-org-id`)
     returns `{"usage":{"rolling"|"weekly"|"monthly":{status:"ok"|"rate-limited", percent, resetsAt}}}`.
     A 403 means none.
- The config document may hold `providers`, `mcp`, `policies` and
  `websearch`. Providers in it are tied to the sign-in automatically
  (`integrationID: "opencode"`), and opencode sends the sign-in's access
  token as `Authorization: Bearer` to that provider's `baseURL`. Verified
  with a real prompt.
- `policies: [{action:"provider.use", resource:"opencode", effect:"deny"}, {…"opencode-go"…}]`
  removes opencode's own Zen providers, so the token never goes to
  opencode.ai.
- Model entries that omit `capabilities.input` default to text plus image.
  GoProxy must set it explicitly.
- opencode re-reads the config about every 5 minutes, and after a 401 or 403
  from the provider. It re-reads usage when the usage screen opens and after
  every finished prompt.
- opencode calls nothing else under `{server}` in this setup. Answer 404
  for anything unknown.
- Both the TUI and the web app served by `opencode serve` have the usage
  view (TUI `/usage`; web app "View usage", "OpenCode Go usage" meter).
- `opencode service start|stop|restart|status|get|set` manages opencode's
  own background server and web UI (hostname, port, password in
  `~/.config/opencode/service.json`).
- A second opencode profile defaults to the same background-server port
  as the first; give it its own port (`opencode service set port`).

## Approaches considered

1. **GoProxy as opencode's Console server (chosen).** One sign-in gives
   opencode the provider config, the key and the usage data, all native.
   Verified end to end. Cost: uses an API opencode labels experimental; only
   one Console sign-in is active per opencode, so a real OpenCode Console
   account cannot be active at the same time (the owner accepted this; the
   Go subscription goes into GoProxy as an account instead).
2. **opencode's well-known URL login.** Delivers a provider config, but
   not usage, and needs a local command to fetch the token. That means two
   logins and a helper program. Rejected.
3. **Keep editing opencode's config file over SSH.** Usage would need a
   plugin, which the owner ruled out, and model edits would keep coming
   back. Rejected.

For the terminal: websocket (chosen) over SSE plus POST, for typing latency
and resize handling. For SSH: in-process Go client (chosen) over the system
`ssh` binary, so host keys and timeouts are under GoProxy's control.

## Part 1: GoProxy as opencode's sign-in server

### Routes (proxy listener)

| Route | Auth | Purpose |
|---|---|---|
| `POST /console/auth/device/code` | none, rate-limited per IP | start a sign-in |
| `POST /console/auth/device/token` | device code / refresh token | finish or refresh |
| `GET /console/api/user`, `/console/api/orgs` | Bearer | identity |
| `GET /console/api/v2/config` | Bearer | provider config + policies |
| `GET /console/api/policies/current-budgets` | Bearer | per-model limits |
| `GET /zen/go/v1/usage` | Bearer | pool meters |
| `GET /console/{org}/activity/overview` | none | redirect to GoProxy Statistics |
| anything else under `/console/` | – | 404 |

The `server` value opencode uses is `http://<GoProxy LAN address>:<proxy
port>/console`. A new setting, "Address opencode uses to reach GoProxy",
defaults to the LAN address of the proxy listener. The proxy listener must
already be on the LAN, which needs auth configured; the UI explains this
when it isn't.

### Sign-in and approval

- Codes: `XXXX-XXXX`, uppercase letters and digits without look-alikes.
  Valid 10 minutes, poll interval 2 seconds.
- `verification_uri_complete` points at a new approve page in GoProxy's web
  UI (admin listener). It shows the code, the requesting IP and the time,
  with Approve and Deny. It needs an admin web login.
- When GoProxy runs the sign-in itself over SSH (Part 4), it reads the code
  from the command's output and approves it directly. No browser is needed
  on the PC.
- An approved sign-in creates a GoProxy API user named "opencode on
  <hostname or IP>". The access token is that user's token, so the Users
  page, the per-user statistics and revoking all keep working.
- Org: one fixed workspace, id `org_goproxy`, name from a setting (default
  "GoProxy").

### Tokens

- GoProxy stores only SHA-256 hashes of tokens (`config.User.TokenHash`);
  that rule stays. Each sign-in issues a new random access token and a
  random refresh token. Both are stored hashed on the PC's API user, in a
  new `ConsoleTokens` list (`omitempty`), with the creation time.
- `users.Registry.ByToken` accepts the user's main token or any of its
  console access tokens.
- `expires_in` is 10 years, so opencode practically never refreshes. If
  it does, the refresh issues a new access token and keeps the older ones
  valid. A TUI and a background opencode on the same PC can never sign
  each other out. Keep at most the newest 8 console tokens per user.
- Revoke clears the user's console tokens. After that, the refresh returns
  `invalid_grant` and other calls return 401 `{"_tag":"Unauthorized"}`, so
  opencode shows "Reconnect".
- Reconnect reuses the PC's existing user, which keeps its statistics,
  budget and limits. The approve page lets the owner pick an existing user
  or create "opencode on <hostname or IP>". The default is a user with
  that name if one exists.

### Provider config sent to opencode

- One provider, id from a setting (default `goproxy`), name "GoProxy",
  package `@ai-sdk/openai-compatible`, `settings.baseURL` =
  `<GoProxy LAN address>/v1`.
- Model ids stay exactly as clients use them today. Bare names (the
  OpenCode Go catalog ids, routed through groups, model redirects and
  failover) and `commandcode/<vendor>/<slug>` ids for Command Code are the
  ids `/v1/models` serves. Open-Design catalog models are added as
  `open-design/<id>`; that prefix already pins the provider. Embedding
  models are left out.
- Which models opencode sees: only those marked **Show in opencode** on
  the Models page. The mark is stored per model id in a new
  `settings.opencode.models` list.
  - While that list has never been set, it is seeded on the first Connect
    of any PC (Part 4) from the model ids in that PC's existing `goproxy`
    block. On the owner's PC that is the same 15 models as today.
  - With no seed at all, opencode gets every chat model.
- Each model carries:
  - its name
  - `limit.context` and `limit.output`, from model facts
  - `cost`: input, output and cache read/write, from the price table, per
    1M tokens
  - `capabilities`: tools; `input` always explicit, with image only for
    vision models; reasoning efforts
  - `variants`: one per effort the model really supports
    (`config.FactsFor(...).Efforts`, filled from the catalog), named after
    the effort (for example `low`, `high`, `xhigh`), each setting that
    reasoning effort. With no efforts known, there are no variants. The
    request path stays unchanged, so upstreams only receive efforts they
    accept. (Today's hand-made names `max/high/medium/low` change to the
    real effort names.)
- Policies: deny `provider.use` for `opencode` and `opencode-go`.
- A model id in GoProxy must equal the id opencode uses, so the owner's
  `"model": "goproxy/deepseek-v4.1-flash"` keeps working.

### Usage sent to opencode

- **Meters (pool).** Use the same per-account windows as Statistics →
  Providers. Each window maps to a meter: 5-hour → `rolling`, weekly or
  7-day → `weekly`, monthly → `monthly`. For each meter, add up the dollar
  allowance and the dollars used across all enabled accounts with that
  window:
  - `percent` = used ÷ allowance.
  - `rate-limited` only when every one of those accounts is out or benched.
  - `resetsAt` = the soonest reset among them (when capacity comes back).
  - A meter no account has shows 0% with no limit.
  - If no account has any window, answer 403 (opencode then hides the
    meters).
- **Per-model limits.** For each model sent to opencode with a non-zero
  price, look at the accounts that can serve it (`router.Candidates(model)`,
  the same chain inference uses). In each meter's window,
  take the dollars left across those accounts, and report the window with
  the least left. `limitDollars` and `spentDollars` are summed over those
  accounts, `resetsAt` is the soonest reset in that window,
  `coverage:"models"`, `models:[{providerID:<provider id>, modelID, name}]`.
  opencode shows "$X left · resets …" and raises its own warnings from this.
- Both endpoints answer from cached state in under 50 ms.

## Part 2: Remote PCs list

- New menu entry **Remote PCs**. Each row shows:
  - name, address, online or offline, OS and architecture, opencode version
  - status checks: "Connected to GoProxy", "Web UI on", "Untested opencode
    version" (shown only when it applies)
  - last checked time
- **Add PC:** name, host (IP or hostname), port (22), SSH user, then one of:
  - "Use my SSH password once": GoProxy logs in with it, appends its own
    public key to `~/.ssh/authorized_keys`, checks that key login works,
    and forgets the password.
  - "I'll add the key myself": shows GoProxy's public key line and a
    one-line command to paste on the PC.
- **Host key:** the first connection shows the PC's fingerprint
  (`SHA256:…`) for the owner to confirm before anything else runs. A
  changed key later blocks all actions with a clear warning, until the
  owner confirms the new key again.
- **GoProxy's SSH key:** one ed25519 key, generated on first use, stored
  encrypted with GoProxy's other secrets. Public key comment
  `goproxy@<GoProxy host>`.
- **Status check:** one fixed script per check, run on page open, every 60
  seconds while the page is open, and on "Check now", with a 10-second
  timeout. It reads:
  - OS (`uname`; `sw_vers` on macOS)
  - opencode path and version
  - the active opencode sign-in (`opencode auth list --format json`; only
    server and label are kept, never secrets)
  - opencode service status, hostname and port (not the password)
- **Remove PC:** forget it. Optional ticks: "also remove GoProxy's key from
  the PC" and "also revoke its opencode sign-in".
- PCs, host keys and last status are stored in GoProxy's config (encrypted
  file), each new field `omitempty`.

## Part 3: Browser terminal

- On a PC's page, **Terminal** opens a full login shell as the SSH user
  (xterm-256color, resizes with the window).
- Websocket on the admin listener, opened with a one-time ticket like
  `/api/events`, with the Origin checked by `netguard`.
- Only from an admin web login, never with device or phone tokens. Opening
  a terminal asks for the admin password again if it was last entered more
  than 10 minutes ago.
- Limits: 4 open terminals at a time; closes after 30 minutes without
  input or output.
- The activity log records open and close with PC and duration. Keystrokes
  and output are never logged.

## Part 4: Setup options per PC

All actions run fixed scripts over SSH (`sh -s`). Each is recorded in the
PC's **Activity** list (time, action, result, last lines of output with
secrets removed).

- **opencode section**
  - *Install opencode* (when missing) runs opencode's official installer,
    `curl -fsSL https://opencode.ai/install | bash`. It needs curl on the
    PC; if curl is missing, say so.
  - *Update opencode* runs `opencode upgrade`.
  - *Connect to GoProxy*:
    1. Warn if a different opencode Console sign-in is active; it will stop
       being the active one.
    2. Run the sign-in command and approve its code automatically.
    3. Back up opencode's global config file, then remove its `goproxy`
       provider block, editing the JSON in GoProxy and writing it back
       through stdin. If the block sits in a `.jsonc` file with comments,
       don't edit it; show the exact lines to delete instead.
    4. Verify that the PC's opencode now lists the GoProxy models.
  - *Disconnect* logs opencode out of the GoProxy sign-in on the PC and
    revokes its user.
- **Web UI section:** on or off (`opencode service start`/`stop`), listen
  on the LAN or only on the PC, port, and set or change the password. The
  password is generated (20 characters), shown once with a copy button, and
  stored encrypted so it can be shown again after re-entering the admin
  password. It must never appear on a command line on the PC: use a
  stdin-based way to set it (see "Left to the builder"). An "Open" link
  goes to `http://<PC>:<port>`. A note says the web UI lets anyone with the
  password run commands on that PC.
- **Usage section:** the PC's GoProxy user, its last request and today's
  tokens (from per-user statistics), with *Revoke* and *Reconnect*.
- **Phone and device tokens** can read PC status and the activity list.
  Actions, key management and the terminal need an admin web login.

## Testing

- **Sign-in routes:** table tests replay the request shapes recorded from
  opencode 2.5.1 (the six calls above, including pending, success, refresh,
  revoked, 401 and 403 paths) as fixtures under `core/testdata/`.
- **Usage math:** pool meters and per-model limits are tested against
  fixed account windows: mixed providers, benched accounts, a model served
  by two providers, and no windows.
- **Pushed config:** a golden test of the document for a fixed model list,
  including explicit `capabilities.input` and reasoning variants.
- **SSH:** an in-process SSH server (`x/crypto/ssh` server side) runs
  scripts against a temporary home with a fake `opencode` shell script that
  records its arguments. Cover add-PC with a password, key install,
  host-key mismatch, and each setup action. Include a test where the
  remote login shell is fish-like, to show scripts don't depend on it.
- **Terminal:** a websocket test against the in-process SSH server's echo
  shell, covering resize, the one-time ticket, password re-entry, and
  device-token refusal.
- **Manual check, written into `docs/runbook.md`:** an isolated opencode
  profile on the GoProxy host (own HOME and service port) signs in to a test
  instance of GoProxy and shows `/usage`, as done in the spike.

## Order and size

This is a project in four parts, built and shipped in order:

1. **Part 1, sign-in server.** It's usable on its own: the owner can run the
   sign-in command by hand, and a "Connect opencode by hand" panel shows the
   exact command.
2. **Part 2, Remote PCs list.**
3. **Part 3, browser terminal.**
4. **Part 4, setup options.**

Each part gets its own plan and branch, cut from `feature/provider-check`
(or `main` once that is merged).

## Left to the builder

- Package layout (suggestion: `internal/console`, `internal/machines`,
  `internal/sshx`) and handler wiring.
- Choice of websocket library (small, permissive, maintained;
  `coder/websocket`, ISC, is a good default).
- How to set the web-UI password without a command line on the PC. Check
  first whether `opencode service set` can read the value from stdin;
  otherwise merge it into `service.json` via stdin and confirm with
  `opencode service status`.
- Whether opencode's background service survives a reboot on Linux
  (systemd user unit) and macOS (launchd). Check this, and if not, say so
  on the Web UI section.
- The exact variant setting key that makes opencode send
  `reasoning_effort`. Prove it with a test that inspects the request
  GoProxy receives.
- Layout details of the new pages, following the existing pages and the
  mobile rules already in the web UI.

## Calls made for the owner to check

1. The meters show the whole pool. They turn red only when nothing can serve.
2. Each sign-in becomes a GoProxy API user ("opencode on <PC>").
3. Phone and device tokens see PC status only. Actions and the terminal
   need an admin web login. This narrows the earlier "everything the web UI
   has" phone API rule for this one area, for safety.
4. SSH passwords are used once to install GoProxy's key, never stored.
5. No `sudo`, ever. opencode installs per user.
6. Only private-network addresses for now.
7. opencode sees the models marked "Show in opencode". The marks are
   seeded from your current `goproxy` block on the first Connect.
8. The terminal asks for the admin password again after 10 minutes.
9. Model ids stay as today: bare names go through groups and failover,
   `commandcode/…` pins Command Code, and `open-design/…` pins Open-Design.
10. Variants are named after each model's real efforts (`xhigh` and others),
    with no remapping in the request path.
11. A refresh adds a sign-in key and never cancels one. Revoke cancels them
    all. A reconnecting PC keeps its user.
12. The GoProxy host itself can be added as a PC (local addresses are
    allowed).
