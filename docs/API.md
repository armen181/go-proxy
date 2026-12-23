# GoProxy phone API

The admin API that the web UI uses is also available to a phone app. It is the
same REST API and SSE stream, so anything the web UI can do, the phone app can do.

Full machine-readable description: `GET /api/openapi.json` (OpenAPI 3.0, no auth).

## Base URL

```
http://<PC-IP>:4881
```

The admin port listens on loopback (`127.0.0.1`) by default. To reach it from a
phone on the same network, set the `adminBind` setting to `0.0.0.0` (via
`PUT /api/settings`, or in the config) and restart the core, then use the PC's LAN IP.
Make sure the PC firewall allows port 4881 from your LAN only.

## 1. Create a token

1. Open the web UI on the PC: **Settings → API tokens (phone app) → Create token**.
2. Enter a device name (for example "My phone") and copy the token.
3. The token is shown **once**. It is stored only as a hash, so it cannot be
   displayed again; create a new one if you lose it.

## 2. Authenticate

Send the token on every request:

```
Authorization: Bearer gpx_...
```

A missing or wrong token returns `401`. Revoke a token in Settings → API tokens
(the list shows the name, when it was created, when it was last used and its prefix).

> A device token can read every screen, open the live event stream and make
> changes: accounts, routing, settings, users, sessions, pause. It expires after
> 90 days without use. A token created with `"readOnly": true` cannot change
> anything: every `POST`/`PUT`/`PATCH`/`DELETE` except the one-time SSE ticket
> answers 403 `{"error":"this device token is read-only; web login required"}`.
> Keep the token secret, do not put it in screenshots or shared logs, and revoke
> the token of a lost or retired phone right away.
>
> Raw provider keys are never available to a device token. `GET
> /api/state?showKeys=1` and `GET /api/export/config?keys=1` need a web login
> whose admin password was entered in the last 10 minutes (or the operator
> token); otherwise they answer 401 `{"error":"password required"}`. A web
> session can refresh that check with `POST /api/auth/verify-password
> {"password":"..."}`. A device token gets 403 `"web login required"`.
>
> A few things always need a web login and answer a device token with 403
> `"web login required"`: importing a config, backups (`/api/backup*`),
> everything that changes or opens a remote PC, opencode sign-in approvals and
> the daemon log. See `SECURITY.md`.

Set `BASE=http://192.168.1.20:4881`, `TOKEN=gpx_...` (device token)
in the examples below; `WEB_TOKEN` is a web session (or the operator token),
for the few calls that need one.

## 3. Main screens (curl examples)

### State (dashboard, accounts, quotas)

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/state"
```

Each account carries a normalized `windows[]` array ready to render (no
client-side derivation): `name` (`rolling`/`weekly`/`monthly`), `label`
(`5-hour`/`Weekly`/`Monthly`), `unit` (`usd`/`credits`/`percent`), `percent`,
`used`, `limit`, `resetsAt`, `known`, `status`. Open-Design windows also carry
`goproxyCredits` and `goproxyListUsd`: the plan credits and the list price of
the requests GoProxy itself sent in the window (`used` is Open-Design's own
figure). `GET /api/routing` and
`/api/state` also include `routing.next`: the account expected to serve the
next request for a model without an exception (`accountId`, `accountName`, `provider`, `groupId`,
`bestEffort`) or a `note` when it depends on the model or routing is paused.

### Models

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/models?days=30"
# always show a model first (pinned: false = no longer)
curl -s -X PUT -H "Authorization: Bearer $TOKEN" -d '{"model":"glm-5.2","pinned":true}' "$BASE/api/models/pin"
```

`families[]` comes ready to show: the most used family first, in it the pinned and
the most used models. Show the models with `popular: true`, and the rest under "Show
all models". A model has `id` (what a client writes), `name`, `requests` and
`lastUsed` of the last `days` days, `context`, `maxOutput`, `vision`, and `next` with
`because`: the account the router would choose now (`unavailable` when there is none).
`offers[]` has one entry per provider that has the model: `id`, `build` (`1214` = the
build of December 14), limits, `price` (USD per 1M tokens, the one requests are billed
at, with peak and long-context prices), `cheapest`, and what the plan allows:
`monthlyUsd` (Command Code), `plans` (OpenCode Go) or `planShare` (Open-Design).
`usable: false` comes with the reason in `why`. A field that a provider does not
publish is left out. Embedding and decision models are not listed: they cannot answer
a conversation.

