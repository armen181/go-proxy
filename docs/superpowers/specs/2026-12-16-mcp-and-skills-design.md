# MCP server for Remote PCs, and current skill documents

Approved in conversation on 2026-12-16.

## Why
AI models should be able to work on the owner's Remote PCs. The skill documents
are out of date and the links to them fail from another device.

## Approaches
- **Hand out credentials** (rejected): GoProxy holds one SSH key that opens every
  PC. A tool result goes to the model's provider and into chat history.
- **GoProxy runs the commands** and, for real `ssh`/`scp`, **lets the client's own
  public key in for a limited time** (picked): no secret reaches a model.

## Rules
- `POST /mcp` on the proxy listener, MCP Streamable HTTP, stateless JSON replies.
  Off by default (404). Auth first: `Authorization: Bearer <MCP key>`, else 401.
- MCP keys are their own kind: `gpm_` + 32 random bytes (base64url), shown once,
  stored as SHA-256, each with a name and an explicit list of PCs. Proxy tokens,
  user tokens, device tokens and admin tokens do not work on `/mcp`, and an MCP key
  works nowhere else.
- Creating a key, changing its PCs and switching the server on need a web login
  with a password entered in the last 10 minutes (same rule as the terminal).
- Keys are never exported, and an import neither adds nor changes them.
- A PC a key may not use does not exist for that key: same answer as an unknown id.
- Every command and every grant is in the PC's activity list with the key's name.
  The command text (first 300 characters) is kept in memory only, is never logged,
  and is hidden from device tokens.
- Deleting a key, taking a PC from it, or switching the server off ends running
  commands and takes back temporary SSH access.

## Tools
| Tool | Input | Result |
|---|---|---|
| `list_pcs` | none | id, name, address, user, system, online, per allowed PC |
| `run_command` | `pc` (id or name), `command`, `timeout_seconds` (default 60, max 600) | exit code, stdout, stderr (each cut to 64 KB: start and end kept) |
| `get_ssh_access` | `pc`, `public_key` (ed25519, ecdsa, or rsa of 3072 bits or more), `minutes` (default 60, max 480) | host, port, user, a `known_hosts` line, the expiry, an example `ssh` command |

`run_command` runs as the PC's user through `sh -c`, with no input and no terminal, at
most 4 at a time. There is no sudo password.

`get_ssh_access` adds one line to `~/.ssh/authorized_keys`:
`restrict,pty,expiry-time="…" <type> <key> goproxy-mcp:<grant id>:<unix expiry>`. sshd
itself refuses it after the expiry, even when GoProxy is off. GoProxy removes
expired lines when it next connects to the PC. An open `ssh` session is not cut.

## Skill documents
Built from live settings: all three providers and the merged surface (each model
once, GoProxy picks the provider), real model ids from the current list, the auth
rule that really applies, opencode sign-in (`opencode auth login …`), Codex and Claude
Code setup, errors, and, when the MCP server is on, a second skill for Remote PCs.
They never tell an agent to read the admin token (today's text does).
Also served for skill discovery: `/.well-known/skills/index.json` with `files`, and
`/.well-known/skills/<name>/SKILL.md`. Links in the web UI use the host in the
address bar, and the model link opens the Models page.
