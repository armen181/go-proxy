# Docker, low-write mode, standalone tray: implementation plan

**Spec:** `docs/superpowers/specs/2026-12-16-docker-and-low-write-design.md`
(read it first). **Branch:** `feature/docker-low-write`.

## Global constraints
- Module `github.com/goproxy/goproxy-core`, run Go in `core/`. Follow AGENTS.md.
- Test first: watch the new test fail, then write the code. Race-clean.
- Old config.json, state.json, usage ledger, requests.log, request_bodies.log load
  unchanged. New JSON fields are `omitempty`.
- Never log keys, tokens, passwords, prompts, replies.
- No new Go dependency. Never touch `~/.config/goproxy`, a live service or its
  ports 4880/4881. Temp files only through `t.TempDir()` or inside the worktree.
- Run `gofmt`, `go vet` and the tests of the packages you changed. Commit.

## Wave 1 (independent)

### Task 1: store with a memory mode (`core/internal/store`)
Produces:
```go
// StorageMode says where the store keeps its data and how often it writes.
type StorageMode struct {
    LowWrite      bool
    RequestsBytes int64 // memory cap of the request list in low-write mode
    BodiesBytes   int64 // memory cap of captured bodies in low-write mode
}
func (s *Store) SetMode(m StorageMode) error // any time; safe with concurrent appends and reads
func (s *Store) SaveStateThrottled(snap StateSnapshot) error
func (s *Store) StartFlusher(ctx context.Context) // writes what is due; Close flushes everything
```
- `RequestLog` gets a memory backend behind the same methods. On: load the newest
  records that fit, close the file, leave it on disk. Off: atomically write the
  memory content to the file, go back to appending. Over the cap the oldest
  records go first, in amortized steps (never a copy per append).
- Bodies (and captured responses in the same ring) are stored gzip-compressed in
  both modes (new field, for example `requestGz`); old records still read back.
- Ledger: flush interval 60 s normal, 30 min low-write, always on Close. Drop the
  flush inside `Add`; the flusher does it.
- `SaveStateThrottled`: skip when nothing but `SavedAt` changed; at most once per
  60 s normal, 30 min low-write; the latest pending snapshot is written by the
  flusher and by Close. `SaveState` stays immediate.
- Tests: switch on/off under concurrent appends with `-race` and no lost record; no
  file in the data dir changes (size, mtime) across 1,000 appends in low-write
  mode; Close persists ledger and state; old body records readable.

### Task 2: the other writers (`aging`, `sessions`, `upstream`, new `logbuf`)
Produces:
```go
// aging
func (s *State) SetMemoryMode(on bool, maxBytes int64) // retained results in memory, oldest out first; off writes them back
// sessions
func (r *Registry) SetFlushInterval(d time.Duration)   // 0: only when stop closes. RunFlusher(stop, every) keeps working
// upstream catalog store
func SetCatalogLowWrite(on bool)                       // persist only when no file exists yet
// logbuf: the daemon log, in memory
func New(maxBytes int, out io.Writer) *Buffer          // io.Writer for log.SetOutput
func (b *Buffer) SetQuiet(on bool)                     // quiet: only lines with warning, WARN, error, fail, panic, fatal reach out
func (b *Buffer) Lines(n int) []string                 // newest last
```
- Catalogs in normal mode: write only when the bytes differ from the file.
- Tests: each behaviour above, `-race`.

### Task 5: standalone tray (`cmd/goproxy-tray`, `internal/tray`, `goproxy.sh`, packaging)
- Flags `--url` (default `http://localhost:4881`), `--token-file`, and the old
  `--admin-port` kept as an alias. Remove `internal/tray` and every use in
  `cmd/goproxyd/main.go` and `admin` (`OnSettingsChanged` goes if nothing else needs it).
  `settings.trayEnabled` still parses, does nothing, and is dropped from the
  Settings page.
- With a token: read `/api/events` (a one-time ticket as the web UI does; look at
  `api.js` and `admin`), reconnect with backoff, show notifications through the
  same notify code the daemon uses (`internal/notify`). The daemon keeps its own
  desktop notifications only where `notify-send` exists.
