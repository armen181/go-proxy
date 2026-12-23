// Tests for the live-event handling in state.js (run by scripts/check-web.sh).
const test = require('node:test')
const assert = require('node:assert')
const fs = require('node:fs')
const path = require('node:path')
const vm = require('node:vm')

// load runs format.js and state.js with a fake event stream; fire delivers
// one event, toasts are what the page would show.
function load() {
  let onEvent, onStream
  const EventSource = { CONNECTING: 0, OPEN: 1, CLOSED: 2 }
  const page = { hidden: false, streams: 0, timers: [], probe: { valid: true }, session: 's', unreachable: 0, unauthorized: 0 }
  const listeners = {}
  const ctx = {
    EventSource, Date, JSON, Promise,
    setTimeout: (fn, ms) => page.timers.push({ fn, ms }), clearTimeout: (id) => { if (id) page.timers[id - 1] = null },
    document: { get hidden() { return page.hidden }, addEventListener: (type, fn) => { listeners[type] = fn } },
    api: {
      sse: { connect: (_url, fn, stream) => { onEvent = fn; onStream = stream; page.streams++; return { close: () => { page.streams-- } } } },
      get: () => Promise.resolve({}), getSession: () => page.session, probeSession: () => Promise.resolve(page.probe),
      onUnreachable: () => { page.unreachable++ }, onUnauthorized: () => { page.unauthorized++ },
    },
  }
  page.show = (visible) => { page.hidden = !visible; listeners.visibilitychange() }
  page.stream = (state) => onStream(state)
  ctx.window = ctx
  vm.createContext(ctx)
  for (const f of ['format.js', 'state.js']) {
    vm.runInContext(fs.readFileSync(path.join(__dirname, f), 'utf8'), ctx)
  }
  const toasts = []
  ctx.state.toast = (text) => toasts.push(text)
  ctx.state.data = { accounts: [{ id: 'a1', name: 'Work' }] }
  ctx.state.connect()
  return { fire: (type, ev) => onEvent(type, JSON.stringify(ev)), toasts, FMT: ctx.FMT, state: ctx.state, page }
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

test('an unreachable GoProxy redraws the pages once, not for every failed call', () => {
  const p = load()
  const kinds = []
  p.state.onState((_d, kind) => kinds.push(kind))
  kinds.length = 0
  p.state.markUnreachable()
  p.state.markUnreachable()
  assert.deepStrictEqual(kinds, ['full'])
  p.state.live = true
  p.state.markUnreachable()
  assert.strictEqual(kinds.length, 2)
})

test('a tab nobody looks at gives its event stream back after a minute', () => {
  const p = load()
  p.page.show(false)
  const timer = p.page.timers.at(-1)
  assert.strictEqual(timer.ms, 60000)
  assert.strictEqual(p.page.streams, 1)
  p.page.show(true) // back within the minute: nothing happens
  assert.strictEqual(p.page.timers.at(-1), null)
  assert.strictEqual(p.page.streams, 1)
  p.page.show(false)
  p.page.timers.at(-1).fn()
  assert.strictEqual(p.page.streams, 0)
  p.page.show(true)
  assert.strictEqual(p.page.streams, 1)
})

test('a hidden tab does not connect again after a logout', () => {
  const p = load()
  p.page.show(false)
  p.page.timers.at(-1).fn()
  p.page.session = ''
  p.page.show(true)
  assert.strictEqual(p.page.streams, 0)
})

test('a lost event stream says that GoProxy is unreachable, or asks for the login', async () => {
  for (const [probe, unreachable, unauthorized] of [
    [{ unreachable: true, valid: false }, 1, 0], [{ valid: false }, 0, 1], [{ valid: true }, 0, 0],
  ]) {
    const p = load()
    p.page.probe = probe
    for (let i = 0; i < 3; i++) p.page.stream(2)
    await new Promise((resolve) => setImmediate(resolve))
    assert.deepStrictEqual([p.page.unreachable, p.page.unauthorized], [unreachable, unauthorized])
  }
})
