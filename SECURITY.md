# Security

This file describes what GoProxy protects, how it is meant to be exposed, and
how to report a problem. For operating steps see `docs/runbook.md`.

## Threat model

GoProxy holds provider subscription keys (OpenCode Go, Command Code, Open-Design)
and forwards prompts to those providers. The main risks are:

1. **Someone else spends your subscriptions.** A stranger on the LAN, a
   container, or a web page in your browser sends requests to the proxy.
2. **Someone reads or changes the admin API.** It can reveal keys and change
   routing, settings and users.
3. **Secrets leak** through logs, process arguments, backups, captured prompts
   or the browser.
4. **Local users on the same machine** read secrets from `/proc` or from files
   with loose permissions.

Out of scope: a compromised user account on the same machine (it can read
`~/.config/goproxy` directly), and a compromised provider.

## Network exposure

- Defaults: the proxy listens on `127.0.0.1:4880` and the admin API and web UI on
  `127.0.0.1:4881`. A new `settings.proxyToken` must be at least 16 characters.
  A shorter one from an older version keeps working, with a warning in Settings.
- For reaching GoProxy from outside the house, prefer Tailscale (bind to the
  Tailscale address) or a TLS reverse proxy; the LAN listeners themselves are
  plain HTTP.
- **LAN access is opt-in.** Set `settings.proxyBind` and/or `settings.adminBind`
  to a non-loopback address. The daemon honours the request only when auth is
  configured. Otherwise it stays on `127.0.0.1` and reports a warning in
  `GET /api/state` (`core/internal/config/bind.go`):
  - proxy: a `proxyToken` or at least one enabled API user;
  - admin: admin credentials that are not in must-change state, the admin token,
    or a device API token.
- **Host and Origin guard** (`core/internal/netguard`) runs on both listeners.
  - Requests whose `Host` is not an address this machine answers on are refused
    with 421. Loopback names, every IP currently assigned to this machine, and
    the names in `settings.allowedHosts` are allowed. This blocks DNS rebinding.
  - Requests with an `Origin` that is not allowed, or with `Sec-Fetch-Site`
    set to cross-site, are refused with 403. Requests without `Origin` (curl,
    native clients, opencode) pass this rule.
- Do not put the admin listener behind a port forward or a public tunnel.

## Authentication

- **Proxy:** a request is accepted with the `proxyToken` or the token of an
  enabled API user. Tokens are read from `Authorization: Bearer` or `x-api-key`.
  API user tokens are stored as SHA-256 hashes; the plaintext is shown once.
- **Admin:** an admin token (file or environment variable), a web session
  (`POST /api/auth/login`), or a device API token. Tokens are read only from the
  `Authorization` header. A token in the URL is not accepted.
  - Web login: after 5 failed attempts within 15 minutes, the client address
    is locked for 15 minutes (per IP only: locking a username globally would
    let anyone on the LAN keep the owner out). Passwords are hashed with
    Argon2id. A generated first-run password, or a password still set to the old
    default, must be changed at the next login.
  - Sessions expire after 24 hours, or after 2 hours without use.
  - Live updates (SSE) use a one-time ticket that expires after 60 seconds.
- **Device API tokens** (phone app) can read the API and make changes, except
  for the list below. A token can be created **read-only**: then every change
  answers 403. Tokens expire after 90 days without use. They can be listed and
  revoked from the web UI or `/api/tokens`. Treat them like a password.

### What phone (device) tokens cannot do

Device tokens expire after 90 days without use. They cannot:

- change anything when they were created read-only (`POST`/`PUT`/`PATCH`/`DELETE`,
  except the one-time SSE ticket), also not create another token;
- read raw provider keys (`/api/state?showKeys=1`, `/api/export/config?keys=1`
  need a web login whose admin password was entered in the last 10 minutes,
  or the operator token);
- import a config or change the address opencode uses (`settings.opencode.publicURL`);
- make, check or restore a backup, or change the nightly backup;
- do anything that reaches a PC: adding, confirming and removing PCs,
  installing GoProxy's key, the setup actions, the web UI password and the
  terminal;
- approve, deny or revoke opencode sign-ins, open the daemon log, or receive the
  sign-in codes in the event stream.

### opencode sign-in

- **Approval needs a web login.** A pending opencode sign-in is approved or denied
  only from the web UI with a web session or the operator admin token. A device
  (phone) token gets 403 on the sign-in admin routes. Someone who can reach the
  proxy listener can start a sign-in, but cannot approve it.
