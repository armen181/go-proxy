# GoProxy in Docker

GoProxy runs as one container. All of its state (config, logins, usage, logs,
caches) is in one folder, `docker/data`, so a restart or an image update needs no
setup again. The container runs as user 1000, with a read-only root file system
and all Linux capabilities dropped.

Commands below run from the repository root. `docker/goproxy-docker.sh` works
from any directory too.

## PC (Linux, Windows with WSL2, or Mac)

1. Install Docker Engine (or Docker Desktop) with Compose v2.24 or newer.
2. Copy the settings file and set the first admin password:
   ```bash
   cp docker/.env.example docker/.env
   # edit docker/.env: GOPROXY_ADMIN_PASSWORD=<at least 8 characters>
   ```
3. Build and start:
   ```bash
   docker/goproxy-docker.sh build
   docker/goproxy-docker.sh up
   ```
4. Open `http://<this-machine-ip>:4881`, sign in as `admin` with that password.
   The proxy listens on port 4880. The proxy token (for opencode and other
   clients) is shown in **Settings**.

The password is read only on the first start, while `docker/data/admin-credentials.json`
does not exist. Change it later in the web UI, and clear the line in
`docker/.env` after the first start. Anyone on your LAN who can reach
port 4881 can try to sign in, so keep the password long and do not forward the
ports to the internet.

Without the script: `cd docker && docker compose up -d` (the image must already
be built, and `docker/data` must be owned by user 1000).

## ARM devices (arm64 and 32-bit ARM)

Load an image from a release, or build one on a PC. The ARM device does not
compile anything. Check the device with `uname -m`:

| `uname -m` | Release file | Platform for a build |
|---|---|---|
| `aarch64` | `goproxy_<version>_docker_arm64.tar.gz` | `linux/arm64` |
| `armv7l` | `goproxy_<version>_docker_armv7.tar.gz` | `linux/arm/v7` |
| `armv6l` | none; build it | `linux/arm/v6` |

With a release file start at step 3. The `docker` folder is in the Linux archive
of the release.

1. On the PC, write the image file (arm64 is the default):
   ```bash
   docker/goproxy-docker.sh export goproxy-arm64.tar --platform linux/arm64
   ```
   For arm/v7 use `--platform linux/arm/v7` and a different file name. The PC needs
   no ARM emulation for this. (Only the VPN variant does.)
2. Copy the tar file and the `docker` folder to the device, for example with `scp`
   (the `docker` folder holds `compose.yaml`, the script and `.env.example`; not
   `docker/data`).
3. On the device:
   ```bash
   docker load -i goproxy-arm64.tar       # from a release: goproxy_<version>_docker_arm64.tar.gz
   cp docker/.env.example docker/.env     # set GOPROXY_ADMIN_PASSWORD
   docker/goproxy-docker.sh up
   ```
4. Use `http://<device-ip>:4881`.

An SD card wears out with many writes. On a device that runs from one, turn on
**Settings → Low-write mode (SD card)**: writes then go to the disk every 30
minutes at most, and the request list and daemon log stay in memory (up to
200 MB, set there). Docker's own log is capped at 2 files of 1 MB. A USB SSD
is still the better home for `docker/data`. See `docs/runbook.md` section 4b.

## Moving an existing setup

1. Stop the old GoProxy: `./goproxy.sh stop`. Both use ports 4880 and 4881.
2. Copy the old files into the container folder. The default source is
   `~/.config/goproxy`:
   ```bash
   docker/goproxy-docker.sh import            # or: import /path/to/old/goproxy
   ```
   It copies `config.json`, `config-password`, `admin-credentials.json`, `admin-token`,
   `state.json`, `usage-ledger.json`, `sessions.json`, `requests.log` and
   `request_bodies.log`, sets mode 600 and owner 1000. It refuses when
   `docker/data/config.json` already exists.
3. Start: `docker/goproxy-docker.sh up`.

An encrypted `config.json` works too. GoProxy reads its password from
`docker/data/config-password`, the file that **Encrypt config** writes and
`import` copies. If you keep the password elsewhere, put it in `docker/.env` as
`GOPROXY_PASSWORD`.

## Updating

```bash
git pull
docker/goproxy-docker.sh build      # or export + load on the ARM device
docker/goproxy-docker.sh up         # recreates the container with the new image
```

Your data stays in `docker/data`. Check the new version with `logs`.

### Version in the image

`docker/goproxy-docker.sh build` and `export` pass `--build-arg VERSION=` from
`scripts/version.sh`, so the image reports `1.0.0` on the tag and
`1.0.0-dev+<commit>` elsewhere. A plain `docker build` (or `docker compose build`)
without the argument uses the root `VERSION` file, which gives `1.0.0` with no commit
suffix. Check it with `docker run --rm goproxy:local --version` (the entrypoint is
`goproxyd`, so `--version` prints `goproxyd <version> (linux/<arch>, go...)` and exits).

## Backup

The easy way is **Settings → Backup** in the web UI: one encrypted file, made while
GoProxy runs, or one every night (runbook section 4a8). The nightly files go to
`docker/data/backups`; another folder must be mounted into the container first.
**Restore a backup** in a new container brings everything back.

By hand: stop the container for a consistent copy, then archive the folder:

```bash
docker compose -f docker/compose.yaml down
tar czf goproxy-backup-$(date +%F).tar.gz -C docker data
docker/goproxy-docker.sh up
```

The archive contains tokens and password hashes. Keep it private, and copy it
off the SD card or the PC.

## Logs

```bash
docker/goproxy-docker.sh logs       # follow the daemon log (Ctrl+C to stop)
```

The same log is kept in memory and shown in the web UI. Docker keeps at most two
1 MB files for the container.

## VPN variant (risk)

Per-account VPN tunnels run as extra containers started by GoProxy. The
container then needs the Docker socket of the host:

1. Build the GoProxy image with VPN support on the host, from the repository:
   `docker/goproxy-docker.sh build --vpn`. GoProxy builds the tunnel image
   `goproxy-vpn` itself the first time a VPN starts (it needs the internet;
   about a minute), and again after an update that changes it.
2. Find the group of the socket: `stat -c %g /var/run/docker.sock`, and put it
   in `docker/.env` as `DOCKER_SOCK_GID`.
3. Start with `docker/goproxy-docker.sh up --vpn` (stop with `down --vpn`).

**Risk:** anyone who can control the container can start containers on the host,
and the Docker socket gives root on the host. Use this only if you need VPN
tunnels, and keep the web UI password strong. The VPN variant needs host
networking (the default), because the tunnel proxies listen on the host's
loopback.

## Bridge network variant

The default uses host networking, so GoProxy finds its own LAN address and
tells it to Remote PCs. The VPN variant needs it too. With a bridge network
(Docker Desktop on Mac or Windows, for example) you set that address yourself:

1. In `docker/compose.yaml`, replace `network_mode: host` with
   `ports: ["4880:4880", "4881:4881", "4882-4885:4882-4885"]` (4882 and up are
   for Open DSH on Remote PCs, one port per PC; leave them out if you do not use
   it).
2. In **Settings**, set the opencode address to
   `http://<LAN address of this machine>:4880`. Without it GoProxy would give
   Remote PCs the container's inner address, which they cannot reach.
3. Start again with `docker/goproxy-docker.sh up`.

The VPN variant does not work in this mode.
