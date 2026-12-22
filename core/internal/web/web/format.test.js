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