- `goproxy.sh tray [start|stop|autostart]`; packaging gets an autostart entry for
  the tray. Put the event client in a package without cgo so it can be tested.

### Task 6: container (`Dockerfile`, `docker/`, first start, VPN)
- `Dockerfile` at the repo root: build stage `--platform=$BUILDPLATFORM` with
  `CGO_ENABLED=0` and `TARGETARCH/TARGETVARIANT`; targets `core` (default) and `vpn` (adds
  docker-cli and docker-cli-buildx). `.dockerignore`. No secrets in layers.
- `docker/compose.yaml` (host network, read_only, tmpfs, `./data:/data`, cap_drop
  ALL, no-new-privileges, log driver `local` 1 MB x 2, restart unless-stopped),
  `docker/compose.vpn.yaml` (socket, `target: vpn`), `docker/.env.example`,
  `docker/goproxy-docker.sh` (build [--platform], export <file>, import [dir], up,
  down, logs). `import` refuses when the target already has a config.json, and
  copies only config, credentials, admin-token, state, ledger, sessions, logs.
- First start in Go: `GOPROXY_ADMIN_PASSWORD` or `GOPROXY_ADMIN_PASSWORD_FILE` creates
  admin-credentials.json when it does not exist (no must-change; at least 8
  characters, else a clear error). `GOPROXY_CONTAINER=1` and no config file yet:
  `adminBind` and `proxyBind` `0.0.0.0` and a random `proxyToken`.
- `internal/vpn/docker.go`: with `GOPROXY_CONTAINER=1` use `docker create`, `docker cp`,
  `docker start` in place of a bind mount, because the host cannot see `/data`.
- `docs/docker.md`: PC, Raspberry Pi, moving an existing setup, updating, backup,
  VPN and its risk, bridge network with `publicURL`.
- Tests: first start cases, VPN command lines with the fake runner.

## Wave 2 (after wave 1 is merged)

### Task 3: setting, wiring, UI
- `config.LowWriteSettings{Enabled bool; MemoryMB int}` at `settings.lowWrite`, validation
  32 to 200, `Budget()` splitting the total: requests 15% (at most 8 MB: every state
  read scans it), tool results 20%, response cache 15%, log 5% (at most 2 MB),
  bodies the rest.
- `main.go`: one `applyStorage(settings)` at start and after every settings change,
  calling `store.SetMode`, `aging.SetMemoryMode`, `sessions.SetFlushInterval` (30 s normal, 0
  low), `upstream.SetCatalogLowWrite`, `logbuf.SetQuiet`. `OnQuotaUpdated` uses
  `SaveStateThrottled`.
- `GET /api/logs?n=500` (web login and operator token; device tokens 403), OpenAPI.
- Settings page: card "Low-write mode" (switch, memory, what is kept and what is
  lost) and a "Log" card with refresh. Desktop and phone.

### Task 4: hourly totals in Statistics
- `store`: `usage-hours.jsonl`, append-only deltas per (hour, user, account, provider,
  model), written by the flusher, summed on load, compacted on start when over
  1 MB, 400 days. `func (s *Store) History() []RequestRecord`: the request list plus, for
  every hour, one row per key holding hourly total minus what the list has for
  that hour, with the new `RequestRecord.Count` (0 means 1).
- Totals, series, per user and per provider use `History()` and honour `Count`; speed,
  latency, sessions and failed lists keep using the request list.
- Test: 200 requests, low-write, restart from the data dir: totals by user and
  provider equal the originals; no hour is counted twice in normal mode.

## Review focus
1. Switching the mode while requests run. 2. Power cut (kill -9) in low-write mode:
config intact, at most 30 minutes of totals lost. 3. A volume from an older version.
4. First start without a password: a clear message. 5. A wrong clock on a Pi at boot
(no RTC): nothing is pruned as too old or dated in 1970.

## Validation (by the controller, not the subagents)
Image on amd64 with a real add-PC, terminal and setup check; arm64 and arm/v7 under
emulation; bytes written over an hour in both modes; restart and kill -9.
