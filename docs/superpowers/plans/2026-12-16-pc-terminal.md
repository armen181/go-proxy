# Browser terminal for remote PCs: implementation plan (Part 3)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A full login shell on any added PC, in the browser, like `ssh`.

**Architecture:**
- **New package `internal/terminal`:** bridges a websocket to an SSH session with a PTY. It adds resize messages, an idle timeout, a limit on concurrent terminals, and open/close audit hooks.
- **Admin:**
  - issues a one-time terminal ticket after a password re-check
  - upgrades `GET /api/machines/{id}/terminal?ticket=…` to a websocket
- **Web UI:** renders the session with the vendored xterm.js.

**Tech Stack:**
- `github.com/coder/websocket` v1.8.15 (ISC; already in the local module cache, so add it with `go get github.com/coder/websocket@v1.8.15`)
- `golang.org/x/crypto/ssh`
- vendored `core/internal/web/web/vendor/xterm/` (xterm.js 5.5.0, addon-fit 0.10.0, UMD: `window.Terminal`, `window.FitAddon.FitAddon`)

**Spec:** `docs/superpowers/specs/2026-12-16-remote-pcs-and-opencode-signin-design.md`, Part 3.

**Depends on:**
- Part 2 Tasks 1–3: `sshx`, `sshtest` (pty + shell), `machines.Service.Dial`, the `/api/machines` routes.
- Part 1 Task 5: the `authWeb` middleware.

## Global Constraints

- Branch `feature/remote-pcs`. `make check` must pass.
- **Who can open a terminal:**
  - Only the admin token or a web login. Device or phone tokens get 403 on the ticket route.
  - A web login must have entered the admin password within the last 10 minutes; otherwise the ticket route needs `{password}` in the body and checks it. Wrong passwords count toward the existing login lockout.
- **Tickets:** single use, valid for 60 s, bound to the machine id.
- **Origin:** the websocket upgrade checks Origin the way the rest of the admin listener does (`netguard`); never set `InsecureSkipVerify` for other origins.
- **Wire protocol:**
  - Binary frames carry raw terminal bytes, both ways.
  - Text frames carry JSON control messages, browser to server only: `{"type":"resize","cols":N,"rows":N}`, with cols 1–500 and rows 1–200; anything else is ignored.
  - The server closes with code 1000 when the shell exits and 4000+ for errors (4001 idle, 4002 busy, 4003 host key changed, 4004 SSH failed), with a short text reason.
- **Session:** PTY `xterm-256color`, initial size from the ticket request (default 80×24). It opens the login shell via SSH "shell" (not `sh -s`).
- **Limits:** at most 4 open terminals across GoProxy; the 5th gets close code 4002. A terminal closes after 30 minutes with no bytes in either direction.
- **Audit:** the machine's activity log gets "Terminal opened" and "Terminal closed (duration)". Keystrokes and output are never logged or stored.

## Review Focus

1. A device token, or a web login whose password is more than 10 minutes old, cannot get a ticket without the password (Task 2).
2. A ticket is used twice, used for another machine, or used after 60 s: refused (Task 2).
3. A fifth concurrent terminal: refused with 4002; the other four keep working (Task 1).
4. The shell exits (`exit`) and the websocket closes cleanly; the browser closes the tab and the SSH session closes too, leaving no goroutine leak (Task 1).
5. Oversized or malformed control messages (huge cols, bad JSON) never crash the bridge or resize past the limits (Task 1).

---

### Task 1: `internal/terminal` bridge

**Files:**
- Create: `core/internal/terminal/terminal.go`
- Test: `core/internal/terminal/terminal_test.go` (`//go:build !windows`)
- Modify: `core/go.mod`, `core/go.sum` (add `github.com/coder/websocket v1.8.15`)

**Interfaces:**
- Produces:
  ```go
  type Hooks struct { Opened func(); Closed func(d time.Duration, reason string) }
  type Manager struct { /* semaphore of 4, idle timeout */ }
  func NewManager(max int, idle time.Duration) *Manager           // production: NewManager(4, 30*time.Minute)
  var ErrBusy = errors.New("too many open terminals")
  // Serve runs one terminal: ws ↔ SSH session with PTY; returns when either side ends.
  func (m *Manager) Serve(ctx context.Context, ws *websocket.Conn, client *ssh.Client, cols, rows int, h Hooks) error
  ```
- [ ] **Step 1: Write the failing tests.** They use `sshtest` (pty + shell) and an `httptest` websocket server calling `Serve`:
  ```go
  func TestTerminalEchoAndExit(t *testing.T)          // send "echo hi-term\n" → receive bytes containing "hi-term"; send "exit\n" → close 1000; Hooks.Closed called once
  func TestTerminalResizeClamped(t *testing.T)        // {"type":"resize","cols":99999,"rows":5} → window-change sent with cols 500 (record in sshtest), no crash; bad JSON ignored
  func TestTerminalBusyFifth(t *testing.T)            // NewManager(4,…) with 4 open → 5th closes 4002; the 4 still echo (Review Focus 3)
  func TestTerminalIdleTimeout(t *testing.T)          // NewManager(4, 200*time.Millisecond) → close 4001
  func TestTerminalClientCloseEndsSession(t *testing.T) // browser closes → SSH session closed (sshtest reports channel closed) and Serve returns (Review Focus 4)
  ```
  `sshtest` may need to record "window-change" requests. Extend it minimally if so.
