# Changelog

The summary at the top of each version is for users. The sections below it
list the changes in more detail. The commit log (`git log --oneline`) is the
full record.

## 1.1.0 (2026-12-23)

For running day and night: GoProxy watches itself, waits out short outages and
adds almost no delay to large requests. New: full backup, DeepSeek Harness on
Remote PCs, long jobs and files for AI tools, and new Routing and Models pages.

### New
- **GoProxy watches itself when it runs as a service.** When it hangs, systemd restarts it after 3 minutes, and it is started again however often that takes. A stop has 45 seconds, so that everything is saved. An existing install gets this with `./goproxy.sh autostart on` and a restart; Self-check tells you.
- `goproxyd.log` is kept below 10 MB while GoProxy runs, not only at a start.
- Settings → Versions says when a newer GoProxy release exists, and shows the health and version of GoProxys on other computers of your network, for example an Orange Pi.
- A PC with Windows is refused with a clear reason when you add it, instead of a "check failed" later.
- **Statistics:** the chart and the Sessions card come first. Totals, provider limits, models and users below them show only their title and one line until you open them; the browser remembers which ones you opened.
- **Routing page:** choose a model and read which account is next and why, with every other account and its reason. Your order, exceptions for single models, the switch threshold, help from other providers and waiting for quota are on this one page, in plain words.
- **Models page:** each model once, by family, the most used first and the rest behind "Show all models". Search on every screen, a star to keep a model on top, all providers' prices with peak hours and build date, output limits, and the account that is next. `GET /api/models` gives the same list to the phone app.
- Routing: `GET /api/routing/preview` says why an account is next, and gives every other account with its place and reason, from the router itself. An exception for a model can let your other accounts help out when its accounts are out (`useOthers`); `settings.exactAccountOrder` uses the accounts exactly in your order.
- **Full backup and restore** (Settings → Backup): one encrypted file with everything (accounts and keys, users, Remote PCs, settings, sessions, statistics, history and the login), protected by a passphrase. Restore shows what is in a file before it changes anything, then GoProxy restarts by itself with the backup; the replaced files are kept. A new, empty GoProxy offers it on its first page. API: `/api/backup/*`.
- **Nightly backup** (off by default): one encrypted file every night, the newest 7 are kept, in the data folder or a folder you choose. A failed one sends a notification and shows in Self-check. API: `PUT /api/backup/nightly`.
- Global VPN: choose the exit country in Settings → Global VPN → Exit country (NordVPN's list, with server counts; Any keeps NordVPN's recommendation). Every exit is then in that country; if NordVPN has no server there, the VPN shows an error instead of using another country. Changing it reconnects the running VPNs through the new country. API: `GET /api/vpn/countries`, `settings.globalVpn.country`.

- AI access to Remote PCs (MCP): work that takes long. An AI tool can start a build or a test run as a job (`start_job`) that goes on when the connection or GoProxy ends, look at it now and then, read only the new output, and stop it. A PC runs at most 4 jobs, each keeps at most 10 MB of output, and ended jobs are removed after 7 days. Deleting a key, taking a PC from it or switching the server off ends its jobs.
- AI access to Remote PCs (MCP): AI tools can read and write text files (`read_file`, `write_file`) without shell quoting. A file is replaced in one step and keeps its mode.
- AI access to Remote PCs (MCP): **Show what AI tools did** in Settings lists every call, refused ones too, by PC and key, also after a restart (90 days, at most 2 MB). It has the command or path without known secrets, never output or contents. API: `GET /api/mcp/history`.
- Remote PCs: a terminal goes on when the browser goes away. Close the window or let the phone sleep, and **Back to terminal** shows the same shell again, from any browser, for 24 hours. A broken connection is repaired by itself. **End** ends it.
- Remote PCs: **Apps on this PC** opens web apps that run on a PC, such as a dev server, through GoProxy, also when they answer only on that PC. GoProxy finds the running ones. Each app gets a GoProxy port of its own, which a firewall must allow.
- Open DSH: every Remote PC has its own GoProxy port (4882, 4883, …), so one PC's DSH page cannot control another PC's DSH. A PC keeps its port, also after a restart, and an open DSH tab works again once GoProxy is back. A firewall must allow one port per PC. API: `dshGatewayPort` in the PC JSON.
- A Remote PC added now starts with its DSH web UI on "this PC only"; Open DSH reaches it over SSH. PCs you already have stay as they are.
- Remote PCs: before GoProxy restarts opencode or DSH on a PC that is working, it asks: do it now, or when the PC is idle (it then starts by itself after 5 minutes without a request). Before, a restart stopped a running answer without a word.
- Remote PCs: **Update everything** updates opencode and DSH on all PCs that are online, with one progress line per PC. The list shows which PCs have an older version.
- DSH updates are installed beside the running version. When the new one does not start, GoProxy goes back by itself, and **Go back** returns to the previous version later. The previous version needs about 1 GB on the PC.
- A connected DSH gets GoProxy's new models, limits and quota display by itself, without a restart.
- DSH: when the web UI would stop at logout, the PC page says so and **Keep it running** changes it. An open DSH page signs in again by itself after DSH restarted.
- The page of a Remote PC shows which programs work right now, and follows a running action also after a reload or from another browser.
- API tokens (phone app): a token can be created read-only ("this device can look, but not change anything"). Tokens without it make changes as before. A token ends after 90 days without use, and never shows raw provider keys: those need a web login with the admin password entered in the last 10 minutes. API: `readOnly` in `POST /api/tokens` and `GET /api/tokens`.

