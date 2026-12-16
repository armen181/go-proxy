# Remote PCs list: implementation plan (Part 2)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add Linux and macOS PCs by SSH, pin their host keys, install GoProxy's own key (a password is used once), check their state, and remove them, all from a new **Remote PCs** menu.

**Architecture:**
- New package `internal/sshx` holds:
  - GoProxy's ed25519 identity
  - the address check
  - host-key probing and pinning
  - `sh -s` script runs over an in-process `golang.org/x/crypto/ssh` client
  - an in-process test SSH server
- New package `internal/machines` holds the PC registry, persisted in `config.json` through `config.LiveConfig.Update`. It also holds in-memory status, an activity log, and the status-check script.
- The admin API and the web UI sit on top.

**Tech Stack:** Go 1.24, `golang.org/x/crypto/ssh` (already in go.mod at v0.33.0), vanilla JS web UI.

**Spec:** `docs/superpowers/specs/2026-12-16-remote-pcs-and-opencode-signin-design.md`, Part 2, plus the Constraints and Security notes.

## Global Constraints

- Branch `feature/remote-pcs`. Module `github.com/goproxy/goproxy-core`; run Go from `core/`. `make check` (repo root) must pass.
- **Allowed addresses:**
  - loopback (127/8, ::1)
  - private (`net.IP.IsPrivate`: 10/8, 172.16/12, 192.168/16, fc00::/7)
  - link-local unicast

  Every address a hostname resolves to must be allowed, and the dial goes to that checked IP, never the name again.
- **Remote scripts always run** with the SSH exec command `sh -s` and the script on stdin. The remote login shell (which may be fish) must not matter. Never build a remote command line from user input.
- **Secrets:** an SSH password is used for one install and never stored or logged. GoProxy's private key lives only in `config.json` (encrypted when GoProxy has a config password, the same as account keys). Never log keys, passwords or script output that could hold secrets. Log machine ids and exit codes.
- **Host keys:** nothing runs on a PC until its host key fingerprint (`ssh.FingerprintSHA256`) is confirmed. A changed key fails with a typed error until it is re-confirmed.
- **Timeouts:** connect 10 s; status script 15 s; install 30 s.
- **Tests must be hermetic.** Tests that start the in-process SSH server or run `sh` use `//go:build !windows`.
- JSON additions are `omitempty`; old `config.json` loads unchanged.

## Review Focus

1. A hostname that resolves to a public IP, or to a mix of private and public IPs, is refused, and nothing is dialled (Task 1).
2. A PC whose host key changed since confirmation: every action fails with the changed-key error until the new key is confirmed (Task 1, Task 2).
3. The password-once install: the password is not in the stored config, the activity log or any error message. A second install does not duplicate the `authorized_keys` line (Task 1, Task 2).
4. A remote login shell that is not POSIX: scripts still run, because they go through `sh -s` (Task 1).
5. Device (phone) admin tokens can list PCs and read status, but get 403 on add, confirm, install, check, edit and remove (Task 3).

---

### Task 1: `internal/sshx` (identity, address check, probe, dial, run, test server)

**Files:**
- Create: `core/internal/sshx/sshx.go`, `core/internal/sshx/address.go`
- Create: `core/internal/sshx/sshtest/server.go` (test helper package, `//go:build !windows`)
- Test: `core/internal/sshx/sshx_test.go`, `core/internal/sshx/address_test.go`