- [ ] **Step 2: Run** `cd core && go test ./internal/terminal/ -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Copy in both directions with bounded buffers (32 KiB), and reset the idle timer on every transfer.
- [ ] **Step 4: Run** `go test -race ./internal/terminal/ ./internal/sshx/... -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(terminal): websocket ↔ SSH PTY bridge with limits`.

### Task 2: Admin routes (ticket with password re-check, websocket)

**Files:**
- Create: `core/internal/admin/terminal.go`
- Modify: `core/internal/admin/session.go` (record when the password was last entered), `core/internal/admin/admin.go`, `core/internal/admin/openapi.json`, `core/cmd/goproxyd/main.go`
- Test: `core/internal/admin/terminal_test.go` (`//go:build !windows`)

**Interfaces:**
- Consumes:
  - Task 1 `terminal.Manager`
  - `machines.Service.Dial` and `Service` activity
  - `authWeb`
- Produces:
  - `sessionInfo` gains `passwordAt time.Time`. It is set when the session is created by a password login, and refreshed by a successful re-check.
  - `POST /api/machines/{id}/terminal-ticket`, behind `authWeb`:
    - Body: `{password?, cols?, rows?}`.
    - A web session older than 10 minutes without a password returns 401 `{"error":"password required"}`.
    - A wrong password returns 401 and counts toward the lockout.
    - On success it returns `{ticket}`, valid 60 s, single use, bound to the id and size.
    - The operator admin token needs no password.
  - `GET /api/machines/{id}/terminal?ticket=…`:
    - The ticket is the only credential, since browsers can't set headers on websockets.
    - It redeems the ticket, checks the machine id, then accepts the websocket.
    - It runs `machines.Dial`; a `*sshx.HostKeyError` closes with 4003, any other dial error with 4004.
    - Then it calls `Manager.Serve` with hooks that write the activity entries.
  - `admin.Options.Terminals *terminal.Manager`, built in `main.go` with `terminal.NewManager(4, 30*time.Minute)`.
- [ ] **Step 1: Write the failing tests:**
  ```go
  func TestTerminalTicketNeedsRecentPassword(t *testing.T)   // session with passwordAt 11 min ago → 401; with correct password → ticket (Review Focus 1)
  func TestTerminalTicketDeviceTokenForbidden(t *testing.T)  // 403
  func TestTerminalTicketSingleUseAndBound(t *testing.T)     // reuse → 401; other machine id → 401; after 61s (fake clock) → 401 (Review Focus 2)
  func TestTerminalEndToEnd(t *testing.T)                    // ticket → websocket → echo → exit; activity has opened/closed entries, no output text
  func TestTerminalHostKeyChangedCloses4003(t *testing.T)
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/admin/ -run Terminal -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Add both routes to `openapi.json`.
- [ ] **Step 4: Run** `cd .. && make check`. Expected: exit 0.
- [ ] **Step 5: Commit** `feat(admin): PC terminal with password re-check and one-time tickets`.

### Task 3: Web UI terminal

**Files:**
- Modify: `core/internal/web/web/index.html` (load `vendor/xterm/xterm.css`, `xterm.js`, `addon-fit.js`), `app.js`, `api.js`, `styles.css`
- Test: `core/internal/admin/webui_e2e_test.go` (extend)

**Interfaces:**
- Consumes: the Task 2 routes.
- Produces:
  - The PC page's "Terminal" placeholder becomes an **Open terminal** button.
  - When needed, the button asks for the admin password in a small dialog, then opens a full-width panel with xterm and a fit add-on.
  - The panel shows a status line: "Connected to user@host", and on close, "Closed: <reason>".
  - The panel has Reconnect, Close and Full screen buttons.
  - Resize events go out on fit (debounced 150 ms).
  - Close codes map to text:
    - 4001 "Closed after 30 minutes idle"
    - 4002 "Too many terminals open (4 max)"
    - 4003 "This PC's identity changed"
    - 4004 "Couldn't connect"
  - Phone width: the panel fills the screen. A row of keys (Esc, Tab, Ctrl, ↑, ↓) sends the matching bytes.
- [ ] **Step 1:** Extend the e2e test: the button exists on a PC page; the password dialog appears when the API returns 401 "password required". Run it. Expected: FAIL.
- [ ] **Step 2:** Implement.
- [ ] **Step 3: Run** `make check`. Expected: exit 0.
- [ ] **Step 4: Commit** `feat(web): PC terminal`.

### Task 4: Docs

- [ ] **Step 1:** Update:
  - `docs/runbook.md` (terminal: how to open it, the password re-check, limits)
  - `docs/API.md` (the terminal routes; web login only)
  - `SECURITY.md` (terminal access model, no keystroke logging)
  - `AGENTS.md` (`internal/terminal` in the layout)
  - `CHANGELOG.md`

  Then run `make check`. Expected: exit 0.
- [ ] **Step 2: Commit** `docs: PC terminal`.
