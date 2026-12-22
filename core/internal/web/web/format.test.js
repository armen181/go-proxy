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
