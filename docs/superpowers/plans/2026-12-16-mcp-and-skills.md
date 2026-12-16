# MCP server and skill documents: implementation plan

**Spec:** `docs/superpowers/specs/2026-12-16-mcp-and-skills-design.md` (binding).
**Branch:** `feature/mcp-and-skills`.

## Global constraints
Follow AGENTS.md. Test first. Race-clean. No new dependency. New JSON fields are
`omitempty`; old configs load. Never log keys, commands or outputs. Tests use the fake
SSH server in `internal/sshx/sshtest` and `httptest`; nothing contacts ports 4880/4881,
`~/.config/goproxy`, a real PC or a provider. No live service is touched.

## Task 1: backend
Files: `internal/config` (types, clone, redaction, validation), `internal/machines/mcp.go`,
new package `internal/mcp`, `internal/proxy` (mount), `internal/admin/mcp.go`, `importexport.go`,
`cmd/goproxyd/main.go`, `openapi.json`, `docs/API.md`, `docs/runbook.md`, `SECURITY.md`.
```go
// config
type MCPKey struct { ID, Name, Hash, CreatedAt string; Machines []string } // Config.MCPKeys, omitempty
type MCPSettings struct { Enabled bool }                                  // Settings.MCP *MCPSettings, omitempty

// machines
type CommandResult struct { ExitCode int; Stdout, Stderr string; Truncated bool }
func (s *Service) RunCommand(ctx context.Context, id, by, command string, timeout time.Duration) (CommandResult, error)
type AccessGrant struct { ID, MachineID, Host string; Port int; User, KnownHosts string; Expires time.Time }
func (s *Service) GrantAccess(ctx context.Context, id, by, publicKey string, d time.Duration) (AccessGrant, error)
func (s *Service) RevokeAccess(by string, machineIDs ...string) // all PCs when none given; in the background

// mcp
type Deps struct {
    Enabled  func() bool
    Lookup   func(token string) (Caller, bool) // constant-time over SHA-256
    Machines *machines.Service
    Version  string
    Log      func(format string, args ...any)
}
type Caller struct { KeyID, Name string; Machines []string }
func NewHandler(d Deps) *Handler         // http.Handler for /mcp
func (h *Handler) EndCalls(keyID string, machineIDs ...string) // ends running calls; "" means all keys
```
Admin routes (all `authWeb`): `GET /api/mcp` → `{enabled, url, keys:[{id,name,machines,createdAt,lastUsed,active}]}`;
`PUT /api/mcp {enabled, password?}`; `POST /api/mcp/keys {name, machines, password?}` → 201
`{id, key}` (the only time the key is shown); `PATCH /api/mcp/keys/{id} {name?, machines?, password?}`;
`DELETE /api/mcp/keys/{id}`. `requireRecentPassword` guards PUT with `enabled:true`, POST, and PATCH that
adds a PC. Removing a PC from GoProxy removes it from every key. `lastUsed` lives in
memory (no disk writes).

Review focus: auth before anything else, also when off; key compare; a key used on
`/v1/*` and `/api/*` is refused; quoting of `command`; a public key with options, newlines
or a second line is refused; `authorized_keys` without a trailing newline, missing, or
not writable; clock and time zone of the PC for `expiry-time`; output that is not UTF-8;
a PC removed or a key deleted while a command runs; import and export boundary.

## Task 2: skill documents and links
Files: `internal/proxy/skills.go` (+tests), `internal/web/web/app.js` (status links only), docs.
Consumes: `s.opts.Live().Settings.MCP` (may not exist yet in your worktree: use a
`func() bool` option `MCPEnabled` on `proxy.Options`, nil means off).

## Task 3: web UI (after 1)
Settings card "AI access to Remote PCs (MCP)": switch, address, keys with their PCs,
create dialog (name, PCs, then the key once with copy buttons and ready snippets for
opencode, Claude Code and Codex), edit, delete, password dialog when asked. The PC page
shows who ran what. Phone layout, no inline styles.

## Validation (controller)
A real MCP client against a test GoProxy; the pc-b for `run_command`, `get_ssh_access`, expiry
and revocation; security review of the diff.
