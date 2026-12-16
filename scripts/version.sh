#!/usr/bin/env bash
# version.sh — print the version string every GoProxy build stamps into its
# binaries (-X main.Version=...). The only source of the number is the root
# VERSION file.
#
#   1.0.0              HEAD is the tag v1.0.0
#   1.0.0-dev+abc1234  any other commit (abc1234 = short HEAD)
#   1.0.0-dev          no git checkout (for example a source tarball)
#
# Usage: scripts/version.sh                         print the version of this checkout
#        scripts/version.sh --for VERSION COMMIT TAGS   the rule alone (for the test);
#                                                   COMMIT "" = no git, TAGS = tags at HEAD
set -euo pipefail

version_for() { # version commit tags
  [[ "$1" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "version.sh: VERSION must be X.Y.Z, got '$1'" >&2; return 1; }
  if [[ -z "$2" ]]; then
    echo "$1-dev"
  elif grep -qxF "v$1" <<<"$3"; then
    echo "$1"
  else
    echo "$1-dev+$2"
  fi
}

if [[ "${1:-}" == "--for" ]]; then
  [[ $# -eq 4 ]] || { echo "usage: version.sh --for VERSION COMMIT TAGS" >&2; exit 2; }
  version_for "$2" "$3" "$4"
  exit
fi

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
[[ -f "$ROOT/VERSION" ]] || { echo "version.sh: no VERSION file in $ROOT" >&2; exit 1; }
commit=""
tags=""
if command -v git >/dev/null 2>&1 && commit="$(git -C "$ROOT" rev-parse --short --verify -q HEAD 2>/dev/null)"; then
  tags="$(git -C "$ROOT" tag --points-at HEAD)"
fi
version_for "$(tr -d '[:space:]' < "$ROOT/VERSION")" "$commit" "$tags"
