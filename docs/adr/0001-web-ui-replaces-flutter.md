# ADR 0001: The embedded web UI replaces the Flutter desktop app

- **Status:** accepted (implemented in commit `2cc4c3a`, 2026-08-25: "web-only + optional tray")
- **Source:** the original investigation, `WEB_UI.md` (deleted in this change; see git history).

## Context

GoProxy started as a Flutter desktop app that spawned the Go daemon (`goproxyd`)
as a sidecar and talked to it over `127.0.0.1:4881`. Maintaining two UIs,
a Flutter build and a sidecar lifecycle cost more than it returned. The daemon
already serves a REST and SSE admin API, so a browser UI can reach the same
data without a second process.

## Decision

- The daemon serves the admin UI itself. The SPA is vanilla JavaScript embedded
  with `go:embed` from `core/internal/web/web/` and served from the admin
  listener (`/`).
- The UI and the API share one listener (default `127.0.0.1:4881`, configurable
  through `settings.adminBind` and `settings.adminPort`).
- A small optional tray app (`core/cmd/goproxy-tray`) provides a status icon and
  push-to-talk dictation. It is not required to run the proxy.
- The Flutter app, its packaging and its sidecar handoff were removed.
  Packaging scripts that still mention Flutter are tracked separately (see
  `docs/runbook.md`, "Open items").

## Consequences

- Works on any browser, including phones. The layout has a mobile breakpoint.
- No `--admin-token` sidecar handoff over stdin is needed for the desktop
  case. Secrets come from files (`--admin-token-file`) or the
  `GOPROXY_ADMIN_TOKEN` environment variable.
- Browser clients need the cross-site and Host checks in `core/internal/netguard`
  (see `SECURITY.md`). SSE uses one-time stream tickets, not a token in the URL.
