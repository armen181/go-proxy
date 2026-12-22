#!/usr/bin/env bash
# Front-end safety net: syntax check every web JS file, catch duplicate
# top-level function declarations in app.js, and run the pure-helper tests.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
WEB="$ROOT/core/internal/web/web"
NODE=${NODE:-node}
if ! command -v "$NODE" >/dev/null 2>&1; then
  if [ -x "$HOME/.local/share/goproxy/dsh/node/bin/node" ]; then
    NODE="$HOME/.local/share/goproxy/dsh/node/bin/node"
  else
    echo "web-check: node not found, skipping JS checks" >&2
    exit 0
  fi
fi
for f in app.js api.js state.js format.js charts.js icons.js; do
  "$NODE" --check "$WEB/$f"
done
"$NODE" - "$WEB/app.js" <<'JS'
const fs = require('fs')
const src = fs.readFileSync(process.argv[2], 'utf8')
const seen = new Map()
const dups = new Set()
for (const m of src.matchAll(/^  function ([A-Za-z0-9_]+)\(/gm)) {
  const name = m[1]
  if (seen.has(name)) dups.add(name)
  seen.set(name, true)
}
if (dups.size) {
  console.error('duplicate top-level function(s) in app.js:', [...dups].join(', '))
  process.exit(1)
}
JS
if compgen -G "$WEB/*.test.js" >/dev/null; then
  "$NODE" --test "$WEB"/*.test.js
fi
