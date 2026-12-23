// Checks of the stylesheets that need no browser (run by scripts/check-web.sh).
const test = require('node:test')
const assert = require('node:assert')
const fs = require('node:fs')
const path = require('node:path')

const read = (f) => fs.readFileSync(path.join(__dirname, f), 'utf8')
const css = read('styles.css').replace(/\/\*[\s\S]*?\*\//g, '')
const DARK = 'html[data-theme="dark"] '

// rules returns the declarations of every rule for exactly this selector,
// merged in order.
function rules(selector) {
  const out = {}
  for (const m of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    if (!m[1].split(',').some((s) => s.trim() === selector.trim())) continue
    for (const d of m[2].split(';')) {
      const i = d.indexOf(':')
      if (i > 0) out[d.slice(0, i).trim()] = d.slice(i + 1).trim()
    }
  }
  return out
}

const dark = { ...rules(':root'), ...rules(DARK) }

// color is the value a rule gives in the dark theme, as [r, g, b, alpha].
function color(selector, prop) {
  const own = { ...rules(selector), ...rules(DARK + selector) }
  let v = selector.startsWith('--') ? dark[selector] : own[prop] || own[prop + '-color']
  assert.ok(v, selector + ' has no ' + prop)
  for (let m; (m = v.match(/^var\((--[\w-]+)(?:,\s*([^)]+))?\)$/));) v = dark[m[1]] || m[2]
  const hex = v.match(/^#([0-9a-f]{3}|[0-9a-f]{6})$/i)
  if (hex) {
    const h = hex[1].length === 3 ? hex[1].replace(/./g, '$&$&') : hex[1]
    return [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16)).concat(1)
  }
  const n = v.match(/^rgba?\(([^)]+)\)$/)
  assert.ok(n, selector + ': cannot read ' + v)
  return n[1].split(',').map(Number).concat(1).slice(0, 4)
}

const over = (a, b) => [0, 1, 2].map((i) => a[i] * a[3] + b[i] * (1 - a[3])).concat(1)
const lum = (c) => [0.2126, 0.7152, 0.0722].reduce((sum, k, i) => {
  const v = c[i] / 255
  return sum + k * (v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4)
}, 0)
const contrast = (a, b) => (Math.max(lum(a), lum(b)) + 0.05) / (Math.min(lum(a), lum(b)) + 0.05)

// Text needs 4.5:1, icons and chart bars 3:1 (WCAG AA). A row is the rule of
// the color, the property, the rule of its background ('' = its own) and the
// surface below.
test('the dark theme is readable', () => {
  const rows = [
    [4.5, '.prov-tag.oc', 'color', '--surface-2', '--surface'],
    [4.5, '.prov-tag.cc', 'color', '--surface-2', '--surface'],
    [4.5, '.prov-tag.od', 'color', '--surface-2', '--surface'],
    [4.5, '.md-note', 'color', '--surface-2', '--surface'],
    [4.5, '.md-none', 'color', '--surface-2', '--surface'],
    [4.5, '.btn-link', 'color', '--surface', '--surface'],
    [4.5, '.btn-link', 'color', '--surface-2', '--surface'],
    [4.5, '.btn-primary', 'color', '', '--surface'],
    [4.5, '.btn-danger', 'color', '', '--surface'],
    [4.5, '.btn-danger', 'color', '.btn-danger:hover', '--surface'],
    [4.5, '.term-keys .btn[aria-pressed="true"]', 'color', '', '--surface'],
    [4.5, '.notif-badge', 'color', '', '--surface'],
    [4.5, '.chip-amber', 'color', '', '--surface'],
    [3, '.peak-ic.peak-on', 'color', '', '--surface'],
    [3, '.bar-speed', 'fill', '--surface', '--surface'],
    [3, '.chart-legend .sw-speed', 'background', '--surface', '--surface'],
    [3, '.bar-fresh', 'fill', '--surface', '--surface'],
    [3, '.bar-cached', 'fill', '--surface', '--surface'],
    [3, '.bar-out', 'fill', '--surface', '--surface'],
    [3, '.bar-err', 'fill', '--surface', '--surface'],
  ]
  const bad = rows.map(([need, sel, prop, on, below]) => {
    const bg = over(color(on || sel, 'background'), color(below))
    const got = contrast(over(color(sel, prop), bg), bg)
    return got >= need ? '' : `${sel} on ${on || 'its background'}: ${got.toFixed(2)}, needs ${need}`
  }).filter(Boolean)
  assert.deepStrictEqual(bad, [])
})

// On a phone the settings cards are sorted under their headings with "order";
// a card without one lands above the first heading.
test('every settings card has its place on a phone', () => {
  const titles = [...read('app.js').matchAll(/settingsCard\('([^']+)'/g)].map((m) => m[1])
  assert.ok(titles.length > 10, 'no cards found')
  const mobile = read('mobile.css')
  const missing = titles.filter((t) => {
    if (t === 'Kill switch') return false // always first, see .kill-switch
    const key = 'set:' + t.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '')
    return !new RegExp('data-sec="' + key + '"\\] \\{ order: \\d+').test(mobile)
  })
  assert.deepStrictEqual(missing, [])
})
