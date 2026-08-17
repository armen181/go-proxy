# GoProxy app (goproxy_app)

Flutter desktop UI for GoProxy — the system-tray (clock icon) frontend for
the Go core daemon (`goproxyd`). Shows live per-account quotas, manages
accounts/routing/settings, and talks to the core over loopback REST + SSE.

See the repo root [README.md](../README.md) and [ARCHITECTURE.md](../ARCHITECTURE.md)
for the full picture.

## What it is

- Tray/clock icon with **state tinting** (green = ≥1 healthy account, amber =
  all healthy ≥ threshold, red = all rate-limited) and a right-click menu.
- Popup window (single instance) with 4 tabs: **Dashboard** (quota bars with
  reset countdowns + live request stream), **Accounts** (CRUD, drag-reorder,
  test button), **Routing** (model pinning chains), **Settings** (port,
  switch threshold, poll interval, autostart, pause-routing kill switch).
- Spawns the core as a **sidecar**: resolves `goproxyd` from
  `GOPROXY_CORE_BIN` env → next to the app executable → `../core/` (dev
  layout), hands it a fresh admin token via stdin, health-checks and
  crash-restarts with backoff. See `lib/core/sidecar_manager.dart`.

## Dependencies

- `tray_manager` — tray icon + menu (Win/mac/Linux)
- `window_manager` — frameless popup placement + single-instance focus
- `flutter_riverpod` — state management
- `dio` — admin REST API
- `intl` — countdown/date formatting
- `flutter_local_notifications` — desktop notifications on quota events

## Build & run

Requirements: Flutter ≥ 3.24 (desktop platforms enabled).

```bash
flutter pub get
flutter run -d linux    # or -d macos, -d windows
```

For a release build with the core embedded:

```bash
flutter build linux --release
cp ../core/goproxyd build/linux/x64/release/bundle/goproxyd   # sidecar
```

The packaging scripts (`packaging/linux/build-deb.sh`, etc.) do this
automatically — see the root README.

## Environment overrides (dev/CI)

| Variable | Effect |
|---|---|
| `GOPROXY_CORE_BIN` | path to the `goproxyd` binary to spawn (overrides all other resolution) |
| `GOPROXY_NO_TRAY=1` | run as a plain window instead of the tray popup (headless/CI) |
| `GOPROXY_SCREENSHOT_DIR=<dir>` | dev-only: capture each tab to PNGs after startup (headless verification) |

## Sidecar behavior

1. On start, generates a random admin session token and spawns
   `goproxyd --data-dir <per-platform config dir> --config <...>`,
   writing the token to the process stdin.
2. Waits for the core to report healthy (`/healthz` on the proxy port,
   falling back to authenticated `GET /api/state`).
3. If the core crashes or hangs, restarts it with exponential backoff
   (1s → 30s).
4. On app quit, sends SIGTERM (escalating to SIGKILL after 5s) for a graceful
   core shutdown.

Config lives at `~/.config/goproxy` (Linux), `~/Library/Application
Support/GoProxy` (macOS), `%APPDATA%\GoProxy` (Windows).