### Fixed
- Request inspector: a replay ends when its page is closed. Before, it could wait hours for an account and use quota for nobody.
- **Long sessions keep their history.** A client that allows very long replies (DeepSeek Harness: 384,000 tokens) made GoProxy drop old messages that would have fitted. It now lowers the reply limit first, keeps your first message (the task) when it must cut, and still knows after a restart how a model counts tokens.
- Tool-result aging runs before the size check, and one result that cannot be kept no longer cancels the shortening of all others.
- Requests with source code no longer grow when GoProxy repairs or translates them: `<`, `>` and `&` were written as six characters each.
- Command Code: broken arguments of one tool call no longer fail every later turn, instructions sent as `developer` arrive, large ids stay exact, and an answer cut off by a lost connection is reported as an error, not as finished.
- Tool results sent as text parts reach the model as plain text, and pictures in tool results also reach models that only speak Responses.
- **Web UI for days on end.** The login page emptied the password while you typed when Statistics was open before; six open tabs blocked each other; while GoProxy was down some pages asked it hundreds of times a minute, and the top bar still said it was running.
- Web UI: what you typed in Settings or on a PC's page no longer disappears when something changes elsewhere.
- Web UI: a new .ovpn file is saved, accounts can be dragged into a new order, Copy works on a phone over http, a double click no longer creates two users or tokens, and Escape puts the AI access switch back.
- **Paused routing and the preferred account survive a restart.** They were saved but never read, so requests went out again after a crash or an update.
- **A full disk no longer keeps GoProxy from starting**, and the hourly statistics file no longer grows without end.
- A bug in a background task (usage readings, PC checks, notifications, backups) no longer ends GoProxy.
- A second goproxyd with the same ports ends before it writes files or asks providers.
- Two changes of the settings at the same moment could leave the older one on the disk.
- Open-Design: when the plan usage cannot be read, the last reading counts for an hour, so an account near its limit is not used up. An account that was benched because its plan was full comes back when a reading shows room, and one with a refused key as soon as the key works.
- After an internet outage the usage readings are back within a minute (before: up to 12).
- Remote PCs: a check that was cut off because the page was closed no longer shows the PC as offline.
- **Large requests start faster when "Save request bodies" is on.** The search for secrets and the writing now run behind the request. Before, a request of 1.2 MB waited 1.1 seconds in GoProxy, one of 3 MB 3 seconds (now 0.1 to 0.2).
- **Short outages no longer end a request.** A connection that breaks before the answer, a provider that is down for a minute, an internet line that is gone for a while and a VPN tunnel that is still starting are waited out: GoProxy sends the request again by itself, also with a single account. Before, the client got a 502 at once.
- **Requests that take longer than 5 minutes to begin** are no longer given up by opencode and DSH: after 2 minutes a stream gets its headers and an empty event now and then. A slow upload no longer counts for the 4 minutes a provider has for its first content.
- Remote PC terminal: a slow browser and long lines of output could end the whole GoProxy.
- Settings: the Revoke button of an API token or MCP key stays inside its card.
- MCP: a PC that does not answer no longer blocks the quick tools (files, jobs, lists) for the other PCs.
- VPN: saving the settings while an account was out of quota removed its tunnel, and nothing started it again. A tunnel that no longer passes traffic (for example after the computer slept) is found within about two minutes and replaced.
- Open DSH and the PC's apps hung when the connection to the PC had died silently (sleep, other network). Now GoProxy checks it, connects again by itself, and an app that does not answer no longer disturbs the others.
- Shortening old tool results (Settings) dropped fields such as the model's reasoning and cache marks from every message of the chat. Now only the shortened text changes.
- The image reading cache kept every image in memory, not only what was read from it. A new vision model in Settings and requests with images no longer disturb each other.
- After a full disk, the next request record was lost together with the half-written one. The hourly clean-up of stored request bodies no longer makes requests wait.
- A provider's error answer that never ends, a client that keeps its connection but stops reading, and a provider that leaves the connection open after the answer no longer hold a request (and its account) for good. Cancel also ends a request whose client does not read.
- A translated answer that was complete was reported as failed when the connection broke after its end.
- Cached tokens of native Responses answers were not counted: the cache rate showed 0 % and the cost was too high.
- The Models page showed embedding and decision models that cannot chat, no output limits, prices other than the ones requests are counted with, and a serving account worked out by rules of its own.
- An exception (routing rule) or a group's model list now also counts for a dated build of the model, such as `deepseek-v4.1-flash-1214`.
- An account whose key the provider refused once was out until you entered the key again, also when only the provider's sign-in had a short problem. A good usage reading, a good **Test** or a good answer now brings it back, and after 5 minutes it is asked again when no other account is left.
- With all accounts turned off or their keys refused, clients were told "out of quota" and waited, up to 12 hours. They now get the reason at once (503).
- Two limits at the same time: the shorter one could replace the longer one, or end a pause you set yourself.
- After the computer slept, an account that was out of quota stayed out longer, by the time it slept.
- An exception for a model (routing rule) did not count when the client wrote the model with a provider in front (`opencode-go/glm-5.2`, `zai-org/GLM-5.2`).
- The account you set to be used first now also leads for model ids that name its provider, and with groups.
- A model goes only to accounts whose provider has it. When a request moves to another provider, the model is sent under that provider's own name: `…-1214` failed on OpenCode Go and Command Code, where the plain id is this build.
- Command Code: large numbers in a request (such as `seed`) were rounded.
- Command Code: the models are the ones your account really has, read from its own list. Prices, monthly allowances and context sizes are those published on 2026-12-23 (DeepSeek V4.1 Flash: $100 a month, Gemini 3.7 Flash twice the old price). Before, GoProxy showed a fixed list of 39 models from October.
- Command Code: **Refresh catalog** and **Test** no longer send a paid request to every model. The list is read for free; Test sends one tiny request.
- Requests to a `commandcode/…` model are counted at the model's price. They got a flat estimate, because the price was not found.
- opencode gets OpenCode Go's current prices, not those of a fixed table.
- A provider's reply that broke off could reach the client as a complete answer, or as unreadable half events, and complete answers could be marked as broken. GoProxy now follows every stream to its real end, in all formats: before the first text it asks the next account without the client noticing (also for translated requests, Command Code and requests without streaming); after it, the client gets one clean error and retries.
- Phone notifications come only for what needs you: a rejected key, no account left (once per outage), a long wait, a Remote PC in trouble, an ended PC job, a real failure. They use names, not ids. A Remote PC counts as offline only after the time you set, and never before you confirmed it; both that time and the job notifications have controls in Settings → Phone notifications.
- Without an open web UI, GoProxy asks the providers for your usage at the interval you set. It asked every 15 seconds all the time, because its own notifications counted as an open web UI.
- Push addresses and tokens are no longer shown by the API or in an export, and an import keeps them.
- What you type on a Remote PC page stays when the PC updates.
- The forecast uses the real usage, and the dashboard says when all accounts will be out and until when. Account messages no longer show a wrong "next" time.
- The session timeline shows the current context, first-token times without pauses, and a realistic saving from compacting. Subagents are marked.
- Prometheus counters no longer go down while GoProxy runs. They start at 0 with GoProxy.
- The request log finds accounts, users and sessions by name.
- Dark mode: readable tags, links, buttons and charts. On a phone, all settings cards are under their headings.
- The "Now" list on the dashboard no longer shows a row with "?" for a moment each time a request moves on.
- Dates in the web UI (phone tokens, users, MCP keys) showed the day in UTC with the local time, so a wrong day around midnight.
- New in Settings: **Self-check** says in plain words what is wrong (files other users can read, a full disk, a wrong clock, a refused key, a VPN that is down, a forgotten phone token, a Remote PC in trouble) and where to put it right. **History of changes** lists who changed what and when, with failed logins; names only, never values.
- Cancel (the "Now" list) ends a request properly: opencode, Claude Code and Codex show "This request was cancelled in GoProxy" and do not send it again. Before, the client got an empty answer, a cut stream or an "out of quota" error with a wait, and tried again.
- Requests you stop yourself no longer count as failed in Statistics.
- Stopping or restarting GoProxy no longer loses recent statistics (Docker and `goproxy.sh` could kill it before it had saved), and no longer waits 10 seconds for an open web UI. Answers that are still running after 10 seconds end with "GoProxy is restarting; retry", which clients send again, instead of a broken connection.
- Speed is now measured from the first to the last token everywhere (Statistics, sessions, dashboard, live requests, phone API). The wait before the first token is shown on its own, a slow end no longer lowers the speed, reasoning that the provider only counts no longer raises it, and answers without streaming show "—".
- The "Now" list counts the text of the answer (before, the JSON around it too, up to 60 times too much), shows "uploading" until the request is really sent, and names the account that is asked after a failover.
- A request that waited for the end of the peak hours or for a reset is priced, and counted in the usage window, at the time it was sent. Statistics used the time it arrived.
- Going back to an older GoProxy works without editing files. Log in there with the `rollback-only-…` password from `admin-credentials.json`; your own password works again after the next update. The copy of the old plaintext password (`admin-credentials.json.bak`) is named in a warning and removed when you change the password.
- After "Encrypt config", GoProxy finds its password file however it is started (Docker, systemd); before, only `goproxy.sh` passed it on and the next start failed.
- A damaged config file is restored from its backup. Before, a damaged encrypted config could be replaced by an empty one.
- A short proxy token from an older version no longer blocks every save; Settings shows a warning instead. Account and user changes that could not be saved show an error instead of being lost at the next restart.
- VPN: one failing tunnel no longer holds up all requests, a restarted tunnel is used on its right port, "connected" means the tunnel is really up, and a VPN you turned off stays off. Turning off or deleting an account stops its tunnel.
- Remote PCs, temporary SSH access: single commands return at once, and sessions end when the access ends. Revoking an MCP key also removes logins given before a restart, and removing a PC with its key no longer causes hours of failed logins. A PC with a changed host key no longer fills the config backups.
- Earlier compaction starts at the size you set for small values too (opencode). DSH accepts GoProxy's policies now, and your own stay as they are.
- When an Open-Design account already runs its 10 requests, the next request goes to an idle account at once instead of waiting 30 seconds for the busy one. When all are busy it takes the first one that is free; it no longer fails with a 502 after 30 seconds.
- The wait note in opencode names the real reason (out of quota, rate-limited or busy) for every waiting request, and the "all accounts limited" alert comes once when the wait starts instead of never or many times. A request that waits while GoProxy restarts is told to try again instead of getting an empty answer.
- When a provider answers that a conversation is too long, GoProxy now really cuts it shorter and sends it again; before, the error went to the client. What it learns about token counts is kept per session, so one session no longer makes another one fail, pictures no longer distort it, and the cut stays put instead of moving on most turns (each move loses the prompt cache).
- Routing: when an account fails, the next one is the best remaining account of the same provider; before, a healthy account of the pinned provider could be skipped for another provider. A session that had to move to another provider returns when the pinned one is back. "Use this account" applies to running sessions too, and a routing rule's order is never changed by reset times. "Next request" on the dashboard and in the phone app names the account that is really used.
- Request details list every try, also repeated tries on the same account and tries before a wait for quota.
- A slow client no longer counts as a silent provider, and a provider that sends nothing useful is given up after 4 minutes, before opencode itself gives up.
- Open-Design credits and prices are now what Open-Design bills. GoProxy used half of the real prices with a guessed multiplier, so its credits were about 19% too high for DeepSeek V4.1 Flash and wrong for other models. It now reads Open-Design's public price list (no login, no key; every 6 hours, a copy ships with GoProxy) and its published plan shares (0.42 for DeepSeek V4.1 Flash, 0.75 for Kimi K3.2 Flash, …): list price = tokens × price, plan credits = list price × plan share, both rounded up per request to a whole credit ($0.0001). A request from Open-Design's own console (398 new input, 524,288 cached, 208 output) gives the same $0.0036 and 16 credits. Account cards and Statistics → Provider limits show the plan credits and the list price; so does the list of requests and its CSV (new last column `credits`). Older requests are shown with today's prices. API: `goproxyCredits` and `goproxyListUsd` in an account's `windows[]`, `credits` in `GET /api/stats/providers/requests`.
- A DSH turn paused for peak hours failed after 15 minutes with "pi-ai stream idle timeout after 900000ms": GoProxy holds the stream with SSE comments, which DSH does not count. GoProxy now sets DSH's wait between two parts of a reply to 12 h 30 min, and holds a paused streaming turn (DSH or opencode) up to 12 hours instead of 5. Update DSH, Restart web UI and saving the PC's Models or wait now also write GoProxy's current DSH settings and quota plugin, as Set up DSH does, so any of them brings DSH up to date.
- Open-Design sometimes answers 400 `[code=upstream_error] The request could not be completed.` (its backend failed; live 4 in 4000 requests, with same-size requests succeeding right before and after). opencode does not retry a 400, so the turn stopped. GoProxy now treats it as a temporary provider error: it tries the next account, or the same account once more when it is the only one left (logged), and if that also fails the client gets a 502, which clients retry by themselves. To find the cause, every failed try is logged with the provider's ids (`x-request-id`, `cf-ray`, for a report to the provider), the time until it failed and the request's shape (size, estimated tokens, messages, tool results, images, tools, output limit, effort, streaming; never its text).
- A failing account was reported as "All accounts … are out of quota or rate-limited. Next available: … in 31h" whenever another account was benched: one account's own error after 25 s became a 429 because another account was out of quota, and opencode stopped instead of retrying. The client now gets the failing account's real error (a server error lets it retry at once); the all-limited reply stays for a fallback to another provider after the pinned provider's accounts hit their limits, and for when every account is limited. Every failed try is logged with the account, the HTTP status and the error text.
- DSH set up by GoProxy could not use GoProxy when DSH's own web settings (`~/.dsh/profiles/web/cordis.patch.yml`, applied after GoProxy's) defined a provider named `goproxy`, as an older manual setup did: the model never answered and GoProxy saw no request. The PC check and Set up DSH now notice it and the DSH section says what to change (GoProxy does not edit that file). API: `status.dshOverridden`, `overridden` in `GET /api/machines/{id}/dsh`.
- Requests were up to 3.5 times slower through GoProxy than straight to the provider whenever other requests ran at the same time (opencode subagents, a title request, a second session). GoProxy sent all parallel requests to a provider over one shared HTTP/2 connection, and through Open-Design's front parallel uploads on one connection crawl: with three large requests running, a 98,000-token request waited 39 s for its first word (11 s directly). Each in-flight request now gets a connection of its own, reused for the next request when it finishes; measured through GoProxy with the same load: 9.6 s. Applies to all three providers and to VPN tunnels.
- Turning on a VPN failed with "Unable to find image 'goproxy-vpn:latest'": nothing built the tunnel image unless it was built by hand. GoProxy now carries the image's files and builds `goproxy-vpn` the first time a VPN starts (needs the internet; about a minute), and again when an update changes them. A failed build shows on the VPN with Docker's last output.

