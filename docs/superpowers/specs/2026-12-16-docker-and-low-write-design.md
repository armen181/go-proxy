# Docker image, low-write mode, standalone tray

Approved in conversation on 2026-12-16.

## Why
GoProxy should run as a container on a PC and on a Raspberry Pi. The Pi boots
from an SD card, which wears out when it is written often. Measured on the
live daemon: 244 MB in 12 minutes of work, 6 to 30 GB a day.

## Goals
- One image (linux amd64, arm64, arm/v7, arm/v6). All state in one volume; a
  restart needs no setup. Remote PCs work in full.
- Low-write mode, a switch in Settings (off by default, applies at once).
- Normal mode writes much less too.
- The tray is its own program: the daemon never starts it.

## Not goals
Publishing the image to a registry. Docker Desktop on Mac/Windows beyond a
documented `publicURL`. Changing the running systemd service.

## Approaches
- **Network:** host network (picked: Remote PCs need GoProxy's real LAN address,
  and VPN tunnels publish on the host's loopback) or a bridge with `publicURL`
  (documented, works without address detection).
- **Low-write:** switch each writer to memory or to a 30-minute interval
  (picked: survives a power cut with at most 30 minutes lost), or put the whole
  data dir on tmpfs and copy it back (a power cut loses config changes).
- **VPN:** Docker CLI and the host's socket in a separate image target (picked,
  opt-in: the socket equals root on the host) or OpenVPN inside the container
  (a second VPN implementation).

## Low-write mode
| Data | Normal | Low-write |
|---|---|---|
| config.json, credentials | at once | at once |
| usage totals (ledger, hourly rows) | every minute | every 30 min and on stop |
| state.json (quota, benches) | on change, at most once a minute | every 30 min and on stop |
| sessions.json | every 30 s when changed | on stop |
| requests.log | append | memory |
| request bodies | append, gzip | memory |
| retained tool results | files | memory |
| catalogs | when the content changed | only when no file exists yet |
| daemon log | stderr | memory; warnings and errors also to stderr |

- `settings.lowWrite = {"enabled": bool, "memoryMB": int}`; memoryMB 32 to 200,
  default 200: the total for everything kept in memory.
- Turning it on loads what the files hold; turning it off writes memory back.
- Hourly rows (hour, user, account, provider, model: requests, tokens, cost) are
  kept in both modes for 400 days. Statistics fill hours that the request
  list no longer covers from them, so totals survive a restart.
- The web UI shows the in-memory daemon log (Settings) in both modes.

## Container
- alpine, non-root (uid 1000), read-only root file system, `/data` volume, tmpfs
  `/tmp`. Docker's own log is capped (`local` driver, 2 x 1 MB).
- First start: `GOPROXY_ADMIN_PASSWORD` (from `.env`) becomes the admin
  password; later starts ignore it. With `GOPROXY_CONTAINER=1` a fresh config
  listens on all interfaces and gets a random `proxyToken` (shown in Settings).
- `docker/goproxy-docker.sh`: build, export (a file to load on the Pi), import
  (copies an existing `~/.config/goproxy` into the volume), up, down, logs.

## Tray
`goproxy-tray --url http://host:4881 [--token-file f]`. Started by the user or
by its own autostart entry. With a device token it shows desktop notifications
from `/api/events`. Push-to-talk stays. `trayEnabled` in old configs is accepted
and ignored.