- **Start limits.** A sign-in start is refused after 10 starts per minute from one
  client address, and when 50 codes are pending. Codes are valid for 10 minutes.
- **Tokens are stored hashed.** The access and refresh tokens that opencode gets
  are random values. GoProxy stores only their SHA-256 hex digests, on the API user
  (`consoleTokens` in `config.json`). The plaintext is returned once, to opencode.
  The same applies to the user's main token.
- **Revoke.** `POST /api/users/{id}/console-revoke` clears all of the user's
  sign-in tokens at once. Their access tokens return 401 and their refresh returns
  `invalid_grant`. Revoke a PC's user when a machine is lost or no longer used.
- **Scope.** `/console/*` and `/zen/go/v1/usage` are handled by GoProxy and never
  forwarded upstream. opencode's own OpenCode Go provider is denied by the policy
  that GoProxy sends, so the sign-in token does not go to opencode.ai.
- **LAN exposure.** The proxy listener serves `/console/*` on the LAN only once
  auth is configured (see "Network exposure" above).

## Secrets

- Secrets reach the daemon through files with mode 0600 (`--admin-token-file`,
  `--password-file`, `--open-design-*-key-file`), through systemd
  `LoadCredential` (`$CREDENTIALS_DIRECTORY`), or through environment variables
  (`GOPROXY_ADMIN_TOKEN`, `GOPROXY_PASSWORD`, `OD_API_TOKEN`, `OD_CONTROL_TOKEN`).
  Secret-bearing flags are deprecated because `/proc/<pid>/cmdline` exposes them.
  Group- or world-readable secret files are refused (`core/cmd/goproxyd/secrets.go`).
- **Config at rest:** with a password, `config.json` uses an envelope
  (Argon2id key derivation, AES-256-GCM, authenticated header data). Without a
  password it is plaintext (development mode) and the daemon warns about it.
  "Encrypt config" keeps the password in `<data-dir>/config-password` (0600),
  so it protects copies of `config.json`, not the data directory as a whole.
  The daemon sets the data directory to mode 0700 at start. It warns about files
  in that directory that other users can read, and it does not change those files.
- **Backups:** a backup file holds every key, the login and GoProxy's SSH key. It
  is encrypted with a key from your passphrase, the same way as `config.json`, in
  chunks that cannot be changed, moved or cut off unnoticed. Making and restoring
  one needs a web login whose admin password was entered in the last 10 minutes
  (or the operator token). The names in a file are checked against a fixed list
  and never used as a path. The passphrase of the nightly backup is in
  `<data-dir>/backup-passphrase` (0600): it protects the copies elsewhere, not the
  data directory. A restore keeps the replaced files, keys too, in
  `before-restore-<date>` until you delete them.
- Provider keys are never returned in full by the API. Masked forms such as
  `sk-…abcd` are shown unless `showKeys=1` is requested from a web session whose
  admin password was entered in the last 10 minutes (or the operator token).
  Device tokens get 403.
- Keys, tokens, passwords, prompts and responses are not written to logs.
- Do not commit keys. Do not paste them into issues, chat or shell history.
  Use placeholders in docs.

## Remote PCs (SSH)

- **GoProxy's SSH key.** GoProxy creates one ed25519 key on first use. The
  private key is stored in `config.json` under `sshIdentity`, the same place and
  the same protection as account keys: encrypted when GoProxy has a config
  password, plaintext only in development mode. Its public line goes into the
  `authorized_keys` of each PC that GoProxy manages. Keep the data directory at
  mode 0700.
- **Host-key pinning.** A PC's host key is shown as a SHA256 fingerprint and must
  be confirmed by a person before GoProxy runs anything on it. GoProxy then
  refuses any other key for that PC. A changed key fails every action until the
  new fingerprint is confirmed again.
- **Password used once.** When GoProxy installs its key with a password, the
  password is used for that single login, is not stored, logged or returned, and
  is cleared from the request as soon as it is read. The fallback is to copy the
  public line onto the PC by hand.
- **Local network only.** Addresses must be loopback, private or link-local.
  A hostname that resolves to any other address is refused, and nothing is dialled.
  Remote scripts run with `sh -s` and never contain user input in the command line.
- **Device tokens only read here.** A phone (device) token can list PCs and
  read their status and activity. Adding, confirming, installing a key, checking,
  renaming and removing a PC need a web login.
- **Terminal access.** A PC's terminal is a full login shell, so it is the
  most sensitive action here. Only the operator admin token or a web login can
  open one. A web login must have entered the admin password in the last 10
  minutes, or send it again; a wrong password counts toward the login lockout.
  Phone (device) tokens get 403.
