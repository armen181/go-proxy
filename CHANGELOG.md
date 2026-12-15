# Changelog

Entries follow the phases of the hardening plan
(`docs/superpowers/plans/2026-12-14-goproxy-hardening-and-improvements.md`).
Commit subjects are the detailed record: `git log --oneline`.

## Unreleased

### Phase 0: foundation and the outage

- `make check` (gofmt check, vet, race tests) and hermetic tests: the admin
  tests use upstream fakes instead of the real OpenCode host.
- The OpenCode catalog decodes per entry. Object-shaped `modalities` no longer
  fail the whole `/v1/models` list.

### Phase 1: security

- Secrets are read from files, `LoadCredential` or environment variables, not
  argv. The committed admin token was removed.
- Proxy auth runs before the request body is parsed. Non-loopback binds need
  auth. A Host and Origin guard covers both listeners.
- Web login: no default password in code, a generated first-run password that
  must be changed, lockout by client address and username, one-time SSE tickets.
  `?token=` is no longer accepted in URLs.
- Settings, import, mirror, webhook and OpenVPN config validation. Import keeps
  device tokens.
- Prompt capture is off by default. Captured bodies are redacted, pruned on a
  schedule and purged when capture is turned off.
- VPN egress fails closed. Transports are cached and have timeouts.
- Config uses a versioned Argon2id envelope with authenticated header data.
  The data directory permission is checked.

### Phase 2: correctness

- Failover only uses eligible accounts. Client cancellation does not fail over.
- The context guard truncates without panicking. Sanitizer fixes are kept.
- Legacy provider paths work. Unknown paths return 404. Methods are honoured.
- Streams report truncation and cap line sizes. Muse-spark replies are translated
  back to chat format with usage. Command Code tool-call indexes are correct.
- Usage is read from large, tiny and Anthropic streaming replies.
- Quota and rate-limit responses are told apart. Local window expiry and named
  benches survive restarts.
- Open-Design errors are classified. Keys are validated per key.
- Config saves are serialized and atomic, with a backup. Accounts without an id
  are kept.
- Request-log rings are atomic and repair torn tails. A durable daily usage
  ledger feeds budgets.
- Router and registry races are fixed. The poller is cancellable, parallel and
  uses the live interval. The mirror runs asynchronously.
- Tray: PCM alignment, map and settings races, command timeouts.
- Tool-result aging runs without retention settings.

### Phase 3: catalog-derived model facts

- Typed catalogs with stale-on-error caching and persistence for every provider.
- A facts registry (`core/internal/config/model_facts.go`) feeds protocol, vision,
  context and output limits.
- Prices come from the catalog, including peak and context tiers.
- Command Code converter keeps more request fields. Unknown fields are logged and
  dropped instead of failing the request.
- Open-Design: control-plane fixes, per-model plan gates fail over without
  flagging the account, and credit calibration in `core/internal/pricing`.

### Product changes (not in the hardening plan)

- Embedded web UI replaces the desktop app (`docs/adr/0001-web-ui-replaces-flutter.md`).
- Statistics: speed and first token, sessions, provider limits, failed requests.
- Sessions: pause in peak hours per session, a default for new sessions, compact
  idle cards.
- Mobile and tablet layout.
- Device API tokens and the OpenAPI description for a phone app
  (`docs/API.md`).

### Phase 4 and parts of Phase 5: not yet done

- Phase 4 (parse-once request envelope, provider `Backend` split, admin split)
  has not started.
- Task 35 (CI that can pass), Task 37 (dead code and lint), Task 38 (timing
  tests), Task 39 (ops hygiene: `goproxy.sh run` still rebuilds, no reference
  systemd unit) and Task 40 (coverage) are open.

### Docs and hygiene

- AGENTS.md and README.md rewritten to match the code. `SECURITY.md` added.
- Docs moved into `docs/` (`architecture.md`, `runbook.md`, `adr/`, `design/`,
  `archive/`). Credential literals removed from tracked docs. Git history still
  contains them (operator step).