**Interfaces:**
- Produces:
  ```go
  // identity
  func GenerateIdentity(comment string) (privatePEM, authorizedLine string, err error) // ed25519, OpenSSH PEM; line "ssh-ed25519 AAAA… <comment>"
  func Signer(privatePEM string) (ssh.Signer, error)

  // address
  var ErrAddressNotAllowed = errors.New("address not allowed: only local-network or loopback addresses")
  type Resolver func(ctx context.Context, host string) ([]net.IP, error) // default net.DefaultResolver.LookupIP "ip"
  func CheckAddress(ctx context.Context, host string, resolve Resolver) (net.IP, error) // literal IPs too; all must pass; returns the first

  // host keys
  type HostKeyError struct { Fingerprint, AuthorizedKey string; Changed bool } // Error(): "host key not confirmed" / "host key changed"
  func ProbeHostKey(ctx context.Context, ip net.IP, port int) (fingerprint, authorizedKey string, err error)
      // handshake with a HostKeyCallback that captures the key and aborts; no auth attempted

  // client
  type Target struct { IP net.IP; Port int; User string; HostKey string /* authorized_keys format, pinned */ }
  type Result struct { Stdout, Stderr []byte; Exit int }
  type Client struct { /* wraps *ssh.Client */ }
  func Dial(ctx context.Context, t Target, auth ...ssh.AuthMethod) (*Client, error)
      // HostKey "" → *HostKeyError{Changed:false}; mismatch → *HostKeyError{Changed:true}
  func (c *Client) Run(ctx context.Context, script string) (Result, error) // exec "sh -s", script on stdin; ctx cancel closes the session
  func (c *Client) Close() error
  func (c *Client) Raw() *ssh.Client // for Part 3 (terminal)
  const InstallKeyScript = `...` // POSIX: mkdir -p ~/.ssh; chmod 700; touch authorized_keys; chmod 600; append the line read from a quoted heredoc only if not already present (grep -qxF)
  func InstallKeyScriptFor(authorizedLine string) string
  ```
  `sshtest`:
  ```go
  type Server struct { Addr string; HostKey ssh.PublicKey; Home, Bin string /* temp dirs */ }
  type Options struct { Password string; AuthorizedKeys []ssh.PublicKey; LoginShell string /* e.g. "fish-like": exec requests are run as sh -c <cmd> regardless; set to record */ }
  func Start(t *testing.T, o Options) *Server
  ```
  - Accepts password and public-key auth. On "exec", it runs the requested command through `/bin/sh -c` with `HOME=Home`, `PATH=Bin:/usr/bin:/bin`, piping stdin/stdout/stderr and returning the exit status.
  - Records every exec command string in `Server.Commands()`.
  - `RotateHostKey()` lets tests simulate a changed key.
  - Also accepts "pty-req"+"shell" by running `/bin/sh -i`, for Part 3.
- [ ] **Step 1: Write the failing tests**
  ```go
  func TestCheckAddressAllowsPrivateAndLoopback(t *testing.T) // 192.168.5.20, 10.0.0.2, 172.16.1.1, 127.0.0.1, ::1, fd00::1, fe80::1
  func TestCheckAddressRefusesPublic(t *testing.T)            // 8.8.8.8; name → [192.168.1.2, 1.1.1.1] refused (Review Focus 1)
  func TestGenerateIdentityRoundTrip(t *testing.T)            // Signer(pem).PublicKey() marshals to the line's key; comment kept
  func TestProbeAndPinnedDial(t *testing.T)                   // probe fp == ssh.FingerprintSHA256(server key); Dial with pinned key + password works; Run("echo hi") → "hi\n", Exit 0
  func TestDialUnknownHostKey(t *testing.T)                   // HostKey "" → *HostKeyError{Changed:false}
  func TestDialChangedHostKey(t *testing.T)                   // RotateHostKey → *HostKeyError{Changed:true} (Review Focus 2)
  func TestRunUsesShDashS(t *testing.T)                       // Server.Commands() == ["sh -s"]; script with POSIX syntax runs (Review Focus 4)
  func TestRunExitCodeAndStderr(t *testing.T)
  func TestRunContextCancel(t *testing.T)                     // "sleep 30" cancelled within 1s
  func TestInstallKeyScriptIdempotent(t *testing.T)           // run twice → authorized_keys has the line once; perms 700/600 (Review Focus 3)
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/sshx/... -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/sshx/... -count=1`. Expected: PASS. Also run `GOOS=windows go vet ./internal/sshx/...` and `GOOS=darwin go vet ./internal/sshx/...`. Expected: no errors.
- [ ] **Step 5: Commit** `feat(sshx): SSH identity, local-network address check, pinned host keys, sh -s runs`.

