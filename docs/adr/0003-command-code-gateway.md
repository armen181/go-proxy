# ADR 0003: Command Code is reached through its gateway and converted to OpenAI chat

- **Status:** accepted.
- **Source:** `docs/archive/COPY_CODEX_ROUTER.md` (archived), which compares GoProxy with the
  codex-router reference implementation.

## Context

Command Code accounts (`api.commandcode.ai`) do not expose an OpenAI-compatible
API. Inference goes through a gateway (`POST /alpha/generate`) that uses its
own envelope and an NDJSON response. Clients (opencode, Codex, Claude Code)
speak OpenAI chat, Responses or Anthropic Messages.

## Decision

- GoProxy converts the client request to the gateway envelope and converts the
  NDJSON stream back to OpenAI-style SSE, with usage and cached-token counts
  (`core/internal/upstream/convert.go`, `command.go`).
- Requests and responses use the same router, failover and quota code as
  OpenCode Go. Only the upstream client and the converter differ.
- Session and cache headers follow GoProxy's own approach (a stable
  `x-session-id` per session), not the reference implementation's.
- Ideas taken from the reference (streaming error handling, entitlement memory,
  tool-call indexes, non-streaming assembly) were implemented as separate fixes.
  Its response cache was not copied.
- Unknown request fields are dropped with a log line rather than failing the
  request.

## Consequences

- Command Code behaviour depends on gateway details that can change. The
  catalog is fetched live and cached with stale-on-error (see
  `docs/architecture.md`).
- Conversions are lossy for features the gateway does not have. Check the
  converter and its tests before assuming parity with OpenAI.
