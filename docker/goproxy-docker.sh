#!/usr/bin/env bash
# Run GoProxy in a container. Works from any directory.
#
# Usage:
#   goproxy-docker.sh build [--vpn] [--platform P]
#                                              build the image (default: this machine)
#   goproxy-docker.sh export <file> [--platform P]
#                                              build for P (default linux/arm64) and write a
#                                              tar for "docker load -i <file>" on another machine
#   goproxy-docker.sh import [dir]             copy an existing GoProxy setup (default
#                                              ~/.config/goproxy) into ./data; refuses if
#                                              data/config.json exists
#   goproxy-docker.sh up [--vpn]               start (creates ./data, needs docker/.env on first start)
#   goproxy-docker.sh down [--vpn]             stop and remove the container (./data is kept)
#   goproxy-docker.sh logs                     follow the daemon log
#
# Platforms: linux/amd64, linux/arm64, linux/arm/v7, linux/arm/v6.
set -euo pipefail
umask 077 # copied configs and tokens are never readable by others

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd -- "$SCRIPT_DIR/.." && pwd)"
DATA_DIR="$SCRIPT_DIR/data"
ENV_FILE="$SCRIPT_DIR/.env"
IMAGE="goproxy:local"
COMPOSE_FILE="$SCRIPT_DIR/compose.yaml"
COMPOSE_VPN_FILE="$SCRIPT_DIR/compose.vpn.yaml"
RUN_UID=1000
RUN_GID=1000

# Files copied by "import" (nothing else from the old setup is copied).
IMPORT_FILES=(
  config.json
  config-password
  admin-credentials.json
  admin-token
  state.json
  usage-ledger.json
  sessions.json
  requests.log
  request_bodies.log
)

usage() {
  cat <<'USAGE'
Usage: goproxy-docker.sh <command> [options]

Commands:
  build [--vpn] [--platform P]  build the image for this machine or for P
                                (--vpn: the variant with the Docker CLI)
  export <file> [--platform P]  build for P (default linux/arm64) and write a tar
                                for "docker load -i <file>" (ARM devices)
  import [dir]                  copy an existing setup (default ~/.config/goproxy)
                                into docker/data; stop the old GoProxy first
  up [--vpn]                    start GoProxy in the background
  down [--vpn]                  stop and remove the container; data is kept
  logs                          follow the container log
  help                          show this text

Platforms for --platform: linux/amd64, linux/arm64, linux/arm/v7, linux/arm/v6.
USAGE
}

die() {
  printf 'goproxy-docker: %s\n' "$*" >&2
  exit 1
}

info() {
  printf 'goproxy-docker: %s\n' "$*"
}

# The version stamped into the image: scripts/version.sh (VERSION file plus the
# commit when HEAD is not the tag). A plain `docker build` without this
# argument reads the VERSION file instead.
version_string() {
  "$ROOT_DIR/scripts/version.sh"
}

require_docker() {
  command -v docker >/dev/null 2>&1 || die "docker is not installed or not on PATH"
  docker compose version >/dev/null 2>&1 || die "docker compose (v2.24 or newer) is required"
}

# owner_1000 makes a path and everything below it owned by 1000:1000. It uses
# sudo only when the current user cannot change the owner.
owner_1000() {
  local target="$1"
  if chown -R "$RUN_UID:$RUN_GID" -- "$target" 2>/dev/null; then
    return 0
  fi
  info "changing the owner of $target to $RUN_UID:$RUN_GID needs sudo"
  sudo chown -R "$RUN_UID:$RUN_GID" -- "$target" || die "could not chown $target to $RUN_UID:$RUN_GID"
}

# ensure_data_dir creates ./data (mode 700, owned by the container user).
ensure_data_dir() {
  mkdir -p -- "$DATA_DIR"
  local owner
  owner="$(stat -c '%u' -- "$DATA_DIR")"
  if [[ "$owner" != "$RUN_UID" ]]; then
    owner_1000 "$DATA_DIR"
  fi
  chmod 700 -- "$DATA_DIR"
}