### New
- Remote PCs: DeepSeek Harness (DSH). "Set up DSH" on a PC's page installs DSH with its own Node 24 in the user folder (no sudo; checked against nodejs.org's checksums), connects it to GoProxy with its own key (user "dsh on <PC>"), makes a GoProxy model its default and runs its web UI as a user service on the PC's address (port 3080). "Open DSH" shows its web UI through GoProxy, signed in, also with the web UI on the PC only: on the DSH gateway, a port of its own (`settings.dshGatewayPort`, default admin port + 1, 4882), over SSH, so a PC's pages never share an origin with the admin UI. Ticked PCs give DSH GoProxy's Remote PCs MCP server with its own key. DSH gets each model's real output limit and the PC's wait for the first answer; its traffic is one session per PC (Pause in peak hours works). Update, Restart web UI and Disconnect are single steps; saving the PC's Models or wait updates DSH too. API: `POST /api/machines/{id}/actions/dsh-setup|dsh-update|dsh-restart|dsh-disconnect`, `GET /api/machines/{id}/dsh`, `POST /api/machines/{id}/dsh/open`, `POST /api/machines/{id}/dsh/login`. Removing a PC now also deletes its own MCP keys. DSH's composer bar shows GoProxy's quota (a small plugin Set up DSH installs; numbers from the DSH gateway when opened with Open DSH): only the two numbers (5-hour · 7-day, for example `51% · 69%`), each in its own colour (green under 50%, amber 50 to 68%, red from 69%); hovering names them. A DSH that is installed but not connected gets a clear Connect to GoProxy button and warning.
- MCP keys can cover all Remote PCs, also ones added later: "All PCs, also ones added later" in the key dialog, in Setup OpenCode's and in the DSH section's AI access. An agent on a PC then reaches a PC you add later without running Setup again on every PC (which restarts their web UIs). The rules stay: a PC is reachable once its host key is confirmed, 4 commands at a time, the activity log with the key's name. Turning it on needs the password re-check; going back to a list ends the key's commands and SSH logins on the PCs it leaves out. API: `allMachines` on `POST /api/mcp/keys`, `PATCH /api/mcp/keys/{id}` and in `GET /api/mcp`; `mcpAllMachines` on `actions/setup` and `actions/dsh-setup`; `mcpAllMachines` / `dshMCPAllMachines` in the PC JSON.
- Setup OpenCode can also give opencode on the PC AI access to the Remote PCs: tick the PCs, and opencode there gets the MCP server `goproxy-pcs` (list PCs, run commands, short SSH logins) with the PC's own key, named "opencode on <PC>". The key is in a mode-600 file next to opencode's config (`goproxy-mcp.key`, read with `{file:…}`), never in a config file, command line or job line. Running Setup again replaces the key; an empty list takes the access away. Same rules as "New key": the MCP server must be on, and the admin password is asked when the last entry is over 10 minutes old. API: `mcpMachines` and `adminPassword` in `POST /api/machines/{id}/actions/setup`.
- When every account for a model is out of quota, opencode's reply waits until the first one is back instead of failing. opencode shows the time it continues, and the answer follows by itself, with nothing to type. Before, GoProxy answered 429 at once; opencode waits at most 15 minutes per retry and gives up after 11 retries, so longer waits ended in an error. Settings → Switching → "When all accounts are out of quota" (`settings.quotaWaitHours`, default 12 hours, 0 = answer at once). A limit that resets later, such as a weekly window, is still answered at once with the reset time. Requests without streaming wait up to 280 seconds.
- Dashboard: a health line for the last 5 minutes over all providers and on each provider card: requests, failed, average speed and first token, and a green, amber, red or grey dot. Computed by the daemon (`health5m` in `GET /api/state`).
- Statistics → Failed requests: "Clear errors" marks every failure until now as seen. The failed counts, the dashboard tile and the health line then count only newer failures ("Failed since 12:34"). Nothing is deleted: "Show cleared" lists them again, dimmed, and "Undo clear" counts them again. The mark is kept across restarts. API: `POST /api/actions/clear-errors`, `GET /api/stats/failed?cleared=1`.
- Dashboard Live: each finished request shows its speed and time to first token ("68 tok/s · 1.2 s"), when the reply has output and a generation time of at least 200 ms.

