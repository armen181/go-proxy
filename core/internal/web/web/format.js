// GoProxy web UI — number/money/latency/countdown formatters and the quota
// level classifier. Pure functions, mirroring app/lib/core/format.dart +
// models.dart so the web UI renders identical output to the desktop app.
(function () {
  'use strict';

  // fmtMoney: $15, $2.00, $0.0028 (4 decimals below $0.01), em-dash for 0/NaN.
  // Keeps $2.50-style trailing zeros for typical prices.
  function fmtMoney(x) {
    var v = Number(x);
    if (!isFinite(v) || v === 0) return '\u2014';
    if (Math.abs(v) < 0.01) return '$' + v.toFixed(4).replace(/0+$/, '').replace(/\.$/, '');
    if (v < 10 && v % 1 !== 0) return '$' + v.toFixed(2);
    if (v % 1 === 0) return '$' + v.toFixed(0);
    return '$' + v.toFixed(2).replace(/\.00$/, '');
  }

  // fmtCompact: 1234 → "1.2K", 3_400_000 → "3.4M".
  function fmtCompact(n) {
    var v = Number(n);
    if (!isFinite(v)) return '\u2014';
    var abs = Math.abs(v);
    if (abs >= 1e9) return trim1(v / 1e9) + 'B';
    if (abs >= 1e6) return trim1(v / 1e6) + 'M';
    if (abs >= 1e3) return trim1(v / 1e3) + 'K';
    return String(Math.round(v));
  }

  function trim1(x) {
    var s = x.toFixed(1);
    return s.replace(/\.0$/, '');
  }

  // fmtTokens: "5.0K in / 2.1K out" (compact counts).
  function fmtTokens(t) {
    t = t || {};
    return fmtCompact(t.input || 0) + ' in / ' + fmtCompact(t.output || 0) + ' out';
  }

  // fmtLatency: "<1ms", "123ms", "2.1s".
  function fmtLatency(ms) {
    var v = Number(ms);
    if (!isFinite(v) || v < 0) return '\u2014';
    if (v < 1) return '<1ms';
    if (v < 1000) return Math.round(v) + 'ms';
    return (v / 1000).toFixed(1) + 's';
  }

  var DAY = 86400000;
  var HOUR = 3600000;
  var MIN = 60000;

  // fmtCountdown(iso) — rules from ARCHITECTURE.md §6.2:
  //   epoch-0/absent → "resets soon"; past → "resets now";
  //   < 1h → "resets in 40m"; < 24h → "resets in 2h 40m";
  //   < 7d → "resets Mon 00:00"; ≥ 7d → "resets in 9d".
  function fmtCountdown(iso, now) {
    if (!iso) return 'resets soon';
    var t = new Date(iso).getTime();
    if (!isFinite(t) || t <= 0) return 'resets soon';
    var n = now || Date.now();
    var diff = t - n;
    if (diff <= 0) return 'resets now';
    if (diff < MIN) return 'resets in <1m';
    if (diff < HOUR) return 'resets in ' + Math.floor(diff / MIN) + 'm';
    if (diff < DAY) {
      var h = Math.floor(diff / HOUR);
      var m = Math.floor((diff - h * HOUR) / MIN);
      return m === 0 ? 'resets in ' + h + 'h' : 'resets in ' + h + 'h ' + m + 'm';
    }
    if (diff < 7 * DAY) {
      var d = new Date(t);
      var wd = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'][d.getDay()];
      return 'resets ' + wd + ' ' + pad2(d.getHours()) + ':' + pad2(d.getMinutes());
    }
    return 'resets in ' + Math.floor(diff / DAY) + 'd';
  }

  function pad2(x) { return (x < 10 ? '0' : '') + x; }

  // fmtClock: a moment as "14:20"; with the day when it is not today ("Thu
  // 09:05"), and the date from a week ahead on. '' for no or the zero time.
  function fmtClock(iso, now) {
    var t = new Date(iso || NaN).getTime();
    if (!isFinite(t) || t <= 0) return '';
    var n = now || Date.now();
    var d = new Date(t);
    var hm = pad2(d.getHours()) + ':' + pad2(d.getMinutes());
    if (d.toDateString() === new Date(n).toDateString()) return hm;
    var day = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'][d.getDay()];
    if (Math.abs(t - n) >= 6 * DAY) {
      day += ' ' + d.getDate() + ' ' + ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'][d.getMonth()];
    }
    return day + ' ' + hm;
  }

  // fmtFullAt: when a usage window is full at the pace so far, '' when it is
  // full already or that is not expected before its reset.
  function fmtFullAt(w, now) {
    var t = Date.parse((w && w.fullAt) || '');
    return w && w.percent < 100 && t > (now || Date.now()) ? fmtClock(w.fullAt, now) : '';
  }

  // fmtPoolOut: when no account can serve any more, from /api/state
  // quotaForecast; '' when that is not expected, or with fewer than two
  // accounts in use (the account's own card says it then).
  function fmtPoolOut(forecast, accounts, now) {
    var n = now || Date.now();
    var f = forecast || {};
    var w = f.rolling || f.weekly || f.monthly || {};
    var used = (accounts || []).filter(function (a) { return a.enabled && !a.invalid; });
    if (used.length < 2 || !w.allOutAt || !(Date.parse(w.allOutUntil) > n)) return '';
    var until = fmtClock(w.allOutUntil, now);
    if (Date.parse(w.allOutAt) <= n) return 'All accounts are out until ' + until;
    return 'At this pace all accounts are out at about ' + fmtClock(w.allOutAt, now) + ', until ' + until;
  }

  // quotaLevel(percent, status) → 'low' | 'warn' | 'high':
  //   < 80 green · 80–98 amber · ≥98 or rate-limited red.
  function quotaLevel(percent, status) {
    var p = Number(percent) || 0;
    if (status === 'rate-limited' || p >= 98) return 'high';
    if (p >= 80) return 'warn';
    return 'low';
  }

  // windowLabel: "5-hour" | "Weekly" | "Monthly".
  function windowLabel(name) {
    if (name === 'rolling') return '5-hour';
    if (name === 'weekly') return 'Weekly';
    return 'Monthly';
  }

  // windowAllowance: built-in USD cap per window (OpenCode Go defaults).
  function windowAllowance(name) {
    if (name === 'rolling') return 12;
    if (name === 'weekly') return 30;
    return 60;
  }

  // effectiveAllowance(window, name): upstream-reported cap when present,
  // else the built-in default.
  function effectiveAllowance(win, name) {
    var a = Number(win && win.allowance) || 0;
    return a > 0 ? a : windowAllowance(name);
  }

  // dollarEstimate(window, name): "$X/$Y" from percent × effective
  // allowance, or null when percent ≤ 0 (no estimate possible).
  function dollarEstimate(win, name) {
    var p = Number(win && win.percent) || 0;
    if (p <= 0) return null;
    var allow = effectiveAllowance(win, name);
    return fmtMoney((p / 100) * allow) + '/' + fmtMoney(allow);
  }

  // fmtDateTime: "2026-12-23 00:07", all of it in local time; em-dash for none.
  function fmtDateTime(iso) {
    var d = new Date(iso || NaN);
    if (isNaN(d.getTime()) || d.getFullYear() < 1971) return '\u2014';
    var p = function (x) { return (x < 10 ? '0' : '') + x; };
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }

  // fmtSpeed: "68 tok/s", "3.5 tok/s", em-dash when it was not measured. GoProxy
  // measures it (output tokens from the first to the last token); nothing here
  // divides by a request's whole time.
  function fmtSpeed(tps) {
    var v = Number(tps);
    if (!isFinite(v) || v <= 0) return '\u2014';
    return (v < 10 ? trim1(v) : Math.round(v)) + ' tok/s';
  }

  // fmtFirstToken: the wait for the first token without the time on hold, ""
  // when there was none (no streaming).
  function fmtFirstToken(r) {
    var first = Number(r.firstTokenMs) || 0;
    return first > 0 ? fmtLatency(Math.max(0, first - (Number(r.pausedMs) || 0))) : '';
  }

  // fmtReply: speed and first token of a finished request, "68 tok/s \u00b7 1.2s".
  // Empty for a failed one.
  function fmtReply(r) {
    var code = Number(r.status) || 0;
    if (code < 200 || code >= 400) return '';
    var first = fmtFirstToken(r);
    return fmtSpeed(r.speedTps) + (first ? ' \u00b7 ' + first : '');
  }

  // fmtPrice: a price per 1M tokens, not rounded to cents: "$0.0028", "$0.435",
  // "$1.10", "$4". Unlike fmtMoney a zero is a price.
  function fmtPrice(x) {
    var v = Number(x) || 0;
    return '$' + (v % 1 === 0 ? String(v) : v.toFixed(4).replace(/0{1,2}$/, ''));
  }

  window.FMT = {
    price: fmtPrice,
    dateTime: fmtDateTime,
    speed: fmtSpeed,
    firstToken: fmtFirstToken,
    reply: fmtReply,
    money: fmtMoney,
    compact: fmtCompact,
    tokens: fmtTokens,
    latency: fmtLatency,
    countdown: fmtCountdown,
    clock: fmtClock,
    fullAt: fmtFullAt,
    poolOut: fmtPoolOut,
    quotaLevel: quotaLevel,
    windowLabel: windowLabel,
    windowAllowance: windowAllowance,
    effectiveAllowance: effectiveAllowance,
    dollarEstimate: dollarEstimate
  };
})();
