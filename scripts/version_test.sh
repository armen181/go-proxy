#!/usr/bin/env bash
# Tests the rule in scripts/version.sh (run by `make check`).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fail=0

check() { # name want version commit tags
  local got
  got="$(bash "$ROOT/scripts/version.sh" --for "$3" "$4" "$5" 2>/dev/null || echo refused)"
  if [[ "$2" != "$got" ]]; then
    echo "version-test: $1: want '$2', got '$got'" >&2
    fail=1
  fi
}

check "no git"                   "1.0.0-dev"         1.0.0 ""      ""
check "commit without a tag"     "1.0.0-dev+abc1234" 1.0.0 abc1234 ""
check "commit with the tag"      "1.0.0"             1.0.0 abc1234 "v1.0.0"
check "the tag among others"     "1.0.0"             1.0.0 abc1234 $'nightly\nv1.0.0\nv1.0.0-rc1'
check "only a similar tag"       "1.0.0-dev+abc1234" 1.0.0 abc1234 $'v1.0.0-rc1\nv1x0.0'
check "the tag of an older one"  "1.0.1-dev+abc1234" 1.0.1 abc1234 "v1.0.0"
check "not a version"            "refused"           1.0   abc1234 ""

here="$(bash "$ROOT/scripts/version.sh")"
if [[ "$here" != "$(tr -d '[:space:]' < "$ROOT/VERSION")"* ]]; then
  echo "version-test: this checkout: '$here' does not start with the VERSION file" >&2
  fail=1
fi
[[ "$fail" == 0 ]] && echo "version-test: ok (this checkout: $here)"
exit "$fail"
