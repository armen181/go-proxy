#!/usr/bin/env bash
# Tests scripts/version.sh in throwaway repositories (run by `make check`).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="$ROOT/scripts/version.sh"
work="$(mktemp -d "${TMPDIR:-/tmp}/goproxy-version-test.XXXXXX")"
trap 'rm -rf "$work"' EXIT
fail=0

check() { # name want got
  if [[ "$2" == "$3" ]]; then
    echo "ok   $1: $3"
  else
    echo "FAIL $1: want '$2', got '$3'" >&2
    fail=1
  fi
}

mkdir -p "$work/nogit/scripts"
cp "$SCRIPT" "$work/nogit/scripts/"
echo 1.0.0 > "$work/nogit/VERSION"
check "no git" "1.0.0-dev" "$(bash "$work/nogit/scripts/version.sh")"

repo="$work/repo"
mkdir -p "$repo/scripts"
cp "$SCRIPT" "$repo/scripts/"
echo 1.0.0 > "$repo/VERSION"
git -C "$repo" init -q
git -C "$repo" add -A
GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid \
  git -C "$repo" commit -q -m init
short="$(git -C "$repo" rev-parse --short HEAD)"
check "untagged commit" "1.0.0-dev+$short" "$(bash "$repo/scripts/version.sh")"

git -C "$repo" tag v1.0.0
check "tag v1.0.0 at HEAD" "1.0.0" "$(bash "$repo/scripts/version.sh")"

echo 1.0.1 > "$repo/VERSION"
GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid \
  git -C "$repo" commit -q -am next
short="$(git -C "$repo" rev-parse --short HEAD)"
check "next commit, VERSION bumped" "1.0.1-dev+$short" "$(bash "$repo/scripts/version.sh")"

exit "$fail"