### Task 2: `internal/machines` (registry, status check, activity)

**Files:**
- Modify: `core/internal/config/config.go`: `Config.Machines`, `Config.SSHIdentity`
- Create: `core/internal/machines/machines.go`, `core/internal/machines/status.go`
- Test: `core/internal/machines/machines_test.go`, `core/internal/machines/status_test.go`

**Interfaces:**
- Consumes: Task 1 (`sshx.*`, `sshtest`).
- Produces (config):
  ```go
  type Machine struct {
      ID       string `json:"id"`
      Name     string `json:"name"`
      Host     string `json:"host"`               // as entered (IP or hostname)
      Port     int    `json:"port"`               // default 22
      User     string `json:"user"`
      HostKey  string `json:"hostKey,omitempty"`  // pinned, authorized_keys format; empty until confirmed
      AddedAt  string `json:"addedAt"`
  }
  type SSHIdentity struct {
      PrivateKeyPEM string `json:"privateKeyPEM"`
      PublicKey     string `json:"publicKey"` // authorized_keys line
  }
  // Config gains: Machines []Machine `json:"machines,omitempty"`; SSHIdentity *SSHIdentity `json:"sshIdentity,omitempty"`
  ```
- Produces (machines):
  ```go
  type Status struct {
      Online bool; Checked time.Time; Error string
      OS, Arch, OSVersion string
      OpencodePath, OpencodeVersion string
      OpencodeUntested bool // installed and version not 2.5.x
  }
  type Activity struct { Time time.Time; Action, Result, Detail string } // Detail: short, secrets never included
  type View struct { config.Machine; Fingerprint string; Confirmed bool; Status Status; PendingKey *sshx.HostKeyError }
  type Options struct {
      Live     *config.LiveConfig
      Save     func() error
      Resolve  sshx.Resolver          // nil = default
      Now      func() time.Time
      Comment  string                 // key comment, "goproxy@<hostname>"
  }
  func New(o Options) *Service
  func (s *Service) PublicKey() (string, error)                 // generates + persists the identity on first call
  func (s *Service) List() []View
  func (s *Service) Get(id string) (View, bool)
  func (s *Service) Add(ctx context.Context, name, host string, port int, user string) (View, error)
      // CheckAddress → ProbeHostKey → store with HostKey "" and PendingKey set; name required ≤64; user required
  func (s *Service) ConfirmHostKey(id, fingerprint string) error   // pins PendingKey if fingerprint matches; else error
  func (s *Service) InstallKey(ctx context.Context, id, password string) error // pinned dial with password → InstallKeyScriptFor → verify a key-auth dial works
  func (s *Service) Check(ctx context.Context, id string) Status  // key-auth dial; runs StatusScript; parses; stores in memory
  func (s *Service) Rename(id, name string) error
  func (s *Service) Remove(ctx context.Context, id string, removeKey bool) error // removeKey: runs a script deleting GoProxy's line (grep -vxF) before forgetting
  func (s *Service) Activity(id string) []Activity                 // newest first, last 200 per PC, in memory
  func (s *Service) Dial(ctx context.Context, id string) (*sshx.Client, error) // for Parts 3–4: pinned, key auth
  const StatusScript = `...`
  func ParseStatus(stdout []byte) Status
  ```
  - `StatusScript` (POSIX sh) prints `key=value` lines:
    - `os` = `uname -s`, `arch` = `uname -m`
    - `osversion` = `sw_vers -productVersion` on Darwin, else `PRETTY_NAME` from `/etc/os-release`
    - `opencode` = `command -v opencode`, falling back to `$HOME/.opencode/bin/opencode` if it is executable
    - `opencode_version` = `"$oc" --version` (first line; strip a leading `opencode ` or `v`)
  - `ParseStatus`: an unknown key is ignored; `OpencodeUntested` = a version is present and does not start with `2.5.`.
  - On a `*sshx.HostKeyError` with `Changed`, `Check` returns `Online:false` with `Error:"host key changed"` and sets `PendingKey`.
  - Every action appends an `Activity` entry: "Added", "Host key confirmed", "Key installed", "Checked", "Removed", or the failure text. A password must never appear in one.
  - Machine IDs come from 8 random bytes, hex-encoded.
