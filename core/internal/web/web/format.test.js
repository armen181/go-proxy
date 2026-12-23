// Pure formatter tests for the embedded web UI (run by scripts/check-web.sh).
const test = require('node:test')
const assert = require('node:assert')
const fs = require('node:fs')
const path = require('node:path')
const vm = require('node:vm')

const ctx = { window: {} }
vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'format.js'), 'utf8'), ctx)
const FMT = ctx.window.FMT

test('fmtMoney keeps small prices and trims trailing zeros', () => {
  assert.strictEqual(FMT.money(0), '\u2014')
  assert.strictEqual(FMT.money(15), '$15')
  assert.strictEqual(FMT.money(2.5), '$2.50')
  assert.strictEqual(FMT.money(0.0028), '$0.0028')
})

test('fmtPrice shows a price as published', () => {
  for (const [v, want] of [[0, '$0'], [0.0028, '$0.0028'], [0.435, '$0.435'], [0.5, '$0.50'], [1.1, '$1.10'], [4, '$4'], [undefined, '$0']]) {
    assert.strictEqual(FMT.price(v), want)
  }
})

test('fmtCompact rounds to short units', () => {
  assert.strictEqual(FMT.compact(1234), '1.2K')
  assert.strictEqual(FMT.compact(3400000), '3.4M')
  assert.strictEqual(FMT.compact(999), '999')
})

test('fmtLatency uses ms and seconds', () => {
  assert.strictEqual(FMT.latency(0.5), '<1ms')
  assert.strictEqual(FMT.latency(123), '123ms')
  assert.strictEqual(FMT.latency(2100), '2.1s')
})

test('quota levels match the documented thresholds', () => {
  assert.strictEqual(FMT.quotaLevel(10), 'low')
  assert.strictEqual(FMT.quotaLevel(80), 'warn')
  assert.strictEqual(FMT.quotaLevel(98), 'high')
  assert.strictEqual(FMT.quotaLevel(10, 'rate-limited'), 'high')
})

test('clock names the day only when it is not today', () => {
  const now = new Date(2026, 11, 23, 12, 0).getTime() // a Wednesday
  const at = (d, h, m) => new Date(2026, 11, d, h, m).toISOString()
  assert.strictEqual(FMT.clock(at(23, 14, 20), now), '14:20')
  assert.strictEqual(FMT.clock(at(24, 9, 5), now), 'Thu 09:05')
  // A week or more ahead the day name alone would point at the wrong week.
  assert.strictEqual(FMT.clock(at(30, 9, 5), now), 'Wed 30 Dec 09:05')
  for (const none of ['', undefined, 'soon', '0001-01-01T00:00:00Z']) assert.strictEqual(FMT.clock(none, now), '')
})

test('a window says when it fills only while that is ahead', () => {
  const now = new Date(2026, 11, 23, 12, 0).getTime()
  const at = (d, h) => new Date(2026, 11, d, h).toISOString()
  assert.strictEqual(FMT.fullAt({ percent: 60, fullAt: at(23, 14) }, now), '14:00')
  assert.strictEqual(FMT.fullAt({ percent: 60, fullAt: at(26, 14) }, now), 'Sat 14:00')
  assert.strictEqual(FMT.fullAt({ percent: 100, fullAt: at(23, 14) }, now), '') // it is full
  assert.strictEqual(FMT.fullAt({ percent: 60, fullAt: at(23, 11) }, now), '') // an old reading
  assert.strictEqual(FMT.fullAt({ percent: 60 }, now), '')
})

test('the pool line says when no account can serve, and until when', () => {
  const now = new Date(2026, 11, 23, 12, 0).getTime()
  const at = (d, h) => new Date(2026, 11, d, h).toISOString()
  const two = [{ enabled: true }, { enabled: true }]
  const f = (from, to) => ({ weekly: { allOutAt: from, allOutUntil: to } })
  assert.strictEqual(FMT.poolOut(f(at(23, 14), at(24, 9)), two, now),
    'At this pace all accounts are out at about 14:00, until Thu 09:00')
  assert.strictEqual(FMT.poolOut(f(at(23, 12), at(23, 16)), two, now), 'All accounts are out until 16:00')
  assert.strictEqual(FMT.poolOut(f(at(23, 9), at(23, 11)), two, now), '') // over
  assert.strictEqual(FMT.poolOut({ rolling: { percent: 40 } }, two, now), '')
  assert.strictEqual(FMT.poolOut(undefined, two, now), '')
  // One account: its own card says it.
  assert.strictEqual(FMT.poolOut(f(at(23, 14), at(24, 9)), [{ enabled: true }, { enabled: false }, { enabled: true, invalid: true }], now), '')
})

test('the speed of a reply comes from GoProxy, and is a dash when it was not measured', () => {
  assert.strictEqual(FMT.speed(68.4), '68 tok/s')
  assert.strictEqual(FMT.speed(3.46), '3.5 tok/s') // a slow model is not 3 or 4
  for (const none of [0, undefined, null, NaN, -1]) assert.strictEqual(FMT.speed(none), '\u2014')
  // The time on hold is not a slow first token.
  assert.strictEqual(FMT.reply({ status: 200, speedTps: 68.4, firstTokenMs: 3601200, pausedMs: 3600000, latencyMs: 9e6 }), '68 tok/s \u00b7 1.2s')
  // Too short to measure, and without streaming: never output over latency.
  assert.strictEqual(FMT.reply({ status: 200, firstTokenMs: 900, latencyMs: 1000, tokens: { output: 5 } }), '\u2014 \u00b7 900ms')
  assert.strictEqual(FMT.reply({ status: 200, latencyMs: 9000, tokens: { output: 900 } }), '\u2014')
  // A failed request has no speed at all.
  assert.strictEqual(FMT.reply({ status: 502, speedTps: 10, firstTokenMs: 5 }), '')
  assert.strictEqual(FMT.reply({}), '')
})

test('date and time are both local', () => {
  const tz = process.env.TZ
  process.env.TZ = 'Asia/Tokyo' // 9 hours ahead: just after midnight is still the day before in UTC
  try {
    assert.strictEqual(FMT.dateTime('2026-12-22T15:07:00Z'), '2026-12-23 00:07')
    assert.strictEqual(FMT.dateTime('2026-12-31T23:30:00Z'), '2027-01-01 08:30')
    assert.strictEqual(FMT.dateTime('0001-01-01T00:00:00Z'), '\u2014')
    assert.strictEqual(FMT.dateTime(''), '\u2014')
    assert.strictEqual(FMT.dateTime('nonsense'), '\u2014')
  } finally {
    if (tz === undefined) delete process.env.TZ
    else process.env.TZ = tz
  }
})
