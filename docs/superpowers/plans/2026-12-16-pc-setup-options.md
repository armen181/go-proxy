# Setup options per PC: implementation plan (Part 4)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** From a PC's page, GoProxy can:
- install or update opencode
- connect it to GoProxy (sign in, approve automatically, remove the old hand-made `goproxy` block)
- disconnect it
- turn its web UI on the LAN on or off, with a password
- show the PC's GoProxy usage

**Architecture:**
- `internal/machines` gains async actions (jobs) that run fixed POSIX scripts over SSH (`sh -s`).
- Connect drives `opencode auth login` and reads the code from its output. It approves the code through the Part 1 `console.DeviceStore`, then edits the PC's opencode JSON config in Go and writes it back through a quoted heredoc.
- The admin API and the web UI sit on top.

**Spec:** `docs/superpowers/specs/2026-12-16-remote-pcs-and-opencode-signin-design.md`, Part 4.

**Depends on:**
- Part 1: `console.DeviceStore`, `users` console tokens, `settings.opencode`, `authWeb`, `/api/users/{id}/console-revoke`.
- Part 2: `sshx`, `machines.Service`.
- Part 3: the password re-check helper in admin.

## Global Constraints

- Branch `feature/remote-pcs`. `make check` must pass. Linux and macOS only.
- Every remote step is a fixed script run with `sh -s`. Values GoProxy inserts into a script must either:
  - match a strict regexp before insertion and be single-quoted, as for the sign-in server URL (`^https?://[A-Za-z0-9.:\[\]-]+(:[0-9]+)?/console$`); or
  - travel as file content in a heredoc with a random quoted delimiter (`'GP_EOF_<16 hex>'`).

  Secrets (the web UI password) only travel as heredoc content, never in a command line.
- **Facts about opencode 2.5.1** (verified 2026-12-16):
  - The binary is `command -v opencode`, else `$HOME/.opencode/bin/opencode`.
  - Sign-in: `opencode auth login opencode --method device --answer server=<url>`. Stdout has a line `Enter code: XXXX-XXXX`, then `Connected to OpenCode` and `Done`. Run it with `BROWSER=true` and `DISPLAY`/`WAYLAND_DISPLAY` unset, with stdin from `/dev/null`.
  - `opencode auth list --format json` returns `[{"id":"opencode","name":"OpenCode","connections":[{"type":"credential","id":"cred_…","label":"<workspace name>","method":"oauth"}]}]`.
  - Sign-out: `opencode auth logout opencode <credential id>`.
  - Update: `opencode upgrade`.
  - Install: `curl -fsSL https://opencode.ai/install | bash`.
  - The web UI is opencode's background service:
    - its settings live in `${XDG_CONFIG_HOME:-$HOME/.config}/opencode/service.json`, a JSON object with keys `hostname`, `port`, `password`;
    - the default port is 49374;
    - apply changes with `opencode service restart`.
  - `opencode service set` only takes values on the command line, so do not use it for the password.
  - Running opencode CLI commands such as `auth list` or `service status` starts opencode's background service. The periodic status check must not run them; only actions may.
- The opencode config files to inspect, in `${XDG_CONFIG_HOME:-$HOME/.config}/opencode/`, are `opencode.json`, `opencode.jsonc` and `config.json`.
  - Only `.json` files are edited.
  - Every edit first writes a backup `<file>.bak-goproxy-<YYYYMMDD-HHMMSS>` and keeps key order and all other content. Write to a temp file, then `mv`.
- One action at a time per PC; a second one gets `ErrBusy`.
- Timeouts: install/update 5 min; connect 2 min; others 30 s.
- Job output lines are kept (last 100 per job) after removing anything that looks like a token or password: drop lines matching `(?i)(password|token|secret|bearer)`. They are never logged to the daemon log.

## Review Focus

1. Connect approves only the code printed by the command GoProxy itself ran on that PC; a pending sign-in from anywhere else stays pending (Task 2).
2. A `config.json` with other providers, comments in a sibling `.jsonc`, or unusual formatting: only the `goproxy` member is removed, a backup exists, and a `.jsonc` is never edited (Task 1).
3. The web UI password never appears in a remote command line (checked with `sshtest.Commands()` and the script text), in job lines, or in `GET /api/machines` (Task 2, Task 3).
4. A PC whose connect fails halfway (sign-in times out): no orphan approval is left, the job ends with a clear error, and a retry works (Task 2).
5. Two actions started at once on one PC: the second gets busy; actions on different PCs run in parallel (Task 2).

