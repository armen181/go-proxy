#!/usr/bin/env bash
# release.sh — build the release files for the version in VERSION into dist/.
#
#   scripts/release.sh [--no-docker] [--allow-dirty]
#
# Produces, in dist/ (gitignored):
#   goproxy_<v>_linux_amd64.tar.gz, _linux_arm64.tar.gz, _linux_armv7.tar.gz
#       static goproxyd (CGO off), goproxy.sh, README.md, SECURITY.md,
#       CHANGELOG.md, docs/, packaging/systemd/goproxy.service, and docker/
#       (compose files and script, to start the image below without the source)
#   goproxy_<v>_amd64.deb                  (packaging/linux/build-deb.sh)
#   goproxy_<v>_docker_{amd64,arm64,armv7}.tar.gz
#       image goproxy:local, the name docker/compose.yaml uses, for
#       `docker load -i` (docker buildx, one platform each);
#       skipped with a message when docker or buildx is missing, or with --no-docker
#   SHA256SUMS                              over all files above
#
# Options:
#   --no-docker    skip the Docker images (CI runs this way)
#   --allow-dirty  build with uncommitted changes (for tests only)
#
# It never pushes, tags or uploads. The last lines print the commands a person
# runs next. The version in the binaries is scripts/version.sh: 1.0.0 when HEAD
# is the tag v1.0.0, otherwise 1.0.0-dev+<commit>.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

log() { printf '\033[1;34m[release]\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m[release]\033[0m %s\n' "$*" >&2; }
die() { printf '\033[1;31m[release]\033[0m %s\n' "$*" >&2; exit 1; }

NO_DOCKER=0
ALLOW_DIRTY=0
for arg in "$@"; do
  case "$arg" in
    --no-docker) NO_DOCKER=1 ;;
    --allow-dirty) ALLOW_DIRTY=1 ;;
    -h|--help) sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "unknown option: $arg (see --help)" ;;
  esac
done