### Changed
- Open-Design: the usage read with the account's control key counts for the switch threshold and the full-limit check, like the other providers. Before, it was only shown, so an account at 100 % stayed "active" until the provider refused a request, and was then benched for only 1 hour. A poll never lifts a bench the provider itself caused. Accounts without a control key are not judged.
- An account whose reading shows a full window is benched until that window resets (reason "quota full"), for every provider.

### Fixed
- "Next available" and the wait for quota use the reset of the full windows. Before, they used the soonest reset of any window: an account with a full weekly window was announced as back when its 5-hour window reset.

### Changed (dashboard)
- Statistics, Sessions: the default order is Last active, newest first. The card shows the most recently active sessions in that order; other sorts still pick the top sessions by tokens.
- Provider cards: usage bars show the percent used as the main number. Dollar windows add the amount in small grey text. Open-Design credits are no longer on the card; the exact numbers are in the bar's tooltip.

## 1.0.0 (2026-12-16)

First release, built with Go 1.27.5.

### New
- Failover between accounts and providers (OpenCode Go, Command Code GOAT, Open-Design).
- Web UI pages for quota, sessions, statistics, accounts, routing, models, Remote PCs and settings.
- Sessions: pause in peak hours, cache-miss warnings. Remote PCs over SSH with one-button opencode setup and a browser terminal.
- MCP server for Remote PCs with its own keys (off by default). opencode sign-in and usage meters.
- Phone layout, device tokens, low-write mode for SD cards, container image, tray program `goproxy-tray`.
- Release files for Linux (archive, `.deb`, container image). `goproxyd --version` and the web UI show the version.
- Optional: smaller screenshots for slow connections.

