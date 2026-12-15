#!/usr/bin/env bash
# Documentation checks (run by `make docs-check` and `make check`):
#   1. AGENTS.md and README.md must not describe the removed Flutter app.
#   2. Every repo path quoted in AGENTS.md must exist.
#   3. If OLD_SECRET is set in the environment, no tracked file may contain it.
#      The literal is supplied by the operator and is never written to this script.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
fail=0

if grep -n 'app/lib\|Flutter' AGENTS.md README.md; then
  echo "docs-check: AGENTS.md or README.md still describes the Flutter app" >&2
  fail=1
fi

mapfile -t paths < <(grep -oE '`(core|docs|scripts|packaging)/[^` ]+`' AGENTS.md | tr -d '`' | sort -u)
for p in "${paths[@]}"; do
  if [[ ! -e "$p" ]]; then
    echo "docs-check: AGENTS.md cites a missing path: $p" >&2
    fail=1
  fi
done
echo "docs-check: ${#paths[@]} paths cited in AGENTS.md checked"

if [[ -n "${OLD_SECRET:-}" ]]; then
  if git grep -nIF -e "$OLD_SECRET" -- .; then
    echo "docs-check: the old credential literal is still in tracked files" >&2
    fail=1
  else
    echo "docs-check: no tracked file contains the old credential literal"
  fi
else
  echo "docs-check: literal scan skipped (set OLD_SECRET to enable)"
fi

exit "$fail"