- **Terminal tickets.** A ticket is random, single use, valid for 60 seconds and
  bound to one PC and one size. It is the only credential on the websocket, since
  browsers cannot set headers there. The websocket upgrade accepts only the
  admin page's own origin.
- **No keystroke logging.** Keystrokes, command text and terminal output are not
  logged or written to disk. The activity log records only that a terminal was
  opened, opened again or closed, with the session length.
- **Kept terminals.** GoProxy keeps a shell without a browser for 24 hours, with its
  last output (up to 256 KB) in memory. Going back to it needs the same ticket and
  password re-check as a new one, and any login that may open terminals can do it.
  Logging out the login that used it last ends it, and so does a new admin password.
  A login that only expires (2 hours without use) does not end it.
- **Terminal limits.** At most 8 terminals at once, kept ones included; a window
  closes after 30 minutes with no traffic in either direction.
- **Apps on a PC.** An app of the PC's localhost is served on a GoProxy port of its
  own (admin bind address), behind the Host and Origin guard, to browsers with a
  cookie for that one app (`gp_app_<id>`, HttpOnly, SameSite=Lax, 12 hours at most),
  given once per one-time ticket from `POST /api/machines/{id}/apps/{app}/open` (web
  login, admin password re-check). It ends with that login. GoProxy connects only to
  the ports in the PC's list, at the PC's localhost. The app's pages run their own
  scripts, so they get neither the admin UI's origin nor GoProxy's cookies: names
  with `gp_` go neither to an app nor from it. HttpOnly cookies are kept apart per
  app; other cookies are shared between the apps, because browsers ignore ports.
  Requests from another origin and service workers are refused, and
  Clear-Site-Data, Strict-Transport-Security and Alt-Svc are dropped. Over plain
  http the traffic between your browser and GoProxy is not encrypted, as with the
  admin UI.
- **PC actions need a web login.** Install, update, connect, disconnect, the web
  UI settings, the job log and the web UI password are web login only. Phone
  (device) tokens get 403. Actions run only the fixed scripts GoProxy has, over
  `sh -s`.
- **Web UI password.** opencode's web UI on a PC is protected by a password that
  GoProxy generates or you set. The password travels only as the content of
  `service.json` (written through a quoted heredoc, mode 600), never on a command
  line. It is stored in `config.json` next to the account keys, so it is
  encrypted when a config password is set and plaintext only in development mode.
  It is never returned by the PC list or by a single PC's read, never logged, and
  never appears in job output. The only route that returns it is
  `POST /api/machines/{id}/webui/password`, after the admin password re-check.
- **Web UI on the local network.** Turning it on lets anyone on the LAN who has
  the password run commands on that PC as the user that runs opencode. Keep it off
  unless needed, and rotate the password when it is no longer needed.
- **New GoProxy release.** While the web UI is open, GoProxy asks
  `api.github.com` at most once a day for its newest release. The request carries
  nothing about you. It never installs anything.
- **Other GoProxys.** The ones you enter in Settings → Versions are asked for
  their public `/healthz`: no key, no redirect, addresses of the local network
  only.
- **Newest versions.** With Remote PCs, GoProxy asks `opencode.ai` and
  `registry.npmjs.org` once a day for the newest version of opencode and DSH. The
  request carries no name, address, key or version of yours. It installs nothing
  by itself.
- **DeepSeek Harness (DSH) on a PC.** Set up DSH installs Node and DSH under
  `~/.local/share/goproxy/dsh` without sudo, after checking Node against
  nodejs.org's checksums. DSH gets its own GoProxy user; the key is written only
  as file content (`~/.dsh/.env`, mode 600) through the SSH session's script,
  never on a command line, and GoProxy keeps only its hash. The status check
  prints only that hash. DSH's web UI listens on 127.0.0.1 (or, when you turn it
  on, on the PC's local-network address) and is protected by DSH's own token: anyone with the login link
  can run commands on the PC as that user. GoProxy reads the link from the PC
  only when asked (`POST /api/machines/{id}/dsh/login` or `/dsh/open`, web
  login and the admin password re-check), never stores or logs it. Disconnect
  revokes the key.