- [ ] **Step 1: Write the failing tests** (sshtest server, temp HOME, a fake `opencode` script in `Bin` printing `2.5.1`):
  ```go
  func TestAddProbesAndNeedsConfirm(t *testing.T)            // Add → Confirmed false, PendingKey fingerprint == server fp; Check before confirm → error "host key not confirmed"
  func TestConfirmWrongFingerprintRejected(t *testing.T)
  func TestInstallKeyWithPasswordOnce(t *testing.T)          // InstallKey → Check works with key only (server started with no password after); config JSON and Activity contain no password (Review Focus 3)
  func TestCheckParsesStatus(t *testing.T)                   // OS/Arch/OpencodeVersion "2.5.1", Untested false
  func TestParseStatusUntestedVersion(t *testing.T)          // "2.6.0" → true; missing opencode → false and empty path
  func TestChangedHostKeyBlocksActions(t *testing.T)         // RotateHostKey → Check Online false "host key changed"; InstallKey/Remove(removeKey) error (Review Focus 2)
  func TestRemoveWithKeyRemoval(t *testing.T)                // authorized_keys no longer has GoProxy's line; machine gone from config
  func TestPublicKeyPersistedOnce(t *testing.T)              // two calls → same key; Save called once
  func TestAddRefusesPublicAddress(t *testing.T)              // fake resolver → public IP → ErrAddressNotAllowed; nothing stored
  func TestMachinesSurviveConfigReload(t *testing.T)
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/machines/ -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Persist through `Live.Update` and then `Save`.
- [ ] **Step 4: Run** `go test -race ./internal/machines/ ./internal/config/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(machines): remote PC registry, host-key confirm, key install, status check`.

### Task 3: Admin API

**Files:**
- Create: `core/internal/admin/machines.go`
- Modify: `core/internal/admin/admin.go` (routes, `Options.Machines *machines.Service`), `core/cmd/goproxyd/main.go`, `core/internal/admin/openapi.json`
- Test: `core/internal/admin/machines_api_test.go`

**Interfaces:**
- Consumes:
  - Task 2's `machines.Service`.
  - Part 1 Task 5's `authWeb` middleware, which lets the operator admin token and web sessions through and gives device tokens 403. If it isn't merged yet, stop and report.
- Produces:
  - `GET /api/machines` returns `{machines:[View…], publicKey}`. This is `auth`, so device tokens are allowed.
  - `GET /api/machines/{id}` returns `{machine: View, activity: [Activity…]}`. Also `auth`.
  - `POST /api/machines` `{name, host, port, user}` returns `{machine: View}`. A refused address is 400 `{"error":"address not allowed: …"}`. `authWeb`.
  - `POST /api/machines/{id}/hostkey` `{fingerprint}`. `authWeb`.
  - `POST /api/machines/{id}/install-key` `{password}`. The body is read once, the password is never logged, and the error text comes from fixed messages ("login failed", "host key changed", "timed out"). `authWeb`.
  - `POST /api/machines/{id}/check` returns `{status}`. `authWeb`.
  - `PATCH /api/machines/{id}` `{name}`. `authWeb`.
  - `DELETE /api/machines/{id}?removeKey=1`. `authWeb`.
  - `GET /api/machines/ssh-key` returns `{publicKey, command}`, where `command` = `mkdir -p ~/.ssh && chmod 700 ~/.ssh && echo '<line>' >> ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys`. `auth`.
  - SSE event `machine.updated` `{id}` after every action and status check.
  - `main.go` builds `machines.New` with `Comment: "goproxy@"+os.Hostname()`.
- [ ] **Step 1: Write the failing tests:**
  ```go
  func TestMachinesAPIAddConfirmInstallCheck(t *testing.T) // full flow against sshtest
  func TestMachinesAPIDeviceTokenReadOnly(t *testing.T)    // device token: GET ok; POST/PATCH/DELETE → 403 (Review Focus 5)
  func TestMachinesAPIRefusesPublicHost(t *testing.T)
  func TestInstallKeyErrorHasNoPassword(t *testing.T)      // wrong password → message has no password substring
  ```
- [ ] **Step 2: Run** `cd core && go test ./internal/admin/ -run Machines -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement.** Add the routes to `openapi.json`.
- [ ] **Step 4: Run** `cd .. && make check`. Expected: exit 0.
- [ ] **Step 5: Commit** `feat(admin): remote PCs API`.

