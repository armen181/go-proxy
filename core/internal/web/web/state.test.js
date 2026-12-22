// Tests for the live-event handling in state.js (run by scripts/check-web.sh).
const test = require('node:test')
const assert = require('node:assert')
const fs = require('node:fs')
const path = require('node:path')
const vm = require('node:vm')

// load runs format.js and state.js with a fake event stream; fire delivers
// one event, toasts are what the page would show.
function load() {
  let onEvent
  const EventSource = { CONNECTING: 0, OPEN: 1 }
  const ctx = {
    EventSource, setTimeout: () => 0, clearTimeout: () => {}, Date, JSON, Promise,
    api: { sse: { connect: (_url, fn) => { onEvent = fn; return {} } }, get: () => Promise.resolve({}) },
  }
  ctx.window = ctx
  vm.createContext(ctx)
  for (const f of ['format.js', 'state.js']) {
    vm.runInContext(fs.readFileSync(path.join(__dirname, f), 'utf8'), ctx)
  }
  const toasts = []
  ctx.state.toast = (text) => toasts.push(text)
  ctx.state.data = { accounts: [{ id: 'a1', name: 'Work' }] }
  ctx.state.connect()
  return { fire: (type, ev) => onEvent(type, JSON.stringify(ev)), toasts, FMT: ctx.FMT, state: ctx.state }
}

const limited = { accountId: 'a1', state: 'rate-limited', prevState: 'ok' }

test('an account toast has no time when the return is not known', () => {
  const p = load()
  p.fire('account.state', limited)
  p.fire('account.state', { ...limited, until: '0001-01-01T00:00:00Z' })
  assert.deepStrictEqual(p.toasts, ['Work limited', 'Work limited'])
})

test('an account toast says when the account is back, with the day when not today', () => {
  const p = load()
  const later = new Date(Date.now() + 3 * 86400e3)
  p.fire('account.state', { ...limited, until: later.toISOString() })
  const day = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'][later.getDay()]
  assert.strictEqual(p.toasts[0], 'Work limited \u00b7 next: ' + p.FMT.clock(later.toISOString()))
  assert.ok(p.toasts[0].includes('next: ' + day + ' '), p.toasts[0])
})