- **DSH through GoProxy.** `/pc/{id}/dsh/` is served on a listener of that PC's
  own (admin bind address, one port per PC from `settings.dshGatewayPort` on,
  default admin port + 1), never on the admin listener: a PC's DSH pages run its
  own scripts, and on the admin UI's origin they could read the web login from
  localStorage. On a shared port one PC's page could also drive another PC's
  DSH. A PC's listener serves nothing else. It forwards to the PC's DSH web
  UI over GoProxy's SSH connection and needs GoProxy's own cookie (`gp_dsh`,
  HttpOnly, SameSite=Strict, path `/pc/{id}/dsh/`, 12 hours at most), given
  once per one-time ticket from `/dsh/open`; it ends with the web login that
  asked for it (logout, password change, idle timeout; using DSH does not keep
  the login going), and a ticket made with the operator token lasts its 12
  hours. Requests from another origin are refused before DSH's own Origin
  check is answered. GoProxy signs in to DSH with the token it reads on the PC
  and keeps DSH's cookies: the browser gets neither, and DSH gets no browser
  cookie or Authorization header. Service-Worker-Allowed and Clear-Site-Data
  from the PC are dropped. The Host and Origin guard covers the gateway too.
- **DSH's quota plugin.** Set up DSH writes GoProxy's plugin to
  `~/.local/share/goproxy/dsh/plugin` and loads it with an `insert` row; it runs
  in DSH's page and only reads `goproxy/quota.json` from the DSH gateway (pool
  percentages, reset times, account names, states and bench times; no key, no
  provider reading). GoProxy answers that path itself, behind the gateway
  cookie; it never reaches the PC.
- **DSH's MCP key.** With PCs ticked, Set up DSH makes an MCP key for dsh on
  that PC, under the same rules as Setup OpenCode's. It is written only to
  `~/.dsh/.env` (mode 600); DSH's settings refer to it by name.
- **Connect edits the PC's opencode files.** It approves only the sign-in code
  its own command printed, removes only the `goproxy` provider block from its
  config files after a backup, and never edits a file that has comments.
- To revoke GoProxy's access to a PC, remove its line from `authorized_keys`
  (or use **Remove** with the key option in the web UI).
- **When a login ends:** logging out, or changing the admin password, closes
  that login's terminals, DSH and app pages, and cancels its unused tickets.
- **Unresponsive or hostile PCs:** a command or terminal ends when its time
  limit passes even if the PC never answers, and a PC's command output is cut
  at 4 MiB (8 KiB per line).

## AI access to Remote PCs (MCP keys)

The MCP server (`POST /mcp`, off by default) lets an AI client act on Remote PCs.
An MCP key is a credential like a password for each PC it lists:

- `run_command` runs any shell command as that PC's user (no sudo password). Anyone
  with the key can read and change that user's files while the key is active.
- `start_job` runs such a command without a time limit. It goes on when the connection
  or GoProxy ends, until it is done, stopped, or the key loses its access.
- `read_file` and `write_file` read and write one text file as that user. They add no
  new right: a key can do the same with `run_command`. There is no list of forbidden
  paths, because it would only look like a protection.
- `get_ssh_access` adds a line to that user's `authorized_keys` for a public key the
  client sends. The line is `restrict,pty` with an `expiry-time`, so sshd refuses it
  after that time even when GoProxy is off. A session that is still open then is
  ended on the PC. It lasts 1 to 480 minutes.
- A key sees only its own PCs. A PC it may not use looks the same as an unknown PC.
- With the job tools a key sees and stops only the jobs it started; the job's folder
  has the id of its key, never the key. This keeps agents apart, it is no wall between
  them: two keys for the same PC act as the same user, so each can read the other's
  files and end its programs with `run_command`.
- A key for **All PCs** (`allMachines`) has no list: it reaches every Remote PC there
  is, and a PC you add later as soon as its host key is confirmed, with nothing more
  to approve. Adding a PC to GoProxy therefore gives every such key access to it.
  Use a list when an agent should not reach every PC you will ever add.

Controls: keys are random 32-byte secrets, stored as SHA-256 and shown once. Creating
a key, adding a PC to it, turning on All PCs and switching the server on need a web
login with the password entered in the last 10 minutes. Going back from All PCs to a
list ends the key's commands, jobs and SSH logins on every PC the list leaves out. Device (phone) tokens cannot manage keys or
the switch, and an MCP key does not work on `/api/*` or `/v1/*`. Keys are never
exported, and an import neither adds nor changes them.

