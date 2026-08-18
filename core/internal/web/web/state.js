// GoProxy web UI — AppState cache + pub/sub + SSE handling. Mirrors the wire
// /api/state shape (settings, routing, accounts, requests, models, users,
// commandCatalog, modelProtocols, prices, modelCatalog, metricsPath, version,
// time). Views subscribe with onState(fn) and re-render idempotently.
(function () {
  'use strict';

  var state = {
    data: null,           // last full snapshot (kept across network failures)
    live: true,           // false → core unreachable (kept data shown)
    sseReady: EventSource ? EventSource.CONNECTING : 2,
    lastStateEvent: 0,
    listeners: [],
    debounceTimer: null,
    eventSource: null
  };

  // --- pub/sub ---
  state.onState = function (fn) {
    state.listeners.push(fn);
    if (state.data) fn(state.data);
    return function () {
      var i = state.listeners.indexOf(fn);
      if (i >= 0) state.listeners.splice(i, 1);
    };
  };

  function emit() {
    state.listeners.forEach(function (fn) {
      try { fn(state.data); } catch (e) { /* a broken view must not kill the loop */ }
    });
  }

  // --- core reachability ---
  state.markUnreachable = function () {
    state.live = false;
    emit();
  };

  // --- fetch ---
  // refresh() GETs /api/state and replaces the snapshot. A 401 is handled
  // globally by api.js (shows login); a network error marks the core
  // unreachable but keeps the last good data.
  state.refresh = function () {
    return api.get('/api/state').then(function (snap) {
      state.data = snap;
      state.live = true;
      emit();
      return snap;
    }).catch(function (err) {
      if (err && err.status !== 401) state.live = false;
      throw err;
    });
  };

  // --- SSE wiring ---
  // Debounce: quota.updated, account.state, route.changed, config.changed,
  // models.refreshed, all.limited and reconnect-resync coalesce into one
  // getState within a 300ms window.
  function scheduleRefresh() {
    if (state.debounceTimer) clearTimeout(state.debounceTimer);
    state.debounceTimer = setTimeout(function () {
      state.debounceTimer = null;
      state.refresh();
    }, 300);
  }

  // notify toasts (throttled) — wired in by app.js so state.js stays UI-free.
  state.toast = function () {};

  function onEvent(type, raw) {
    var ev;
    try { ev = JSON.parse(raw); } catch (e) { ev = null; }

    if (type === 'state') {
      // Full snapshot event: replace (used on connect-resync).
      state.data = ev;
      state.live = true;
      emit();
      return;
    }

    switch (type) {
      case 'request.done':
        if (ev && ev.request) {
          var recs = (state.data && state.data.requests) || [];
          state.data = state.data || { requests: [] };
          state.data.requests = [ev.request].concat(recs).slice(0, 50);
          emit();
        } else {
          scheduleRefresh();
        }
        break;
      case 'all.limited':
        state.toast('All accounts limited', 'error');
        scheduleRefresh();
        break;
      case 'account.state':
        // Toast on rate-limited / invalid transitions (avoid spamming:
        // only when the state actually changes).
        if (ev && ev.state && ev.state !== ev.prevState &&
            (ev.state === 'rate-limited' || ev.state === 'invalid')) {
          state.toast('GoProxy: account limited — ' + (ev.accountId || '?'), 'error');
        }
        scheduleRefresh();
        break;
      case 'quota.updated':
      case 'route.changed':
      case 'config.changed':
      case 'models.refreshed':
        scheduleRefresh();
        break;
      default:
        scheduleRefresh();
    }
  }

  state.connect = function () {
    if (state.eventSource) state.eventSource.close();
    state.eventSource = api.sse.connect('/api/events', onEvent, function (readyState) {
      state.sseReady = readyState;
      emit();
      // On (re)open: full refresh to resync after a disconnect gap.
      if (readyState === EventSource.OPEN) state.refresh();
    });
    state.sseReady = state.eventSource ? EventSource.CONNECTING : 2;
    return state.eventSource;
  };

  state.disconnect = function () {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
  };

  // --- helpers for views ---
  state.accountById = function (id) {
    var accs = (state.data && state.data.accounts) || [];
    for (var i = 0; i < accs.length; i++) {
      if (accs[i].id === id) return accs[i];
    }
    return null;
  };

  state.userById = function (id) {
    var users = (state.data && state.data.users) || [];
    for (var i = 0; i < users.length; i++) {
      if (users[i].id === id) return users[i];
    }
    return null;
  };

  // priceFor(model): the price row for a model id. For Command Code slugs
  // the GOAT catalog entry wins; otherwise the docs catalog's first tier,
  // then the flat price table.
  state.priceFor = function (model) {
    var d = state.data;
    if (!d) return null;
    var target = normalizeModel(model);
    var i;
    if (d.commandCatalog) {
      for (i = 0; i < d.commandCatalog.length; i++) {
        if (normalizeModel(d.commandCatalog[i].slug) === target) return d.commandCatalog[i];
      }
    }
    var mc = d.modelCatalog || {};
    if (mc[model] && mc[model].tiers && mc[model].tiers.length) return mc[model].tiers[0];
    return (d.prices && d.prices[model]) || null;
  };

  // bareModel: strips the vendor prefix (after the last "/").
  function bareModel(m) { return m.indexOf('/') < 0 ? m : m.slice(m.lastIndexOf('/') + 1); }

  // normalizeModel: bare + lowercase + strip non-alphanumerics — the
  // cross-provider identity used for Best Price joins.
  function normalizeModel(m) {
    return bareModel(String(m)).toLowerCase().replace(/[^a-z0-9]/g, '');
  }

  // accountQuotaWindow(account, name) → the QuotaWindow for a window name.
  state.quotaWindow = function (account, name) {
    if (!account || !account.quota || !account.quota[name]) {
      return { status: 'ok', percent: 0, resetsAt: '', allowance: 0 };
    }
    return account.quota[name];
  };

  // routingSummary(state) → the routing summary line (same wording as the
  // Flutter app): "Routes all un-pinned models (global order)" / "Pinned:
  // … · default: global order".
  state.routingSummary = function (d) {
    d = d || state.data;
    if (!d || !d.routing) return '';
    var r = d.routing;
    var rules = (r.rules || []).filter(function (x) { return x.model && x.model !== '*'; });
    if (!rules.length) return 'Routes all un-pinned models (global order)';
    var names = rules.map(function (x) { return bareModel(x.model); }).join(', ');
    var def = (r.preferred && state.accountById(r.preferred)) ? state.accountById(r.preferred).name : 'global order';
    return 'Pinned: ' + names + ' \u00b7 default: ' + def;
  };

  state.bareModel = bareModel;
  state.normalizeModel = normalizeModel;

  window.state = state;
  window.bareModel = bareModel;
  window.normalizeModel = normalizeModel;
})();