`/api/state` still has the older lists (`models`, `commandCatalog`,
`openDesignModels`, `modelCatalog`, `prices`).

### Routing preview

```bash
# which account would serve a model right now (read-only)
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/routing/preview?model=deepseek-v4-flash"
```

The reply has `candidates` (ordered account ids), `next` (the pick for a new
session with provider/group/bestEffort) and `because` (the reason: "its quota
resets first, in 2 h"), or the `error` a client would get, plus `paused` and
`threshold`. `accounts` has every account with its `place` (from 1; 0 = not asked
for this model), its `state` (`next`, `ready`, `over`, `unread`, `waiting`, `off`,
`bad_key`, `no_model`, `not_used`), the reason in words (`because`) and, for a
waiting account, `until`. The sentences come from the router itself: show them as
they are.

`PUT /api/routing` replaces the exceptions (`rules`) and the account to use first
(`preferred`; left out = none). A rule is `{model, chain, useOthers}`: with
`useOthers` the other accounts help out when the chain cannot serve, without it
requests stop. A rule sent back without the field keeps the saved value.
`settings.exactAccountOrder` makes the account order count as it is.

A request that no account can serve gets 429 with `Retry-After` when an account
comes back by itself, and 503 (`NoAccountAvailable`) with the reasons when one does
not: all accounts are turned off, their keys are refused, or your settings keep them
away from the model.

### Versions

`GET /api/about` (device token: read) answers `{"version", "newest"?,
"newestUrl"?, "others"}`: this GoProxy's version, a newer release when there is
one, and the GoProxys in `settings.otherGoProxies`
(`{name, address, online, version?, uptime?, accounts?, error?}`). GitHub is
asked at most once a day.

### Statistics

```bash
# totals for the last 30 minutes
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/stats?minutes=30"
# last 24 hours, one user
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/stats?hours=24&userId=u1"
```

### Sessions and the pause toggle

```bash
# list sessions
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/sessions"
# pause a session during peak hours (a change: web login or operator token)
curl -s -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"pausePeak": true}' "$BASE/api/sessions/<session-id>"
# resume it for the current peak window
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/api/sessions/<session-id>/resume"
```

`GET /api/sessions/{id}/timeline` lists the requests of a session, oldest first
(context, cache %, first token, pauses), and its totals: `contextEnd` (the
context of the last step), `totalPausedMs`, `avgFirstTokenMs` and
`estimatedCompactionSavingMs` (the first-token time spent on input above
`compactAtTokens`). First-token times leave out the time on hold. A row with
another `sessionId` belongs to a subagent and is not in the totals.

### Request log

```bash
# the last 50 requests, newest first
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/requests?n=50"
# failed requests of one account before a time
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/requests?failed=1&account=Work&before=2026-12-23T10:00:00Z"
```

Filters: `failed=1`, `model`, `account`, `user`, `session` and `before` (RFC 3339
or Unix seconds). `account` and `user` take an id or a name; a name in full wins
over names that only contain the text. `model` and `session` match a part of the
id, `session` also a part of the session's name. Case does not matter.

### Failed requests

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/stats/failed?hours=24&limit=100"
```

### Provider limits (5-hour and 7-day windows)

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/stats/providers"
# requests counted in one account's window
curl -s -H "Authorization: Bearer $TOKEN" \
  "$BASE/api/stats/providers/requests?account=<account-id>&from=2026-12-16T00:00:00Z&to=2026-12-16T05:00:00Z"
```

### Clear errors

Failures until now stop counting: in the totals, the failed list, the series
and the health line. Nothing is deleted. `GET /api/stats/failed?cleared=1`
lists the cleared ones too (`"cleared": true`), and its `clearedCount` says how
many there are in the window.

```bash
# clear: the reply gives the new mark and the one before it
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/api/actions/clear-errors"
# undo: send the previous mark back ("" = no mark)
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"until": ""}' "$BASE/api/actions/clear-errors"
```

### Routing pause

```bash
# pause routing
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/api/actions/pause"
# resume routing
curl -s -X POST -H "Authorization: Bearer $TOKEN" "$BASE/api/actions/resume"
```

### Global VPN exit country

```bash
# the countries NordVPN has servers in: {"countries": [{"code": "DE", "name": "Germany", "servers": 281}, ...]}
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/vpn/countries"
# exits in Germany ("" = NordVPN's recommended servers); a save without
# "country" keeps the saved one. Running VPNs reconnect through the new country.
curl -s -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"globalVpn": {"enabled": true, "authUser": "<service user>", "country": "DE"}}' "$BASE/api/settings"
```

`GET /api/state` shows the saved code in `settings.globalVpn.country`, and each
tunnel in `vpn` shows its `country`. With a country chosen, every exit is in it:
when NordVPN has no server there, the VPN shows an error instead of using
another country.

### Phone notifications

GoProxy sends its alerts to ntfy, Gotify or a webhook; an app can read the same
alerts from `GET /api/events/history` (newest first, at most 50, since the start:
`{"events": [{type, title, message, severity, time, accountId?, machineId?, sessionId?}]}`,
`?limit=` for fewer) and from the `notification` event.

`settings.push` in `GET /api/settings` and `GET /api/state` never has the secret
values. `ntfyUrl` and `webhookUrl` are always empty; `hasNtfyUrl`, `hasWebhookUrl`
and `hasGotifyToken` say what is set, and `ntfyHost` and `webhookHost` name the
server (at most the last two parts of its name). `gotifyUrl` is shown without a login.

`PUT /api/settings` merges `push` key by key. A key left out or sent blank keeps
its value; `null` clears it:

```bash
curl -s -X PUT -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"push": {"ntfyUrl": "https://ntfy.sh/<topic>", "webhookUrl": null, "waitMinutes": 15}, "machineAlertMinutes": 10}' \
  "$BASE/api/settings"
```

`waitMinutes` is how long a request may be held before the alert (0 = 10, negative
= off), `skipJobs` keeps finished Remote PC jobs out of the pushes, and
`machineAlertMinutes` is how long a Remote PC may be offline before the alert
(default 5, negative = off).

### Device tokens

A device token expires after 90 days without use (then it answers 401 like a
revoked one). `readOnly` is optional; without it the token can make changes.
The list and the create answer carry `readOnly`.

```bash
# create (the token is returned only in this response)
curl -s -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name": "My phone", "readOnly": false}' "$BASE/api/tokens"
# list (no secrets)
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/tokens"
# revoke
curl -s -X DELETE -H "Authorization: Bearer $TOKEN" "$BASE/api/tokens/<token-id>"
```

### Remote PCs

Remote PCs (see `docs/runbook.md`, section 4a) are managed over SSH. A device
token can **read** them; every write needs a web login. A write sent with a
device token gets 403 `{"error":"web login required"}`.

| Route | Method | Device token | Purpose |
|---|---|---|---|
| `/api/machines` | GET | read | list PCs and GoProxy's public key; `newest` (`{opencode, dsh}`) are the newest published versions, empty while not known |
| `/api/machines` | POST | 403 | add a PC: `{"name", "host", "port", "user"}`; stored unconfirmed |
| `/api/machines/ssh-key` | GET | read | GoProxy's `authorized_keys` line and a shell command to install it by hand |
| `/api/machines/{id}` | GET | read | one PC and its activity log, newest first. `work` (`{opencode?, dsh?}`, each `{open, since?, ended?}`) says what a restart would interrupt now; `job` and `waitingJob` (`{id, action, started}`) which action runs, and which one waits for the PC to be idle; `opencodeUpdate` and `dshUpdate` a newer version than the PC has |
| `/api/machines/{id}` | PATCH | 403 | rename: `{"name"}` |
| `/api/machines/{id}?removeKey=1` | DELETE | 403 | forget the PC; `removeKey=1` first removes GoProxy's line from its `authorized_keys` |
| `/api/machines/{id}/hostkey` | POST | 403 | pin the host key after the user compared it: `{"fingerprint"}` (also used to re-confirm a changed key) |
| `/api/machines/{id}/install-key` | POST | 403 | log in once with `{"password"}`, install GoProxy's key, check key login |
| `/api/machines/{id}/check` | POST | 403 | run the status check now and return the result. GoProxy checks every confirmed PC itself every `settings.machineCheckSec` seconds, so an app only needs this for "Check now". Body `{"auto": true}` marks a check nobody asked for: the status is stored, but no "Checked" entry is added to the PC's activity list |
| `/api/machines/{id}/terminal-ticket` | POST | 403 | get a one-time terminal ticket: `{"password"?, "cols"?, "rows"?, "keep"?, "terminal"?}`. With `keep: true` GoProxy keeps the shell when the websocket goes away (24 hours); `terminal` is the id of a kept one to go on with (`terminals` in the PC JSON). The password is needed when the web login's last password entry is over 10 minutes old |
| `/api/machines/{id}/terminal?ticket=…` | GET (websocket) | ticket only | the PC's login shell; the ticket is the only credential. Binary frames are terminal bytes. Text frames from the client: `{"type":"resize","cols","rows"}`, `{"type":"end"}` (ends a kept shell). A kept shell first sends `{"type":"terminal","id","replay"}`; with `replay: true` the next binary frame is its last output, and the client must not send its terminal's answers to that frame. Close codes: 1000 ended, 4001 30 minutes idle, 4002 too many terminals, 4003 host key changed, 4004 no SSH, 4005 opened somewhere else, 4006 that terminal has ended. After 4001, 4005 or a lost connection a kept shell goes on |
| `/api/machines/{id}/terminals/{terminal}` | DELETE | 403 | end a kept terminal and what runs in it (204; 404 when it has ended). The PC JSON lists them: `terminals: [{id, started, left?, open}]` |
| `/api/machines/{id}/apps` | GET | 403 | web apps on the PC's localhost: `{"apps": [{id, name, port, gatewayPort?}], "found": [{port, process?}], "findError"?}`. `found` are other programs that listen there now (one SSH command per call). The PC JSON has `apps` too |
| `/api/machines/{id}/apps` | POST | 403 | `{"port", "name"?}`: add an app; answers it. 400 `{"error"}` when the port is in the list already or the PC has 20 apps |
| `/api/machines/{id}/apps/{app}` | DELETE | 403 | take the app off the list and close its pages (204). The app itself goes on |
| `/api/machines/{id}/apps/{app}/open` | POST | 403 | `{"password"?}`: a one-time link `{"url": "http://<host>:<gatewayPort>/?gp_ticket=…", "expiresIn": 60}` that opens the app through GoProxy; the same recent-password re-check as the terminal. The cookie it gives ends with the web login |
| `/api/machines/{id}/models` | GET | read | every model GoProxy offers, which ones are on for this PC, and its default |
| `/api/machines/{id}/models` | PUT | 403 | `{models, default}`: choose them; answers 202 `{"jobId"}` for the job that restarts opencode on the PC and checks that the choice is live |
| `/api/machines/{id}/header-timeout` | PUT | 403 | `{headerTimeoutSec}`: how long opencode on this PC waits for the first answer (0 or null = the general value, else 60 to 3600 s); answers 202 `{"jobId"}` for the job that restarts opencode there and checks that the running opencode has the value. An offline PC or one without opencode keeps the value, which applies at its next start. The PC detail has `headerTimeoutSec` (its own value) and `headerTimeoutEffectiveSec` |
| `/api/machines/{id}/actions/setup` | POST | 403 | `{password, port, defaultModel, mcpMachines?, mcpAllMachines?, adminPassword?}`: install or update opencode, connect it, set its default model and turn on its web UI with that password, as one job. Empty password keeps the current one. `mcpMachines` also gives opencode on the PC AI access to those Remote PCs (MCP server `goproxy-pcs`, its own key "opencode on <PC>", replaced on each run); it needs the MCP server on and the password re-check (`adminPassword`). `[]` takes the access away; leaving it out changes nothing. `mcpAllMachines: true` instead of `mcpMachines` makes that key one for all PCs, PCs added later included (both = 400); the PC then shows `mcpAllMachines: true` |
| `/api/machines/{id}/actions/{install\|update\|connect\|disconnect\|update-all}` | POST | 403 | start an opencode action (`update-all`: opencode and DeepSeek Harness) as a job; `{"whenIdle": true}` lets it wait while it would interrupt open requests on the PC; answers 202 `{"jobId"}`, or 409 when another action is running on that PC |
| `/api/machines/{id}/webui` | POST | 403 | start a job that turns the PC's opencode web UI on the local network on or off: `{"lan", "port"?, "rotatePassword"?}`; answers 202 `{"jobId"}` |
| `/api/machines/{id}/jobs/{jobId}` | GET | 403 | one job: `{"job"}` with `done`, `ok`, `error` and the last 100 output lines (secret-looking lines removed) |
| `/api/machines/{id}/jobs/{jobId}` | POST | 403 | for a job with `waiting: true`: `{"do": "now"}` runs it at once, `{"do": "cancel"}` ends it without a change; 409 when it does not wait any more |
| `/api/machines/update-all` | POST | 403 | `{whenIdle?}`: update opencode and DeepSeek Harness on every confirmed PC that is online; answers 202 `{"machines": [{id, name, jobId} or {id, name, skipped}]}` |
| `/api/machines/{id}/webui/password` | POST | 403 | read the web UI password GoProxy set on the PC: `{"password"?}`; the same recent-password re-check as the terminal; answers `{"password"}` |
| `/api/machines/{id}/actions/dsh-setup` | POST | 403 | DeepSeek Harness: `{port?, localOnly?, defaultModel?, mcpMachines?, mcpAllMachines?, adminPassword?}` (a missing `port` or `localOnly` keeps the PC's current setting; `mcpMachines` gives DSH its own MCP key for those PCs, `[]` takes it away, `mcpAllMachines: true` makes it a key for all PCs, as for `setup`; the PC shows `dshMCPMachines` / `dshMCPAllMachines`); install it when missing (its own Node, about 1.1 GB), connect it to GoProxy with its own key, set its default model and run its web UI (port 3080; `localOnly` true = 127.0.0.1 only, which a PC added now starts with; false = the PC's local-network address over plain HTTP), as one job; answers 202 `{"jobId"}` |
| `/api/machines/{id}/actions/{dsh-update\|dsh-restart\|dsh-rollback\|dsh-linger\|dsh-refresh\|dsh-disconnect}` | POST | 403 | DeepSeek Harness: update it (and its Node) and restart the web UI; restart the web UI with `{port?, localOnly?}`; or stop the web UI and remove GoProxy's provider, default and key (the key is revoked). Answers 202 `{"jobId"}`. `dsh-rollback` changes to the other version kept on the PC (`status.dshPrevious`), `dsh-linger` keeps the web UI running after a logout (`status.dshStopsAtLogout`), `dsh-refresh` writes GoProxy's part again without a restart. All but `dsh-disconnect` take `whenIdle` |
| `/api/machines/{id}/dsh/open` | POST | 403 | `{"password"?}`: a one-time link `{"url": "http://<host>:<gateway port>/pc/{id}/dsh/?gp_ticket=…", "expiresIn": 60}` that opens the PC's DSH web UI through GoProxy, signed in; the same recent-password re-check as the terminal. The link is on the host you called, at this PC's own GoProxy port (`dshGatewayPort` in the PC JSON: given out at the first open, from `settings.dshGatewayPort` or admin port + 1 upwards, and kept); open it in a browser or WebView. GoProxy gives a cookie for `/pc/{id}/dsh/` and signs in to DSH itself; the cookie ends with the web login. 503 when the gateway is not running |
| `<gateway>/pc/{id}/dsh/goproxy/quota.json` | GET | gateway cookie | what GoProxy's DSH plugin shows: `{pool: {rolling, weekly, monthly: {percent, limited, resetsAt}}, accounts: [{name, provider, state, benchedUntil?, reason?}], dashboard, updated}`. Answered by GoProxy on the DSH gateway with the cookie from `/dsh/open`; never sent to the PC |
| `/api/machines/{id}/dsh` | GET | read | DeepSeek Harness status as last checked: `{installed, version, node, connected, service, listen, webOn, port, localOnly, overridden}`. `overridden`: DSH's own web settings (`~/.dsh/profiles/web/cordis.patch.yml`) define a provider named `goproxy`, which replaces GoProxy's, so DSH cannot use GoProxy |
| `/api/machines/{id}/dsh/login` | POST | 403 | `{"password"?}`: the login link of the PC's running DSH web UI, `{"url"}`, read from the PC now; the same recent-password re-check as the terminal. The link holds a token that changes at each start of the web UI; opening it signs the browser in for 30 days. Open it directly (address bar, Android WebView or the system browser): DSH's cookie is `SameSite=Strict`, so a tab that another web page opens needs one reload. 409 `{"error"}` when DSH is not installed or not running |

Notes on the PC actions:

- The action, web UI and job routes are web login only. The operator admin
  token also works; a device token gets 403.
- Actions on one PC run one at a time. A second start while one runs gets 409.
  Different PCs run in parallel.
- Job output is not in the SSE stream. Each new output line, and the end of the
  job, sends a `machine.job` event with `machineId`, `jobId` and `done`/`ok`
  (on the end only). Fetch the lines with the job route.
- The web UI password is sent in the JSON body of `webui/password` only, never in
  the URL. It is returned only by that route, after the re-check. It is never
  returned by `GET /api/machines` or `GET /api/machines/{id}`, and never appears in
  job lines.
- `POST /api/machines/{id}/webui` sends the password only as file content to the
  PC, never on a command line. Its answer contains no password.

Notes:

- The password in `install-key` is used for that request only. It is never
  stored, logged or echoed back. Send it in the JSON body, never in the URL.
- Addresses must be loopback, private (LAN) or link-local. Other addresses get
  400 and nothing is dialled. A hostname must resolve only to such addresses.
- A PC whose host key changed fails with a 400 error until its new key is
  confirmed with `hostkey`.
- Each change publishes a `machine.updated` SSE event with `machineId`.
- Remote PCs are Linux and macOS only for now.

```bash
# list (device token allowed)
curl -s -H "Authorization: Bearer $TOKEN" "$BASE/api/machines"
# add (web login; the response has the fingerprint step still to do)
curl -s -X POST -H "Authorization: Bearer $WEB_TOKEN" -H "Content-Type: application/json" \
  -d '{"name": "Office Mac", "host": "192.168.1.20", "port": 22, "user": "<user>"}' "$BASE/api/machines"
```

### MCP server for Remote PCs (AI clients)

Off by default. Switch it on with `PUT /api/mcp` (web login;
switching on needs the password). Keys are created with `POST /api/mcp/keys` and the
secret is shown once. A key lists its PCs (`machines`), or has `allMachines: true`:
then it may use every Remote PC there is at the time of a call, PCs added later
included. `POST /api/mcp/keys` and `PATCH /api/mcp/keys/{id}` take `allMachines`;
turning it on needs the password re-check, like adding a PC. `PATCH` with
`allMachines: false` (and `machines`, or no PC) ends the key's running calls, jobs and SSH
logins on every PC the new list leaves out. `GET /api/mcp` shows `allMachines` per key. The client talks to `POST /mcp` on the proxy listener with
`Authorization: Bearer <MCP key>`. Replace the placeholders; never paste a real key
into docs or tickets.

```bash
# state (web login)
curl -s -H 'Authorization: Bearer <web-session>' http://127.0.0.1:4881/api/mcp
# one tool call, with the key
curl -s -H 'Authorization: Bearer <mcp-key>' -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_pcs","arguments":{}}}' \
  http://127.0.0.1:4880/mcp
```

Tools: `list_pcs`, `run_command` (`pc`, `command`, `timeout_seconds`), `get_ssh_access`
(`pc`, `public_key`, `minutes`), `start_job` (`pc`, `command`, `folder`, `name`),
`job_status` and `stop_job` (`pc`, `job`), `job_output` (`pc`, `job`, `offset` or
`last_lines`), `list_jobs` (`pc`), `read_file` (`pc`, `path`, `offset`, `limit`),
`write_file` (`pc`, `path`, `content`, `append`, `create_folders`). `GET /api/mcp/history`
(web login; `pc`, `key`, `limit`) lists the calls. A missing or wrong key gets 401 with
`WWW-Authenticate: Bearer` whether the server is on or off. Notifications get 202.

### opencode sign-in and usage

opencode signs in to GoProxy with its device flow (see `docs/runbook.md`,
"Connect opencode to GoProxy"). The opencode-facing routes are on the proxy
listener and are never forwarded upstream:

| Route | Auth | Purpose |
|---|---|---|
| `POST /console/auth/device/code` | none; 10 starts per minute per IP, 50 pending in total | start a sign-in |
| `POST /console/auth/device/token` | device code, or refresh token | poll for the result, or refresh |
| `GET /console/api/user`, `GET /console/api/orgs` | Bearer | identity |
| `GET /console/api/v2/config`, `GET /console/api/policies/current-budgets` | Bearer | provider config and per-model budgets |
| `GET /zen/go/v1/usage` | Bearer | pool meters (5-hour, weekly, monthly) |

A bad Bearer on `/console/api/*` gets 401 `{"_tag":"Unauthorized"}`, which makes
opencode sign out. Other paths under `/console/` return 404.

The admin routes below are on the admin listener. **They are web login only:
a device (phone) token gets 403 `{"error":"web login required"}`**, so a phone
cannot list, approve, deny or revoke sign-ins.

| Route | Method | Purpose |
|---|---|---|
| `/api/opencode/signins` | GET | pending sign-ins, and users with their sign-in counts |
| `/api/opencode/signins/approve` | POST | approve a pending sign-in: `{"userCode", "userID"}` or `{"userCode", "newUserName"}` |
| `/api/opencode/signins/deny` | POST | deny a pending sign-in: `{"userCode"}` |
| `/api/opencode/connect` | GET | the server address and the one command for opencode |
| `/api/users/{id}/console-revoke` | POST | revoke all opencode sign-in tokens of the user |

The sign-in config (`GET /console/api/v2/config`) carries how long opencode waits
for the first answer: `settings.headerTimeout` in the provider's settings, in
milliseconds. It is the PC's own value when the user signs in from a Remote PC
that has one, else the general value `settings.opencode.headerTimeoutSec`
(`PUT /api/settings`, 0 or null = 600 s, else 60 to 3600). opencode reads it when
it starts. `GET /api/settings` shows the stored general value.

## 4. Live updates (SSE)

`GET /api/events` is a Server-Sent Events stream. The first frame is
`event: state` with a full snapshot. Each later frame is `event: <type>` with
a JSON `data:` line. Keepalive comments arrive every 15 seconds.

```bash
curl -N -H "Authorization: Bearer $TOKEN" "$BASE/api/events"
```

Browsers' `EventSource` cannot set an `Authorization` header. Open the stream
with a one-time ticket instead: `POST /api/auth/sse-ticket` (with the usual
`Authorization` header) returns `{"ticket": "...", "expiresIn": 60}`, then open
`GET /api/events?ticket=<ticket>`. A ticket is single use and expires after 60
seconds. The token is never accepted in the URL as `?token=...` (see
"Authenticate" above).

Event types: `state`, `request.done`, `quota.updated`, `account.state`
(with `prevState` when the account's previous state is known, and `until` when
it is benched until a known reset time), `route.changed`,
`config.changed`, `models.refreshed`, `group.changed`, `all.limited`,
`cache.blocked`, `opencode.signin.pending` (with `userCode` and `ip`),
`machine.updated` (with `machineId`; read the PC again), `machine.job` (with
`machineId`, `jobId`, and `done`/`ok` on the end), `machine.alert`,
`request.active` (with `active`, one entry of `GET /api/requests/active`),
`session.waiting` (with `sessionId`) and `notification` (with `title`, `message`,
`severity` and, when known, `accountId`, `machineId` or `sessionId`): a new entry of
`GET /api/events/history`. For alerts on a phone use only `notification`: the
others also announce things that need nobody. `opencode.signin.pending` goes to web
sessions and the operator token only; a device token never receives it. The
exact payloads are in `x-sse-events` of the OpenAPI document.

Mobile tips:

- Most mobile HTTP clients can set the `Authorization` header on an SSE request.
  If yours cannot, fetch a one-time ticket first and open the stream with
  `?ticket=...` (above).
- After a reconnect, call `GET /api/state` again to resync, as the web UI does.

## 5. Errors

Errors are JSON. `401` means the token is missing, wrong or revoked. `400` means
the request body is invalid, and the `error` field explains why. `404` means the
id is unknown.