# --- guards ------------------------------------------------------------------
for tool in go tar gzip sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || die "required tool not found: $tool"
done
[[ -f VERSION ]] || die "no VERSION file in $ROOT"
VER="$(tr -d '[:space:]' < VERSION)"
[[ "$VER" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "VERSION must be X.Y.Z, got '$VER'"
TAG="v$VER"

if [[ "$ALLOW_DIRTY" == 0 ]]; then
  if [[ -n "$(git status --porcelain)" ]]; then
    die "uncommitted changes; commit them first (or pass --allow-dirty to test)"
  fi
fi

# CHANGELOG.md must have a section for this version: "## 1.0.0" or "## [1.0.0]".
ver_re="${VER//./\\.}"
grep -Eq "^## \[?${ver_re}\]?([[:space:]]|\$)" CHANGELOG.md \
  || die "CHANGELOG.md has no section for $VER (expected a heading like '## $VER')"
NOTES="docs/releases/$VER.md"
[[ -f "$NOTES" ]] || die "no release text: $NOTES"

BIN_VER="$(bash scripts/version.sh)"
TAGGED=0
if git tag --points-at HEAD 2>/dev/null | grep -qx "$TAG"; then TAGGED=1; fi
log "version $VER; binaries will say: $BIN_VER"
if [[ "$TAGGED" == 0 ]]; then
  warn "HEAD is not tagged $TAG, so the binaries say $BIN_VER. Tag first and run again for 1.0.0 binaries."
fi

# --- staging -----------------------------------------------------------------
DIST="$ROOT/dist"
mkdir -p "$DIST"
STAGE="$(mktemp -d "$DIST/.stage.XXXXXX")"
cleanup() { [[ -d "$STAGE" ]] && rm -r -- "$STAGE"; return 0; }
trap cleanup EXIT

produced=()
note() { produced+=("$1"); }

# --- Linux tarballs ----------------------------------------------------------
# name:GOARCH:GOARM (armv7 is GOARCH=arm, GOARM=7)
for spec in amd64:amd64:"" arm64:arm64:"" armv7:arm:7; do
  IFS=: read -r name goarch goarm <<<"$spec"
  dir="goproxy_${VER}_linux_${name}"
  sd="$STAGE/$dir"
  mkdir -p "$sd/packaging/systemd" "$sd/docs/releases" "$sd/docker"
  log "building goproxyd for linux/$name..."
  ( cd core && env CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" GOARM="$goarm" \
      go build -trimpath -ldflags "-s -w -X main.Version=$BIN_VER" -o "$sd/goproxyd" ./cmd/goproxyd )
  install -m 0755 goproxy.sh "$sd/goproxy.sh"
  install -m 0644 README.md SECURITY.md CHANGELOG.md "$sd/"
  install -m 0644 docs/docker.md docs/runbook.md docs/API.md "$sd/docs/"
  install -m 0644 "$NOTES" "$sd/docs/releases/"
  install -m 0644 docker/compose.yaml docker/compose.vpn.yaml docker/.env.example "$sd/docker/"
  install -m 0755 docker/goproxy-docker.sh "$sd/docker/"
  install -m 0644 packaging/systemd/goproxy.service "$sd/packaging/systemd/goproxy.service"
  tgz="goproxy_${VER}_linux_${name}.tar.gz"
  tar --owner=0 --group=0 --numeric-owner -C "$STAGE" -czf "$DIST/$tgz" "$dir"
  rm -r -- "$sd"
  note "$tgz"
done

# --- .deb (amd64) ------------------------------------------------------------
log "building the .deb (packaging/linux/build-deb.sh)..."
deb_log="$STAGE/deb.log"
if ! bash packaging/linux/build-deb.sh >"$deb_log" 2>&1; then
  cat "$deb_log" >&2
  die ".deb build failed (log above)"
fi
deb="goproxy_${VER}_amd64.deb"
install -m 0644 "packaging/linux/out/$deb" "$DIST/$deb"
note "$deb"

# --- Docker images -----------------------------------------------------------
if [[ "$NO_DOCKER" == 1 ]]; then
  log "docker images skipped (--no-docker)"
elif ! command -v docker >/dev/null 2>&1; then
  warn "docker is not installed: the Docker images are skipped"
elif ! docker buildx version >/dev/null 2>&1; then
  warn "docker buildx is not available: the Docker images are skipped"
elif ! docker info >/dev/null 2>&1; then
  warn "the docker daemon is not reachable: the Docker images are skipped"
else
  # name:platform
  for spec in amd64:linux/amd64 arm64:linux/arm64 armv7:linux/arm/v7; do
    IFS=: read -r name plat <<<"$spec"
    img="$STAGE/image-$name.tar"
    log "building the Docker image for $plat (docker buildx)..."
    docker buildx build --platform "$plat" --target core \
      --build-arg "VERSION=$BIN_VER" \
      -t goproxy:local \
      --output "type=docker,dest=$img" "$ROOT"
    tgz="goproxy_${VER}_docker_${name}.tar.gz"
    gzip -n -c "$img" > "$DIST/$tgz"
    rm -- "$img"
    note "$tgz"
  done
fi

# --- checksums and report ----------------------------------------------------
( cd "$DIST" && sha256sum -- "${produced[@]}" > SHA256SUMS )
note SHA256SUMS

log "built into $DIST:"
( cd "$DIST" && ls -lh -- "${produced[@]}" | awk '{printf "  %8s  %s\n", $5, $9}' )
log "dist/ total: $(du -sh "$DIST" | cut -f1)"
log "sha256 check: (cd dist && sha256sum -c SHA256SUMS)"

# --- next steps (printed, not run) -------------------------------------------
echo
echo "Next steps. This script did not tag, push or upload anything."
n=0
step() { n=$((n + 1)); printf '  %d. %s\n       %s\n' "$n" "$1" "$2"; }
if [[ "$TAGGED" == 0 ]]; then
  step "Tag the commit you built from:" "git tag -a $TAG -m \"GoProxy $VER\""
  step "Run this script again, so the binaries say $VER instead of $BIN_VER:" "scripts/release.sh"
fi
step "Push the tag:" "git push origin $TAG"
step "Publish the release (--draft lets you look at it first):" \
  "gh release create $TAG dist/goproxy_${VER}_* dist/SHA256SUMS --title \"GoProxy $VER\" --notes-file $NOTES --draft"