---

### Task 1: Script helpers and the JSON member remover

**Files:**
- Modify: `core/internal/sshx/sshx.go` (`RunStream`)
- Create: `core/internal/sshx/scripts.go`, `core/internal/machines/jsonedit.go`
- Test: `core/internal/sshx/scripts_test.go`, `core/internal/machines/jsonedit_test.go`

**Interfaces:**
- Produces:
  ```go
  // sshx
  func (c *Client) RunStream(ctx context.Context, script string, onLine func(stderr bool, line string)) (Result, error)
  func WriteFileScript(relToConfigDir string, data []byte, mode string) (string, error)
      // writes ${XDG_CONFIG_HOME:-$HOME/.config}/<rel> atomically via mktemp + quoted heredoc + chmod + mv; rel must match ^[A-Za-z0-9._/-]+$ without ".."
  func ReadConfigFilesScript(names ...string) string
      // prints for each existing file: "@@FILE <name> <base64 of content on one line>"
  func ParseConfigFiles(stdout []byte) map[string][]byte

  // machines
  func RemoveJSONMember(raw []byte, path ...string) (out []byte, removed bool, err error)
      // token-level splice (encoding/json Decoder + InputOffset): removes path[len-1] from the object at path[:len-1],
      // with its neighbouring comma; everything else byte-identical; invalid JSON → error
  func GoproxyModelIDs(raw []byte, jsonc bool) []string
      // ids under provider.goproxy.models (jsonc: strip // and /* */ comments outside strings first; read-only)
  ```
- [ ] **Step 1: Write the failing tests:**
  ```go
  func TestRemoveJSONMemberMiddleFirstLast(t *testing.T)   // goproxy first/middle/last among providers; result parses; other bytes unchanged
  func TestRemoveJSONMemberAbsent(t *testing.T)            // removed false, out == raw
  func TestRemoveJSONMemberInvalid(t *testing.T)
  func TestGoproxyModelIDsJSONAndJSONC(t *testing.T)
  func TestWriteFileScriptRoundTrip(t *testing.T)          // run via sshtest: content with quotes, $vars, backticks and a line "EOF" arrives byte-identical; mode 600 (Review Focus 3)
  func TestWriteFileScriptRejectsBadPath(t *testing.T)     // "../x", "/etc/passwd", "a b"
  func TestReadConfigFilesScript(t *testing.T)
  func TestRunStreamLines(t *testing.T)
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/sshx/... ./internal/machines/ -run 'JSON|Goproxy|Script|Stream|ReadConfig' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/sshx/... ./internal/machines/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(machines): safe remote file writes and JSON member removal`.

### Task 2: Actions (jobs)

**Files:**
- Modify: `core/internal/config/config.go` (Machine: `ConsoleUserID`, `WebUIPassword`, `WebUILAN`, `WebUIPort`, all `omitempty`)
- Create: `core/internal/machines/actions.go`
- Modify: `core/internal/machines/status.go` (status script and parse: `webui_hostname`, `webui_port` from `service.json` via `sed`/`grep`, never the password; `Status.Connected`, `Status.LastUsed`)
- Test: `core/internal/machines/actions_test.go`

