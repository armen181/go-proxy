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
does not exist. Change it later in the web UI. Anyone on your LAN who can reach
port 4881 can try to sign in, so keep the password long and do not forward the
ports to the internet.

Without the script: `cd docker && docker compose up -d` (the image must already
be built, and `docker/data` must be owned by user 1000).

## Raspberry Pi

Build on a PC, then load the image on the Pi. The Pi does not compile anything.

Which platform: a 64-bit Raspberry Pi OS (Pi 3, 4, 5, Zero 2 W) uses
`linux/arm64`. A 32-bit OS on a Pi 2, 3 or 4 uses `linux/arm/v7`. A Pi 1 or Zero
uses `linux/arm/v6`. Check with `uname -m`: `aarch64` means arm64, `armv7l` means
arm/v7, `armv6l` means arm/v6.

1. On the PC, write the image file (arm64 is the default):
   ```bash
   docker/goproxy-docker.sh export goproxy-arm64.tar --platform linux/arm64
   ```
   For arm/v7 use `--platform linux/arm/v7` and a different file name. Building
   for another CPU needs Docker's ARM emulation. If the build says `exec format
   error`, install it once with the command from Docker's documentation
   (`tonistiigi/binfmt`).
2. Copy the tar file and the `docker` folder to the Pi, for example with `scp`
   (the `docker` folder holds `compose.yaml`, the script and `.env.example`; not
   `docker/data`).
3. On the Pi:
   ```bash
   docker load -i goproxy-arm64.tar
   cp docker/.env.example docker/.env     # set GOPROXY_ADMIN_PASSWORD
   docker/goproxy-docker.sh up
   ```
4. Use `http://<pi-ip>:4881`.

The SD card wears out with many writes. GoProxy writes its state to
`docker/data`; keep logs small (Docker's log is capped at 2 files of 1 MB), and
put `docker/data` on a USB SSD if you can.

## Moving an existing setup

1. Stop the old GoProxy: `./goproxy.sh stop`. Both use ports 4880 and 4881.
2. Copy the old files into the container folder. The default source is
   `~/.config/goproxy`:
   ```bash
   docker/goproxy-docker.sh import            # or: import /path/to/old/goproxy
   ```
   It copies `config.json`, `admin-credentials.json`, `admin-token`,
   `state.json`, `usage-ledger.json`, `sessions.json`, `requests.log` and
   `request_bodies.log`, sets mode 600 and owner 1000. It refuses when
   `docker/data/config.json` already exists.
3. Start: `docker/goproxy-docker.sh up`.

An encrypted `config.json` (one that needs a password file) is not supported in
the container yet. Keep the setup in plain form for the container, or start the
native daemon as before.

## Updating

```bash
git pull
docker/goproxy-docker.sh build      # or export + load on the Pi
docker/goproxy-docker.sh up         # recreates the container with the new image
```

Your data stays in `docker/data`. Check the new version with `logs`.

## Backup

Stop the container for a consistent copy, then archive the folder:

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

1. Build the VPN image on the host, from the repository:
   `docker build -t goproxy-vpn core/internal/vpn`
2. Find the group of the socket: `stat -c %g /var/run/docker.sock`, and put it
   in `docker/.env` as `DOCKER_SOCK_GID`.
3. Start with `docker/goproxy-docker.sh up --vpn` (stop with `down --vpn`).

**Risk:** anyone who can control the container can start containers on the host,
and the Docker socket gives root on the host. Use this only if you need VPN
tunnels, and keep the web UI password strong. The VPN variant needs host
networking (the default), because the tunnel proxies listen on the host's
loopback.

## Bridge network variant

The default uses host networking. That is needed for Remote PCs (they must see
GoProxy's real LAN address) and for the VPN variant. If you do not need either,
use a bridge network:

1. In `docker/compose.yaml`, replace `network_mode: host` with
   `ports: ["4880:4880", "4881:4881"]`.
2. Set the addresses that clients use in **Settings**, for example the
   opencode public URL (`settings.opencode.publicURL`), so links and phone
   addresses are right. GoProxy does not need to detect the LAN address.
3. Start again with `docker/goproxy-docker.sh up`.

Remote PC features and the VPN variant do not work in this mode.