### Task 4: Web UI, Remote PCs

**Files:**
- Modify: `core/internal/web/web/index.html` (nav entry "Remote PCs", `data-view="machines"`), `app.js`, `api.js`, `styles.css`
- Test: `core/internal/admin/webui_e2e_test.go` (extend, following its pattern)

**Interfaces:**
- Consumes: the Task 3 API and the `machine.updated` event.
- Produces:
  - **List view:**
    - columns: name; address (`user@host:port`); an Online/Offline/Not confirmed badge; OS and version; opencode version, with an "untested version" badge when it applies; last checked; a "Check now" button
    - while the view is visible, re-check every 60 s; stop when it is hidden
  - **"Add PC" dialog**, in steps:
    1. Details: name, host, port (default 22), user.
    2. Fingerprint: "Confirm this is the PC's key: SHA256:…", with Confirm and Cancel.
    3. Access, pick one:
       - "Use my SSH password once": a password field, then Install. The field is cleared right after the request.
       - "I'll add GoProxy's key myself": shows the command from `/api/machines/ssh-key`, a Copy button, then "Check now".
    4. Done: shows the status.
  - **PC page** (click a row), with sections:
    - Overview: status, OS, opencode, last check, Check now, Rename.
    - Activity: newest first.
    - Remove: a "Also remove GoProxy's key from the PC" tick, and a confirm dialog.

    Leave placeholders titled "opencode", "Web UI", "Usage" and "Terminal" with the text "Coming in a later update".
  - A changed host key shows a red banner: "This PC's identity changed. Confirm only if you reinstalled it." with the new fingerprint and a Confirm button.
  - Phone width: rows become cards (existing mobile rules).
- [ ] **Step 1:** Extend the e2e test: the nav shows Remote PCs; the list renders a stubbed machine; the add dialog posts to `/api/machines`. Run it. Expected: FAIL.
- [ ] **Step 2:** Implement.
- [ ] **Step 3: Run** `make check`. Expected: exit 0.
- [ ] **Step 4: Commit** `feat(web): Remote PCs list, add dialog, PC page`.

### Task 5: Docs

- [ ] **Step 1:** Write the following:
  - `docs/runbook.md` "Remote PCs":
    - adding a PC, the fingerprint check, the password-once versus copy-the-key choice, removing a PC;
    - requirements: sshd on the PC, a local-network address, `sh` present;
    - Linux and macOS only.
  - `docs/API.md`: the machines endpoints, marking which are read-only for device tokens.
  - `AGENTS.md`: add `internal/sshx` and `internal/machines` to the layout table, and `/api/machines*` to the admin route list.
  - `SECURITY.md`: GoProxy's SSH key and where it is stored, host-key pinning, the password-once rule, and that device tokens are read-only.
  - `CHANGELOG.md`: the user-visible lines.
- [ ] **Step 2: Run** `make check`. Expected: exit 0.
- [ ] **Step 3: Commit** `docs: remote PCs`.