# require_first_password stops before a first start that cannot work: without
# a password the daemon exits, and Docker would restart it for ever.
require_first_password() {
  [[ ! -e "$DATA_DIR/admin-credentials.json" ]] || return 0
  # After the first start the folder belongs to user 1000; another user cannot
  # look inside, so ask the container's own check instead.
  [[ -r "$DATA_DIR" ]] || return 0
  local value=""
  if [[ -f "$ENV_FILE" ]]; then
    value="$(sed -n 's/^GOPROXY_ADMIN_PASSWORD=//p' -- "$ENV_FILE" | tail -n 1)"
  fi
  ((${#value} >= 8)) || die "first start: copy .env.example to $ENV_FILE and set GOPROXY_ADMIN_PASSWORD (at least 8 characters)"
}

parse_platform() {
  # Sets PLATFORM from "--platform P" in "$@"; the first argument is the default
  # ("" means this machine).
  PLATFORM="$1"
  shift
  while (($#)); do
    case "$1" in
      --platform)
        (($# >= 2)) || die "--platform needs a value"
        PLATFORM="$2"
        shift 2
        ;;
      *)
        die "unknown option: $1"
        ;;
    esac
  done
  case "$PLATFORM" in
    ""|linux/amd64|linux/arm64|linux/arm/v7|linux/arm/v6) ;;
    *) die "unsupported platform: $PLATFORM" ;;
  esac
}

cmd_build() {
  require_docker
  local target=core image="$IMAGE"
  if [[ "${1:-}" == "--vpn" ]]; then
    target=vpn image="goproxy:vpn"
    shift
  fi
  parse_platform "" "$@"
  local args=(build -t "$image" --target "$target" --build-arg "VERSION=$(version_string)")
  if [[ -n "$PLATFORM" ]]; then
    args+=(--platform "$PLATFORM")
  fi
  info "building $image${PLATFORM:+ for $PLATFORM}"
  docker "${args[@]}" "$ROOT_DIR"
}

cmd_export() {
  require_docker
  (($# >= 1)) || die "export needs an output file: export <file> [--platform P]"
  local out="$1"
  shift
  parse_platform "linux/arm64" "$@"
  [[ "$out" != -* ]] || die "output file name must not start with -"
  [[ ! -e "$out" ]] || die "$out already exists; choose another file name"
  info "building $IMAGE for $PLATFORM and writing $out"
  docker buildx build --platform "$PLATFORM" --target core -t "$IMAGE" \
    --build-arg "VERSION=$(version_string)" \
    --output "type=docker,dest=$out" "$ROOT_DIR"
  chmod 600 -- "$out"
  info "done. On the ARM device: docker load -i $(basename -- "$out")"
}

cmd_import() {
  local src="${1:-$HOME/.config/goproxy}"
  (($# <= 1)) || die "import takes at most one directory"
  [[ -d "$src" ]] || die "$src is not a directory"
  if [[ -e "$DATA_DIR/config.json" ]]; then
    die "$DATA_DIR/config.json already exists; refusing to overwrite an existing setup"
  fi
  local copied=0 name
  mkdir -p -- "$DATA_DIR"
  for name in "${IMPORT_FILES[@]}"; do
    if [[ -f "$src/$name" ]]; then
      cp -- "$src/$name" "$DATA_DIR/$name"
      chmod 600 -- "$DATA_DIR/$name"
      copied=$((copied + 1))
    fi
  done
  ((copied > 0)) || die "no GoProxy files found in $src"
  owner_1000 "$DATA_DIR"
  chmod 700 -- "$DATA_DIR"
  info "copied $copied file(s) from $src into $DATA_DIR (mode 600, owner $RUN_UID)"
  info "stop the old GoProxy first (goproxy.sh stop): both use ports 4880 and 4881"
  info "then start the container: goproxy-docker.sh up"
}

cmd_up() {
  require_docker
  local vpn=0
  while (($#)); do
    case "$1" in
      --vpn) vpn=1 ;;
      *) die "unknown option: $1" ;;
    esac
    shift
  done
  ensure_data_dir
  require_first_password
  local files=(-f "$COMPOSE_FILE")
  if ((vpn)); then
    files+=(-f "$COMPOSE_VPN_FILE")
  fi
  docker compose --project-directory "$SCRIPT_DIR" "${files[@]}" up -d
  info "started. Web UI on port 4881 of this machine (LAN address if the bind is 0.0.0.0)"
}

cmd_down() {
  require_docker
  local files=(-f "$COMPOSE_FILE")
  if [[ "${1:-}" == "--vpn" ]]; then
    files+=(-f "$COMPOSE_VPN_FILE")
  fi
  docker compose --project-directory "$SCRIPT_DIR" "${files[@]}" down
}

cmd_logs() {
  require_docker
  docker compose --project-directory "$SCRIPT_DIR" -f "$COMPOSE_FILE" logs -f --tail 200
}

main() {
  local cmd="${1:-help}"
  (($# == 0)) || shift
  case "$cmd" in
    build) cmd_build "$@" ;;
    export) cmd_export "$@" ;;
    import) cmd_import "$@" ;;
    up) cmd_up "$@" ;;
    down) cmd_down "$@" ;;
    logs) cmd_logs "$@" ;;
    help|-h|--help) usage ;;
    *) usage >&2; die "unknown command: $cmd" ;;
  esac
}

main "$@"
