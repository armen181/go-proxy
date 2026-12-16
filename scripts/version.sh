#!/usr/bin/env bash
# version.sh — print the version string every GoProxy build stamps into its
# binaries (-X main.Version=...). The only source of the number is the root
# VERSION file.
#
#   1.0.0              HEAD is the tag v1.0.0
#   1.0.0-dev+abc1234  any other commit (abc1234 = short HEAD)
#   1.0.0-dev          no git checkout (for example a source tarball)
#
# Usage: scripts/version.sh            (prints one line, exit 0)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

[[ -f "$ROOT/VERSION" ]] || { echo "version.sh: no VERSION file in $ROOT" >&2; exit 1; }
base="$(tr -d '[:space:]' < "$ROOT/VERSION")"
[[ "$base" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "version.sh: VERSION must be X.Y.Z, got '$base'" >&2; exit 1; }

if ! command -v git >/dev/null 2>&1 || ! git -C "$ROOT" rev-parse --verify -q HEAD >/dev/null 2>&1; then
  echo "$base-dev"
  exit 0
fi

if git -C "$ROOT" tag --points-at HEAD | grep -qx "v$base"; then
  echo "$base"
else
  echo "$base-dev+$(git -C "$ROOT" rev-parse --short HEAD)"
fi