### Changed
- Redaction is always on. opencode waits 10 minutes for the first answer by default.

### Fixed
- A complete answer closed by the client is no longer logged as "context canceled".
- Pictures inside tool results reach the model as pictures, not as text.
- Empty lists in the admin API are `[]`, not `null`.
- The account menu (Edit, VPN, Pause, Delete) works after a live usage update.

### Removed
- Traffic mirroring, response cache and webhook alerts (development builds only).

### Security
- 24 known vulnerabilities closed: 16 in the Go standard library, 8 in `golang.org/x/crypto/ssh`.
- Secrets from files or environment, login lockout, one-time tickets, phone tokens cannot reach PCs.
- Prompt capture off by default; stored text redacted.

### Details

#### Remote PCs

- Add Linux and macOS computers on the local network over SSH. Confirm each PC's
  host key fingerprint. Check its state (OS, opencode version). Windows is not
  supported yet.
- GoProxy installs its own SSH key with a password that is used once and never
  stored. Or add the key by hand with a copied command. Removing a PC can also
  remove the key from it.
- **Setup OpenCode** on a PC's page runs as jobs with a live log: Install,
  Update, Connect (signs the PC in and approves only its own sign-in code),
  Disconnect (signs out and revokes GoProxy's tokens for it). Connect removes the
  old hand-made `goproxy` provider block from the PC's `.json` files after a
  backup. `.jsonc` files with comments are never edited; GoProxy names the lines
  to remove.
- The PC's opencode web UI can be turned on for the local network with a
  password. The password is kept in `config.json` and shown only after a
  password re-check.
- **Models** section per PC: which models its opencode lists, and its default.
  Saving restarts opencode there and checks that the running opencode has the
  new list.
- **Open web UI** and **Open terminal** buttons in the list and on the PC page.
  The terminal is a window over the page. Full screen covers the window. After a
  session ends, Enter starts a new one. Limits: 4 open terminals, 30 minutes
  idle. Only "opened" and "closed" are logged, not keystrokes or output.
- **Wait for the first answer** per PC, "Same as Settings" first. Saving it
  restarts opencode on the PC and checks the running value. Offline PCs keep the
  value until opencode next starts.
- Admin API: `/api/machines*`, `/api/machines/{id}/actions/*`, `/webui`,
  `/jobs/{jobId}`, `/webui/password`, `/terminal-ticket`, `/header-timeout`. A
  `machine.updated` and a `machine.job` event are sent on each change.

#### MCP server for Remote PCs

- `POST /mcp` on the proxy listener (MCP Streamable HTTP, stateless). Off by
  default. Switched on in Settings or with `PUT /api/mcp` (web login needed).
- MCP keys (`gpm_`, stored as SHA-256, shown once). Each key lists the PCs it may
  use. Tools: `list_pcs`, `run_command` (as the PC's user, through `sh -c`), and
  `get_ssh_access` (a restricted, expiring SSH line for the client's own key).
- Commands and grants appear in the PC's activity log with the key's name.
- Settings card "AI access to Remote PCs (MCP)": the switch, the address with a
  copy button, keys with their PCs and last use. A new key shows setup text for
  opencode, Claude Code and Codex.

#### opencode

- opencode can sign in to GoProxy with `opencode auth login opencode --method
  device --answer server=http://<GoProxy address>:<proxy port>/console`. Approve
  the code in the web UI. No key is copied by hand.
- Each signed-in PC is an API user, so its usage shows in the per-user statistics.
  Its sign-in can be revoked. Sign-in tokens are stored as SHA-256 hashes only.
- opencode shows GoProxy's pool usage (`/usage` in the TUI): 5-hour, weekly and
  monthly meters, and per-model budgets.
- Settings → opencode: provider id (default `goproxy`), workspace name, and the
  address opencode uses. The address must be on the local network, and only a
  web login can change it.
- Open-Design models offer the thinking efforts of the same model in the list.
- Saving a PC's models restarts opencode there (see Remote PCs).
- Importing a config keeps this GoProxy's Remote PCs, SSH key and opencode
  sign-ins. Exports leave them out.

#### Web UI and phones

- On phones (up to 720 px wide, or a short landscape screen with touch) there is
  a bottom tab bar: Dashboard, Sessions, Statistics, Remote PCs and More. Dialogs
  open as sheets above the on-screen keyboard. The terminal has Left, Right,
  Ctrl+C and Paste keys. The desktop layout is the same as before.
- Settings on a phone are a list of sections in five groups (Connection, Accounts
  and quota, AI access and PCs, Storage, Advanced). Accounts have "Move up" and
  "Move down" in their menu.
- Statistics, model prices and sessions read as cards on phones. The most
  important values are visible; the rest is behind "Show details".
- Dashboard account cards keep their parts in the same place in one row.
- "Add to Home Screen" works (web app manifest and icons).
- Settings → **Check Remote PCs** sets the interval (`settings.machineCheckSec`,
  default 60, 0 = never, 15 to 3600).
- Accounts: Edit, VPN, Pause and Delete in an account's menu work after a live
  update.

#### Sessions, statistics and models

- Sessions: pause in peak hours per session, with a default for new sessions.
  Idle sessions show as compact cards.
- Statistics: speed and first-token time, sessions, provider limits, failed
  requests.
- Every model shows up once in opencode. GoProxy picks the provider and moves on
  when one runs out.
- Model catalogs are typed and cached with stale-on-error for every provider.
  Prices come from the catalog, including peak and context tiers.
- Models are listed with context length, output limit and vision flags:
  `GET /v1/models` and one list per provider.
- The Command Code converter keeps more request fields. Unknown fields are logged
  and dropped instead of failing the request.

#### Screenshots

- Setting `settings.shrinkImages` (`""` off, `"medium"` to 1024 px, `"small"` to
  768 px) shrinks screenshots before the account is picked, so each retry sends
  the smaller body. The captured body keeps the originals.
- JPEG quality 60, never enlarged, used only when at least 10 % smaller.
  Images above 20 million pixels and images that do not decode are left alone.
- Results are cached in memory by SHA-256 (at most 32 MB). Requests record
  `imagesShrunk` and `imageBytesSaved`.

#### Agent skill documents

- `/skill.md`, `/skills`, `/llms.txt` and `/.well-known/skills/` (GET and HEAD)
  are built from the live instance: the address, whether a key is needed, the
  providers with an enabled account, the model list, and the sign-in command. The
  documents hold no key and no name of an account, a PC or a user.
- When the MCP server is on, a second skill describes the Remote PCs tools.

#### Low-write mode, logs and Docker

- Low-write mode (Settings, off by default) saves usage totals and quota state
  every 30 minutes. The request list, recorded bodies, retained tool results and
  the daemon log stay in memory (lost on restart) within a total of 32 to 200 MB.
- The daemon log is kept in memory and shown in Settings → Log (newest 500 lines,
  `GET /api/logs`, web login or operator token only).
- GoProxy runs as a container: `docker/goproxy-docker.sh up`. Images for amd64,
  arm64 and 32-bit ARM. All state is in `docker/data`. See `docs/docker.md`.
- `goproxy-tray` is a standalone program (`--url`, `--token-file`). goproxyd does
  not start or stop it. Old `trayEnabled` values still load and do nothing.
  `goproxy.sh tray start|stop|autostart` manages it.
- The preferred account and the kill switch are saved at once in both modes.

#### Proxy, routing and configuration

- Failover uses only eligible accounts. A client disconnect never triggers a
  failover. The 5xx and connection-reset budget (three failures) is per provider.
  A provider that keeps failing is skipped.
- Quota and rate-limit responses are told apart. Local window expiry and named
  benches survive restarts.
- Requests are parsed once. An untouched body is forwarded byte for byte, large
  integers keep their digits and the key order is kept. On a 4.5 MB chat, memory
  per request fell from about 7.9x to 2.8x the body size.
- Streams report truncation and cap line sizes. Translated streams always send
  `text/event-stream` and `no-cache`.
- Config saves are serialized and atomic, with a backup. Old `config.json` and
  `state.json` files still load.
- Open-Design: control-plane fixes, per-model plan gates fail over without
  flagging the account, credit calibration in `core/internal/pricing`.
- Admin API: `/api/state` reads cached catalogs and refreshes them in the
  background, so a hung upstream no longer stalls it.

#### Security (details)

- Secrets come from files (mode 0600), `LoadCredential` or environment variables.
- Proxy auth runs before the request body is parsed. Non-loopback binds need
  auth. A Host and Origin guard covers both listeners.
- No default password in code. A generated first-run password must be changed.
  Lockout is by client address and username. `?token=` is not accepted in URLs.
- Config uses a versioned Argon2id envelope with authenticated header data. The
  data directory permission is checked.
- VPN egress fails closed. Admin-supplied OpenVPN configs with directives that run
  commands are rejected.
- Prompt capture is off by default. Captured bodies are redacted, pruned on a
  schedule and purged when capture is turned off.
- Upstream transports have timeouts.

#### Build, tests and tooling

- `make check`: gofmt, vet, golangci-lint, race tests and the docs check.
- CI workflow: Linux `make check`, `go mod tidy -diff`, govulncheck, gitleaks and
  a .deb; vet and build on Windows and macOS (the tray and the NetNS VPN are
  Linux-only).
- Tests are hermetic: `httptest` servers and fakes, no provider calls. Timing
  tests use clocks and channels instead of sleeps.
- Internal structure: requests route through a `Backend` per provider; `admin.go`
  is split into area files; the failover verdict is a pure function with a table
  test.
- `goproxy.sh run` never builds. `./goproxy.sh install` copies the daemon. A
  reference systemd unit is in `packaging/systemd/`.

#### Documentation

- `AGENTS.md`, `README.md`, `SECURITY.md`, `docs/runbook.md`, `docs/API.md` and
  `docs/docker.md` describe the current code. Design notes are in `docs/design/`,
  decisions in `docs/adr/`, and old reviews in `docs/archive/`.
