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
    eventSource: null,
    // opencode settings (GET /api/settings → opencode). The state snapshot does
    // not carry them, so refresh() fetches them on structural updates.
    opencode: {},
    // onSignin is set by app.js: it shows the toast for a new opencode sign-in.
    onSignin: function () {},
    // onMachine is set by app.js: a Remote PC changed (machine.updated).
    onMachine: null,
    // onMachineJob is set by app.js: a Remote PC job changed (machine.job).
    onMachineJob: null
  };

  // --- pub/sub ---
  // Listeners receive the update kind: 'full' (structural change — navigation,
  // config/route/model changes, resync) requires a full re-render; 'live'
  // (requests/quota/account-state deltas) only needs an in-place patch.
  state.onState = function (fn) {
    state.listeners.push(fn);
    if (state.data) fn(state.data, 'full');
    return function () {
      var i = state.listeners.indexOf(fn);
      if (i >= 0) state.listeners.splice(i, 1);
    };
  };

  function emit(kind) {
    state.listeners.forEach(function (fn) {
      try { fn(state.data, kind || 'full'); } catch (e) { /* a broken view must not kill the loop */ }
    });
  }

  // --- core reachability ---
  state.markUnreachable = function () {
    state.live = false;
    emit('full');
  };

  // --- fetch ---
  // refresh() GETs /api/state and replaces the snapshot. kind ('full'|'live')
  // tells listeners whether the update is structural or a live delta. A 401
  // is handled globally by api.js (shows login); a network error marks the
  // core unreachable but keeps the last good data.
  state.refresh = function (kind) {
    return api.get('/api/state').then(function (snap) {
      state.data = snap;
      state.live = true;
      if (kind === 'live') {
        emit('live');
        return snap;
      }
      // Structural update: refresh the opencode settings too (the Settings
      // card and the Models checkboxes read them). A failure keeps the last.
      return api.get('/api/settings', { quiet: true }).then(function (set) {
        state.opencode = (set && set.opencode) || {};
      }, function () {}).then(function () {
        emit(kind || 'full');
        return snap;
      });
    }).catch(function (err) {
      if (err && err.status !== 401) state.live = false;
      throw err;
    });
  };

  // refreshQuiet is refresh() for fire-and-forget background updates (SSE
  // handlers, post-mutation syncs): failures keep the last good data + mark
  // the core unreachable, and never become unhandled promise rejections.
  state.refreshQuiet = function (kind) {
    return state.refresh(kind).catch(function () {});
  };

  // --- SSE wiring ---
  // Debounce: events coalesce into one getState within a 300ms window. The
  // pending kind ratchets to 'full' if any coalesced event is structural.
  var pendingKind = null;
  function scheduleRefresh(kind) {
    if (kind === 'full') pendingKind = 'full';
    else if (pendingKind !== 'full') pendingKind = kind || 'live';
    if (state.debounceTimer) clearTimeout(state.debounceTimer);
    state.debounceTimer = setTimeout(function () {
      state.debounceTimer = null;
      var k = pendingKind;
      pendingKind = null;
      state.refreshQuiet(k);
    }, 300);
  }

  // notify toasts (throttled) — wired in by app.js so state.js stays UI-free.
  state.toast = function () {};

  // accountLabel resolves an account id to its display name for toasts.
  function accountLabel(id) {
    var list = (state.data && state.data.accounts) || [];
    for (var i = 0; i < list.length; i++) {
      if (list[i].id === id) return list[i].name || id || '?';
    }
    return id || '?';
  }

  // nextText is the "next: HH:MM" part of an account toast.
  function nextText(ev) {
    if (ev && ev.until) {
      var d = new Date(ev.until);
      if (isFinite(d.getTime())) return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
    }
    var msg = ev && ev.message ? String(ev.message) : '';
    var at = msg.indexOf('until ');
    if (at >= 0) return msg.slice(at + 6);
    return '';
  }

  function onEvent(type, raw) {
    var ev;
    try { ev = JSON.parse(raw); } catch (e) { ev = null; }

    if (type === 'state') {
      // Full snapshot event: replace (used on connect-resync). Guard against
      // a malformed frame — nulling the cache would wipe the last good data.
      if (!ev) return;
      state.data = ev;
      state.live = true;
      emit('full');
      return;
    }

    switch (type) {
      case 'machine.job':
        // A Remote PC job printed a line or ended: the PC page follows it (app.js).
        if (state.onMachineJob) state.onMachineJob(ev);
        break;
      case 'machine.updated':
        // A Remote PC changed (action or status check): the Remote PCs view
        // re-reads that PC itself (app.js). No full re-render here.
        if (state.onMachine) state.onMachine(ev);
        break;
      case 'opencode.signin.pending':
        // A new opencode sign-in waits for approval: toast it (app.js). The
        // approve view re-renders itself from the hook.
        if (ev) state.onSignin(ev);
        break;
      case 'request.active':
        if (state.onActive) state.onActive(ev);
        break;
      case 'notification':
        if (state.onNotification) state.onNotification(ev);
        break;
      case 'request.done':
        if (ev && ev.request) {
          var recs = (state.data && state.data.requests) || [];
          state.data = state.data || { requests: [] };
          state.data.requests = [ev.request].concat(recs).slice(0, 50);
          emit('live'); // in-place patch: prepend the row, no full re-render
        } else {
          scheduleRefresh('live');
        }
        break;
      case 'all.limited':
        state.toast('All accounts limited', 'error');
        scheduleRefresh('full');
        break;
      case 'cache.blocked':
        state.toast('GoProxy stopped a session: its prompt cache keeps missing. See the dashboard.', 'error');
        scheduleRefresh('full');
        break;
      case 'account.state':
        // Info toast on rate-limited / invalid transitions (avoid spamming:
        // only when the state actually changes). Errors are reserved for
        // all.limited, when nothing can serve.
        if (ev && ev.state && ev.state !== ev.prevState &&
            (ev.state === 'rate-limited' || ev.state === 'invalid')) {
          var name = accountLabel(ev.accountId);
          if (ev.state === 'invalid') {
            state.toast(name + ': account key rejected', 'info');
          } else {
            var next = nextText(ev);
            state.toast(name + ' limited' + (next ? ' \u00b7 next: ' + next : ''), 'info');
          }
        }
        scheduleRefresh('live');
        break;
      case 'quota.updated':
        scheduleRefresh('live');
        break;
      case 'route.changed':
      case 'config.changed':
      case 'models.refreshed':
      case 'group.changed':
        scheduleRefresh('full');
        break;
      default:
        scheduleRefresh('full');
    }
  }

  state.connect = function () {
    if (state.eventSource) state.eventSource.close();
    var failures = 0;
    state.eventSource = api.sse.connect('/api/events', onEvent, function (readyState) {
      state.sseReady = readyState;
      emit('live');
      // On (re)open: full refresh to resync after a disconnect gap.
      if (readyState === EventSource.OPEN) {
        failures = 0;
        state.refreshQuiet('full');
        return;
      }
      // A dead session token makes /api/events 401 forever and the native
      // EventSource just keeps retrying silently. After a few consecutive
      // failures, probe the session: invalid → surface the login screen
      // (onUnauthorized); core unreachable → keep the reconnecting pill.
      failures++;
      if (failures >= 3) {
        failures = 0;
        api.probeSession().then(function (r) {
          if (!r.valid && !r.unreachable) api.onUnauthorized();
        });
      }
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

  // groupById: the provider group with the given id (or null).
  state.groupById = function (id) {
    var groups = (state.data && state.data.groups) || [];
    for (var i = 0; i < groups.length; i++) {
      if (groups[i].id === id) return groups[i];
    }
    return null;
  };

  // groupsForModel: the provider groups whose model allow-list permits a
  // model (normalized match; unrestricted groups always match).
  state.groupsForModel = function (model) {
    var groups = (state.data && state.data.groups) || [];
    var norm = normalizeModel(model);
    return groups.filter(function (g) {
      if (!g.models || !g.models.length) return true;
      return g.models.some(function (m) { return normalizeModel(m) === norm; });
    });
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

  // --- per-account VPN helpers (T6) ---
  // vpnFor returns the VPN status entry for an account or provider id.
  state.vpnFor = function (id) {
    var m = state.data && state.data.vpn;
    if (!m) return null;
    return m[id] || null;
  };
  // vpnEgressIp returns egress IP string for an account id (or empty).
  state.vpnEgressIp = function (id) {
    var v = state.vpnFor(id);
    if (!v) return '';
    return v.egressIp || v.egressIP || '';
  };

  state.bareModel = bareModel;
  state.normalizeModel = normalizeModel;

  window.state = state;
  window.bareModel = bareModel;
  window.normalizeModel = normalizeModel;
})();
