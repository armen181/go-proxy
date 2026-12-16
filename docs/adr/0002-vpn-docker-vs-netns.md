# ADR 0002: Per-account VPN egress through Docker containers, not network namespaces

- **Status:** accepted for the Docker path; the NetNS path is legacy.
- **Source:** `docs/archive/VPN_DOCKER_FACTORY_HANDOVER.md` (handover, archived) and
  `docs/design/VPN_PER_ACCOUNT_REQUIREMENTS.md`.

## Context

Each subscription account may need its own egress IP. The first attempt used
Linux network namespaces (`core/internal/vpn/netns.go`). It needed root or
capabilities on the host, changed routing for the whole process, and was hard
to clean up after crashes. Host traffic had to stay untouched.

## Decision

- Each enabled account with a VPN config runs in its own Docker container
  (`core/internal/vpn/Dockerfile`, `docker.go`, `entrypoint.sh`). The container
  runs OpenVPN and exposes a tinyproxy HTTP proxy.
- The daemon sends that account's upstream requests through the container's
  proxy. The host default route is never changed.
- Egress fails closed: when the account's tunnel is down, that account is skipped
  and its requests are not sent directly (`core/internal/proxy/route.go`).
- OVPN configs and auth files are written with mode 0600. Admin-supplied OVPN
  files that use directives which run commands or load code (`up`, `script-security`,
  `plugin`, and similar) are rejected (`ovpnBlockedDirectives` in `core/internal/config/config.go`).

## Consequences

- Needs a working Docker daemon. The daemon reports VPN status per account
  through `GET /api/vpn/status`.
- The NetNS code remains in the tree as legacy. Do not extend it.
- Each container publishes its tinyproxy port only on `127.0.0.1` (random host
  port). The proxy inside the container listens on all of the container's
  interfaces, so the loopback publish is the access boundary.