**Interfaces:**
- Consumes: Task 1; `console.DeviceStore` (`List`, `Approve`); `users.Registry` (`Create`, `FindByName`, `Get`, `ConsoleTokenCount`, `ClearConsoleTokens`).
- Produces:
  ```go
  type Action string // "install" | "update" | "connect" | "disconnect" | "webui"
  type WebUIParams struct { LAN bool; Port int; RotatePassword bool }
  type Job struct { ID, MachineID string; Action Action; Started, Finished time.Time; Done, OK bool; Error string; Lines []string }
  type OpencodeDeps struct {
      Users      *users.Registry
      Devices    *console.DeviceStore
      Server     func() string          // ".../console" URL opencode on the LAN uses
      Workspace  func() string          // settings.opencode workspace name
      SeedModels func(ids []string)     // sets settings.opencode.models (+modelsSet) only while modelsSet is false
  }
  var ErrBusy = errors.New("another action is running on this PC")
  func (s *Service) SetOpencodeDeps(d OpencodeDeps)
  func (s *Service) Start(id string, a Action, p WebUIParams) (jobID string, err error) // async goroutine
  func (s *Service) Job(id, jobID string) (Job, bool)
  func (s *Service) WebUIPassword(id string) (string, bool)
  ```
  **connect:**
  1. Fail with "opencode is not installed; use Install first" when it's missing.
  2. Read the config files and call `SeedModels(GoproxyModelIDs(...))`.
  3. Find or create the user "opencode on <PC name>". Reuse `Machine.ConsoleUserID` when that user exists, and save it.
  4. `RunStream` the sign-in script.
     - On the line `Enter code: (\S+)`, approve exactly that code with label `<PC name>`. If the code is not in `Devices.List()`, fail.
     - The command must exit 0 within 2 minutes. Otherwise the job fails, and the code is left to expire. It was approved only if the code was seen.
  5. For each `.json` file with `provider.goproxy`: back it up, remove the member, and write it back. For a `.jsonc` file with it, add the job line `Remove the "goproxy" provider block from <file> by hand (the file has comments).`

  **disconnect:** `auth list` → find the connection whose `label` equals `Workspace()` → `auth logout opencode <id>`. Then `ClearConsoleTokens(ConsoleUserID)`.

  **webui:**
  1. Read `service.json` (missing means `{}`).
  2. Set `hostname` to `0.0.0.0` (LAN) or `127.0.0.1`. Set `port` if it is greater than 0. Set `password` to a new 20-character password (alphabet `A-Za-z0-9`) when `RotatePassword` is set or no password is stored; otherwise keep the stored one.
  3. Write the file with mode 600, then run `opencode service restart`.
  4. Save `WebUIPassword`, `WebUILAN` and `WebUIPort` in the config.

  **install / update:** run the commands from the Global Constraints, then a status check.

  **Status (no opencode CLI calls):**
  - `Connected` = `ConsoleUserID != ""` and `ConsoleTokenCount > 0`.
  - `LastUsed` = that user's last-seen time.
  - `WebUIHost` and `WebUIPort` come from `service.json`; when the port is absent, it is 49374.
  - `WebUIOn` = the host is `0.0.0.0` and a TCP dial from GoProxy to `<PC IP>:<port>` succeeds within 2 s.

  `View` JSON must never include `WebUIPassword`. Add a field tag test.