Keys made by Setup OpenCode ("AI access to Remote PCs" on a PC): the PC's own key is
stored on that PC, in `goproxy-mcp.key` next to opencode's config (mode 600), which
opencode reads with `{file:…}`. It is never put in a config file, on a command line
or in a job line. So anyone who can read that user's files on the PC can use the key
for the PCs it lists (with All PCs: every PC, also ones added later; the same holds
for DSH's key in `~/.dsh/.env`): tick only the PCs that PC's agent needs. Running Setup again
replaces the key; unticking all PCs deletes it and removes the file. Making it needs
the same recent password entry as "New key".

Logs: each command, job, file and grant is in the PC's activity list with the key's
name (in memory only; device tokens do not see commands and paths). Every tool call,
refused ones too, is also saved in `mcp-history.log` in the data folder (mode 0600, at
most 2 MB and 90 days) and shown in Settings and by `GET /api/mcp/history` (web login
only). Both have the first 300 characters of the command or path. The secrets GoProxy
recognizes are taken out first, but a password of another form in a command stays
readable there: tell your agents to keep secrets in files on the PC. Output and the
contents of files are never in the activity list, the history or the daemon log, and
the daemon log has no commands or paths.

On the PC, a job's command and output stay in `~/.local/share/goproxy/jobs` (mode 700)
for 7 days. GoProxy sends nothing but job ids of its own form into a shell there, puts
every path and folder in quotes, and before it stops a job it checks that the saved
process number still belongs to that job.

What taking access away cannot undo: while it had access, the client could change
anything that user can change, also its `~/.ssh/authorized_keys`, and so leave
itself a lasting way in. If you stop trusting a client, look at that file on each PC
its key listed. An SSH session that is already open is not cut at once either; it ends when its
time is up.
Do not add the computer GoProxy itself runs on as a PC for an MCP key: its user can
read GoProxy's config, with every account key and GoProxy's SSH key.

Limits: a stream keeps its first and last 32 KiB of output, and a command that prints
more than 4 MB is stopped; at most 4 commands run at a time; a command
and everything it started is ended at its timeout (max 600 s), when the key is
deleted, or when the server is switched off. A PC runs at most 4 jobs, and a job
keeps at most 10 MB of output there; its jobs end with the key's access, too. A PC that is
unreachable at that moment is tried again for 8 hours while GoProxy runs. At most
10 temporary logins per PC.
Do not give a key to a model or tool you do not trust with the PC.

## Captured prompts, redaction and retention

- Request bodies (prompts) are **not** stored by default. Enable
  `settings.captureBodies` to store them in `request_bodies.log`.
- Captured bodies, inspected responses and stored error texts are always
  redacted; it cannot be turned off (`redactEnabled` is ignored). Redaction covers
  JSON and header forms of `x-api-key` and `authorization`, `Bearer` and `Basic`
  credentials, and common key prefixes (`sk-…`, `sk-ant-…`, `sk-proj-…`,
  `sk-amr-…`, `vela_ctrl_…`), e-mail addresses and IPv4 addresses. Custom patterns
  are set in the config file
  (`redactPatterns`, `redactReplacement`); the web UI does not edit them.
- Bodies are kept for `settings.bodiesRetentionHours` (default 24, maximum
  720). Old records are pruned on a schedule, not only when a new record arrives.
- Turning `captureBodies` off empties the bodies log.
- The request log keeps metadata only (model, account, status, latency, token
  counts).
- Export endpoints (`/api/export/*`) require admin authentication.

## Other controls

- **Upstream transports** have dial, TLS and idle timeouts. VPN egress fails
  closed: an account whose tunnel is down is skipped instead of going out
  directly. See `docs/adr/0002-vpn-docker-vs-netns.md`.
- **Admin-supplied OpenVPN configs** are checked. Directives that run commands or
  load code (`up`, `script-security`, `plugin`, and similar) are rejected, and
  the VPN auth files are written with mode 0600.

## Known limitations

- Git history contains credentials that were committed before this cleanup.
  The current tree does not contain them, but history still does. Rotating those
  credentials and rewriting history are operator steps (see
  `docs/runbook.md`, "Open items").
- The web UI is a single-user admin console. There are no per-user admin roles.
- Plaintext development mode stores keys in the clear. Use a password file on any
  machine that is not single-user.

## Reporting a vulnerability

Please do not open a public issue or post keys, tokens or prompts anywhere.
Send a report privately to the repository owner, with:

- the version or commit (`git rev-parse HEAD`);
- the steps to reproduce, using fake keys (for example `sk-test-…`);
- the expected and the actual behaviour.

You will get an acknowledgement, and a fix or a mitigation will follow in the
next release notes (`CHANGELOG.md`). Please give time for a fix before you
disclose publicly.