- [ ] **Step 1: Write the failing tests.** Use `sshtest` with a fake `opencode` script in `Bin`. The fake records its arguments and, for `auth login`:
  1. calls `Devices.Start` through a test hook (simulating the real client's device/code request);
  2. prints `Enter code: <code>`;
  3. polls a file that the test's approve hook touches;
  4. prints `Done`.
  ```go
  func TestConnectApprovesOnlyItsOwnCode(t *testing.T)     // another pending sign-in stays pending (Review Focus 1)
  func TestConnectSeedsModelsAndRemovesBlock(t *testing.T) // config.json: other providers kept, backup file exists; SeedModels got the 3 ids
  func TestConnectJSONCNotEdited(t *testing.T)             // (Review Focus 2)
  func TestConnectTimeoutLeavesNothing(t *testing.T)       // fake never prints a code → job fails; Devices unchanged; retry works (Review Focus 4)
  func TestConnectReusesUser(t *testing.T)
  func TestDisconnectLogsOutAndRevokes(t *testing.T)
  func TestWebUIPasswordNeverInCommands(t *testing.T)      // sshtest.Commands() and job lines lack the password; service.json mode 600 has it (Review Focus 3)
  func TestWebUIKeepsOtherServiceKeys(t *testing.T)
  func TestOneActionPerPC(t *testing.T)                    // (Review Focus 5)
  func TestStatusReadsServiceJSONWithoutPassword(t *testing.T)
  func TestViewJSONHasNoWebUIPassword(t *testing.T)
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/machines/ -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/machines/ ./internal/sshx/... -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(machines): install, connect, disconnect, web UI actions`.

### Task 3: Admin API and wiring

**Files:**
- Modify: `core/internal/admin/machines.go`, `core/internal/admin/openapi.json`, `core/cmd/goproxyd/main.go`
- Test: `core/internal/admin/machines_actions_test.go`

**Interfaces:**
- Consumes: Task 2; Part 3's password re-check helper; Part 1's `GET /api/opencode/connect` server logic (reuse it for `OpencodeDeps.Server`).
- Produces (all `authWeb`):
  - `POST /api/machines/{id}/actions/{install|update|connect|disconnect}` returns 202 `{jobId}`. `ErrBusy` returns 409.
  - `POST /api/machines/{id}/webui` `{lan, port, rotatePassword}` returns 202 `{jobId}`.
  - `GET /api/machines/{id}/jobs/{jobId}` returns `{job}`.
  - `POST /api/machines/{id}/webui/password` `{password?}`, with the same re-check as the terminal ticket. Returns `{password}`.
  - SSE `machine.job` `{id, jobId, done, ok}` on every new line and at the end. Lines are not included; the UI fetches the job.
  - `main.go`: `SetOpencodeDeps` with:
    - `Devices` and `Users` from Part 1
    - `Server` = settings `publicURL` or the GoProxy LAN address plus the proxy port, plus `/console`
    - `Workspace` = the resolved settings
    - `SeedModels` updates `settings.opencode` through `Live.Update` and saves
- [ ] **Step 1: Write the failing tests:**
  ```go
  func TestActionsDeviceTokenForbidden(t *testing.T)
  func TestActionBusyIs409(t *testing.T)
  func TestWebUIPasswordNeedsRecheck(t *testing.T)
  func TestMachinesListHasNoPassword(t *testing.T)   // (Review Focus 3)
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/admin/ -run 'Action|WebUI|MachinesList' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `cd .. && make check`. Expected: exit 0.
- [ ] **Step 5: Commit** `feat(admin): PC setup actions API`.

### Task 4: Web UI sections

**Files:**
- Modify: `core/internal/web/web/app.js`, `api.js`, `styles.css`
- Test: `core/internal/admin/webui_e2e_test.go` (extend)

**Interfaces:**
- Consumes: the Task 3 API, `/api/users/{id}/console-revoke`, and the existing per-user statistics endpoints.
- Produces: on the PC page, replace the placeholders.

  **opencode section:**
  - a state line: "Not installed", "Installed 2.5.1", or "Connected to GoProxy · last used 3 min ago"
  - buttons Install, Update, Connect to GoProxy, Disconnect, each enabled only when it applies
  - before Connect, a confirm dialog: "This signs opencode on <PC> in to GoProxy. If that opencode is signed in to an OpenCode account, GoProxy becomes the active one. The goproxy block in its config file is removed after a backup."
  - while a job runs, a live job log panel (its lines) with a spinner, then the result

  **Web UI section:**
  - state: "Off", "On at http://<PC>:<port>", or "Configured but not reachable"
  - a "Reachable from the local network" switch, a port field, and Apply
  - "Show password" (with the password re-check) and "New password"
  - an "Open" link
  - the note "Anyone with this password can run commands on <PC>."

  **Usage section:**
  - the PC's GoProxy user, plus today's requests and tokens and this week's cost (from the existing per-user statistics)
  - Revoke sign-in (calls console-revoke) and Reconnect (runs Connect)

  - The list view's "Connected to GoProxy" and "Web UI on" checks use `Status`.
- [ ] **Step 1:** Extend the e2e test: the Connect confirm dialog appears; the job panel renders lines from a stubbed job. Run it. Expected: FAIL.
- [ ] **Step 2:** Implement.
- [ ] **Step 3: Run** `make check`. Expected: exit 0.
- [ ] **Step 4: Commit** `feat(web): PC setup options`.

### Task 5: Docs and the end-to-end check

- [ ] **Step 1:** Update:
  - `docs/runbook.md`: connecting a PC from GoProxy; what Connect changes on the PC; the web UI and its password; troubleshooting
  - `docs/API.md`
  - `SECURITY.md`: actions are web-login only; how the password travels
  - `CHANGELOG.md`

  Run `make check`. Expected: exit 0.
- [ ] **Step 2: Commit** `docs: PC setup options`.
