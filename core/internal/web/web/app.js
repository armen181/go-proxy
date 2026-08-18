// GoProxy web UI — boot, hash router, view registry, event wiring, login/
// logout flow, toasts + modals. Plain script (no modules): load order is
// icons.js → format.js → charts.js → api.js → state.js → app.js.
(function () {
  'use strict';

  var $ = function (sel, root) { return (root || document).querySelector(sel); };
  var $$ = function (sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); };

  var loginScreen, appShell, viewEl, navItems, toastStack, modalRoot;

  // ------------------------------------------------------------------
  // Toasts
  // ------------------------------------------------------------------
  function toast(msg, type) {
    var t = type || 'info';
    var el = document.createElement('div');
    el.className = 'toast toast-' + t;
    el.innerHTML = icon(t === 'error' ? 'alert' : t === 'success' ? 'check' : 'bolt', 16) +
      '<span>' + escapeHtml(msg) + '</span>';
    toastStack.appendChild(el);
    setTimeout(function () {
      el.classList.add('toast-out');
      setTimeout(function () { el.remove(); }, 250);
    }, 4000);
  }

  // ------------------------------------------------------------------
  // Modal + confirm helpers
  // ------------------------------------------------------------------
  function openModal(title, bodyEl, opts) {
    opts = opts || {};
    var overlay = document.createElement('div');
    overlay.className = 'modal-backdrop';
    var box = document.createElement('div');
    box.className = 'modal';
    if (opts.width) box.style.width = opts.width;
    var header = document.createElement('div');
    header.className = 'modal-header';
    var h = document.createElement('h3');
    h.textContent = title;
    var closeBtn = document.createElement('button');
    closeBtn.className = 'icon-btn modal-close';
    closeBtn.innerHTML = icon('x', 18);
    closeBtn.setAttribute('aria-label', 'Close');
    header.appendChild(h);
    header.appendChild(closeBtn);
    var bodyWrap = document.createElement('div');
    bodyWrap.className = 'modal-body';
    bodyWrap.appendChild(bodyEl);
    var footer = null;
    if (opts.actions && opts.actions.length) {
      footer = document.createElement('div');
      footer.className = 'modal-footer';
      opts.actions.forEach(function (a) {
        var b = document.createElement('button');
        b.className = 'btn ' + (a.variant || '');
        b.textContent = a.label;
        b.addEventListener('click', function () {
          if (a.onClick && a.onClick() === false) return; // keep open
          closeModal();
        });
        footer.appendChild(b);
      });
    }
    box.appendChild(header);
    box.appendChild(bodyWrap);
    if (footer) box.appendChild(footer);
    overlay.appendChild(box);
    modalRoot.appendChild(overlay);

    function closeModal() { overlay.remove(); }
    closeBtn.addEventListener('click', closeModal);
    if (opts.dismissible !== false) {
      overlay.addEventListener('click', function (e) {
        if (e.target === overlay) closeModal();
      });
    }
    return { close: closeModal, overlay: overlay, body: bodyWrap };
  }

  function confirmDialog(msg, opts) {
    opts = opts || {};
    return new Promise(function (resolve) {
      var holder = document.createElement('div');
      var p = document.createElement('p');
      p.className = 'confirm-text';
      p.textContent = msg;
      holder.appendChild(p);
      openModal(opts.title || 'Confirm', holder, {
        dismissible: true,
        actions: [
          { label: 'Cancel', onClick: function () { resolve(false); } },
          {
            label: opts.confirmLabel || 'Confirm',
            variant: opts.danger ? 'btn-danger' : 'btn-primary',
            onClick: function () { resolve(true); }
          }
        ]
      });
    });
  }

  // ------------------------------------------------------------------
  // Router + views
  // ------------------------------------------------------------------
  var views = {};

  // Register a view: name, title, render(data) → sets innerHTML of #view.
  function registerView(name, render) { views[name] = render; }

  var CURRENT_VIEW = null;

  function currentRoute() {
    var h = location.hash.replace(/^#\/?/, '');
    if (!views[h]) return 'dashboard';
    return h;
  }

  function renderView() {
    var name = currentRoute();
    var render = views[name];
    if (!render) name = 'dashboard';
    CURRENT_VIEW = name;
    // The statistics auto-refresh timer only runs while the view is active.
    if (name !== 'statistics') stopStatsRefresh();
    navItems.forEach(function (item) {
      var active = item.getAttribute('data-view') === name;
      item.classList.toggle('active', active);
      item.setAttribute('aria-current', active ? 'page' : 'false');
    });
    viewEl.classList.remove('fadeUp');
    // Force reflow so the animation restarts on repeated navigations.
    void viewEl.offsetWidth;
    viewEl.classList.add('fadeUp');
    try {
      render(state.data);
    } catch (e) {
      viewEl.innerHTML = '<div class="error-state"><p>View error: ' + escapeHtml(String(e && e.message || e)) + '</p></div>';
    }
  }

  // ------------------------------------------------------------------
  // Topbar + nav state
  // ------------------------------------------------------------------
  function updateTopbar() {
    var d = state.data;
    var dot = $('#topbar .status-dot');
    var text = $('#topbar .status-text');
    var versionEl = $('#core-version');
    var livePill = $('#live-pill');

    if (!state.live) {
      dot.className = 'status-dot status-red';
      text.textContent = 'Core unreachable';
      versionEl.textContent = '';
    } else if (d) {
      if (d.routing && d.routing.paused) {
        dot.className = 'status-dot status-amber';
        text.textContent = 'Routing paused';
      } else {
        dot.className = 'status-dot status-green';
        text.textContent = 'Proxy running :' + (d.settings && d.settings.proxyPort || 4880);
      }
      versionEl.textContent = 'goproxyd ' + (d.version || '');
    } else {
      dot.className = 'status-dot status-red';
      text.textContent = 'Core unreachable';
      versionEl.textContent = '';
    }

    if (state.sseReady === 0 || state.sseReady === 1) {
      // CONNECTING (0) or OPEN (1): EventSource readyState.
      livePill.className = 'live-pill' + (state.sseReady === 0 ? ' live-reconnecting' : ' live-live');
      livePill.textContent = state.sseReady === 0 ? 'reconnecting\u2026' : 'live';
    } else {
      livePill.className = 'live-pill live-reconnecting';
      livePill.textContent = 'reconnecting\u2026';
    }

    // Nav core status.
    var coreDot = $('#nav-core .core-dot');
    var coreText = $('#nav-core .core-text');
    if (coreDot) {
      if (!state.live) {
        coreDot.className = 'core-dot core-red';
        coreText.textContent = 'core: unreachable';
      } else if (d && d.routing && d.routing.paused) {
        coreDot.className = 'core-dot core-amber';
        coreText.textContent = 'core: paused';
      } else {
        coreDot.className = 'core-dot core-green';
        coreText.textContent = 'core: live';
      }
    }
  }

  // ------------------------------------------------------------------
  // Login / logout flow
  // ------------------------------------------------------------------
  function showLogin() {
    appShell.hidden = true;
    loginScreen.hidden = false;
    $('#login-token').focus();
  }

  function showApp() {
    loginScreen.hidden = true;
    appShell.hidden = false;
    renderView();
    updateTopbar();
  }

  function doLogout() {
    var tok = api.getSession();
    api.clearSession();
    state.disconnect();
    if (tok) {
      api.post('/api/auth/logout', null, { quiet: true }).catch(function () {});
    }
    state.data = null;
    state.live = true;
    showLogin();
    toast('Signed out', 'info');
  }

  // 401 from any API call: session expired/invalid.
  function onUnauthorized() {
    api.clearSession();
    state.disconnect();
    state.data = null;
    showLogin();
    toast('Session expired \u2014 sign in again', 'error');
  }

  function onUnreachable() {
    state.markUnreachable();
    updateTopbar();
  }

  // ------------------------------------------------------------------
  // Boot
  // ------------------------------------------------------------------
  function boot() {
    loginScreen = $('#login-screen');
    appShell = $('#app-shell');
    viewEl = $('#view');
    navItems = $$('#nav-rail .nav-item[data-view]');
    toastStack = $('#toast-stack');
    modalRoot = $('#modal-root');

    // --- nav: click → hash ---
    navItems.forEach(function (item) {
      item.addEventListener('click', function () {
        location.hash = '#/' + item.getAttribute('data-view');
      });
    });

    // --- collapse toggle (localStorage) ---
    var rail = $('#nav-rail');
    var collapsed = localStorage.getItem('goproxy.rail.collapsed') === '1';
    if (collapsed) rail.classList.add('collapsed');
    $('#nav-collapse').addEventListener('click', function () {
      var now = rail.classList.toggle('collapsed');
      localStorage.setItem('goproxy.rail.collapsed', now ? '1' : '0');
    });

    // --- logout button ---
    $('#logout-btn').addEventListener('click', doLogout);

    // --- login form ---
    var form = $('#login-form');
    var err = $('#login-error');
    form.addEventListener('submit', function (e) {
      e.preventDefault();
      var tok = $('#login-token').value.trim();
      if (!tok) return;
      err.hidden = true;
      var btn = $('#login-submit');
      btn.classList.add('is-loading');
      btn.disabled = true;
      api.post('/api/auth/login', { token: tok }, { quiet: true }).then(function (res) {
        if (res && res.session) {
          api.setSession(res.session);
          $('#login-token').value = '';
          // Session ready → refresh state, start SSE, show the app.
          return state.refresh().then(function () {
            state.connect();
            showApp();
            toast('Welcome back', 'success');
          });
        }
        throw new Error('no session returned');
      }).catch(function (err2) {
        var msg = 'Invalid token.';
        var data = err2 && err2.data;
        if (err2 && err2.status === 429) {
          var retry = (data && data.error && data.error.retryAfterSecs) || 600;
          msg = 'Too many failed attempts. Try again in ' + fmtLockout(retry) + '.';
        }
        err.textContent = msg;
        err.hidden = false;
      }).finally(function () {
        btn.classList.remove('is-loading');
        btn.disabled = false;
      });
    });

    // --- re-check button (topbar) ---
    $('#recheck-btn').addEventListener('click', function () {
      var btn = this;
      btn.classList.add('is-loading');
      api.post('/api/actions/recheck').then(function () {
        return state.refresh();
      }).then(function () {
        toast('Quota re-check scheduled', 'success');
      }).catch(function () {
        toast('Re-check failed', 'error');
      }).finally(function () {
        btn.classList.remove('is-loading');
      });
    });

    // --- api hooks ---
    api.onUnauthorized = onUnauthorized;
    api.onUnreachable = onUnreachable;
    state.toast = toast;

    // --- state subscription: rerender current view + topbar ---
    state.onState(function () {
      updateTopbar();
      renderView();
    });

    // --- hash router ---
    window.addEventListener('hashchange', renderView);

    // --- boot: session check ---
    if (api.getSession()) {
      // Validate against the server: valid → app; invalid → login.
      api.get('/api/auth/session?token=' + encodeURIComponent(api.getSession())).then(function (res) {
        if (res && res.valid) {
          return state.refresh().then(function () {
            state.connect();
            showApp();
          });
        }
        api.clearSession();
        showLogin();
      }).catch(function () {
        // Core down: keep the session, show the shell with "unreachable".
        state.data = null;
        state.live = false;
        showApp();
      });
    } else {
      showLogin();
    }
  }

  function fmtLockout(secs) {
    var s = Number(secs) || 600;
    if (s < 60) return s + 's';
    if (s < 3600) return Math.ceil(s / 60) + 'm';
    return (s / 3600).toFixed(1) + 'h';
  }

  // escapeHtml for any untrusted string interpolated into innerHTML.
  function escapeHtml(s) {
    return String(s == null ? '' : s)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  // --- Phase 3 stub views (full renderers land in later phases) ---
  function stubView(phase, title) {
    return function () {
      viewEl.innerHTML =
        '<div class="view-header">' +
        '<div><h2>' + escapeHtml(title) + '</h2></div>' +
        '<div class="view-actions"></div></div>' +
        '<div class="placeholder-card">' +
        '<div class="placeholder-icon">' + icon('bolt', 22) + '</div>' +
        '<h3>' + escapeHtml(title) + '</h3>' +
        '<p>Coming in phase ' + phase + '. The shell, routing, login and live state are already wired.</p>' +
        '</div>';
    };
  }

  // Dashboard: stub with live status line + account card placeholders. Full
  // gauges/live-line land in Phase 4; this already renders per-account
  // health so the shell has real data to chew on.
  function renderDashboard(d) {
    var html = '<div class="view-header">' +
      '<div><h2>Dashboard</h2>' +
      '<p class="view-sub">Live quota overview for your provider accounts</p></div>' +
      '<div class="view-actions">' +
      '<button class="btn btn-secondary" id="dash-recheck"><span>' + icon('refresh', 15) + '</span> Re-check</button>' +
      '</div></div>';

    if (!state.live) {
      return html + '<div class="error-state"><div class="error-icon">' + icon('alert', 26) + '</div>' +
        '<h3>Core not reachable</h3><p>The goproxyd daemon is not answering on the admin port.</p>' +
        '<button class="btn btn-primary" id="err-retry">Retry</button></div>';
    }

    var accounts = (d && d.accounts) || [];
    if (!accounts.length) {
      return html + '<div class="empty-state"><div class="empty-icon">' + icon('users', 28) + '</div>' +
        '<h3>No accounts yet</h3>' +
        '<p>Add your first OpenCode Go or Command Code key in the Accounts tab.</p></div>';
    }

    html += '<div class="account-grid">';
    accounts.forEach(function (a) {
      html += accountCard(a, d);
    });
    html += '</div>';
    html += '<div class="card routing-summary"><span class="muted">' +
      icon('split', 16) + ' ' + escapeHtml(state.routingSummary(d)) + '</span></div>';

    // Live line (Phase 4): the last ~6 proxied requests, animated.
    html += '<div class="card live-card"><div class="card-header">' +
      '<h3>' + icon('bolt', 16) + ' Live</h3>' +
      '<button class="btn btn-ghost btn-sm" data-action="open-log">Request log</button></div>' +
      '<div class="live-rows" data-count="' + ((d.requests || []).length) + '"></div>' +
      liveRows(d) + '</div>';
    return html;
  }

  // renderLiveRows builds the live-line rows for the dashboard card.
  function liveRows(d) {
    var reqs = (d && d.requests) || [];
    if (!reqs.length) {
      return '<div class="live-empty">No requests yet \u2014 proxied traffic will stream here.</div>';
    }
    var html = '';
    reqs.slice(0, 6).forEach(function (r, i) {
      html += liveRow(r, i);
    });
    return html;
  }

  // liveRow renders one request line. The first row is the newest — it gets
  // the slide+fade enter animation when the request count changes.
  function liveRow(r, i) {
    var ok = r.status >= 200 && r.status < 400;
    var account = accountName(r);
    var line = '<span class="live-lat">' + FMT.latency(r.latencyMs) + '</span> ' +
      '<span class="live-model">' + escapeHtml(state.bareModel(r.model || '\u2014')) + '</span>' +
      ' \u2192 <span class="live-acct">' + escapeHtml(account) + '</span> ' +
      '<span class="live-mark ' + (ok ? 'ok' : 'err') + '">' + (ok ? '\u2713' : '\u2717') + '</span>' +
      ' <span class="live-status">(' + escapeHtml(String(r.status)) + ')</span>';
    var bits = [];
    if (r.tokens && (r.tokens.input || r.tokens.output)) {
      bits.push('<span class="live-tokens">' + FMT.compact(r.tokens.input || 0) + ' in / ' +
        FMT.compact(r.tokens.output || 0) + ' out</span>');
    }
    if (r.estimatedCost) {
      bits.push('<span class="live-cost">\u00b7 ' + FMT.money(r.estimatedCost) + '</span>');
    }
    line += bits.join(' ');
    var badges = '';
    if (r.mirrored) badges += '<span class="badge badge-deepPurple">mirror</span>';
    if (r.replayId) badges += '<span class="badge badge-teal">replay</span>';
    if (r.cacheHit) badges += '<span class="badge badge-blueGrey">cache</span>';
    if (badges) line += ' ' + badges;
    if (r.error) line += '<span class="live-err">' + escapeHtml(r.error) + '</span>';
    return '<div class="live-row' + (i === 0 ? ' live-row-enter' : '') + '" data-i="' + i + '">' + line + '</div>';
  }

  // accountName resolves a request's accountId to the display name (fallback
  // to the raw id, then "unknown").
  function accountName(r) {
    if (!r.accountId) return 'unknown';
    var a = state.accountById(r.accountId);
    return (a && a.name) ? a.name : r.accountId;
  }

  // openRequestLog opens the request log modal with the last 50 records.
  function openRequestLog() {
    var reqs = ((state.data && state.data.requests) || []).slice(0, 50);
    var holder = document.createElement('div');
    if (!reqs.length) {
      holder.innerHTML = '<div class="dlg-empty">No requests yet \u2014 proxied traffic will stream here.</div>';
    } else {
      reqs.forEach(function (r) {
        holder.appendChild(requestLogRow(r));
      });
    }
    openModal('Request log', holder, { width: '640px' });
  }

  // requestLogRow builds one dialog row (DOM element so the Replay button
  // can be wired after render).
  function requestLogRow(r) {
    var ok = r.status >= 200 && r.status < 400;
    var row = document.createElement('div');
    row.className = 'dlg-row';
    var time = new Date(r.time);
    var pad = function (x) { return (x < 10 ? '0' : '') + x; };
    var ts = pad(time.getHours()) + ':' + pad(time.getMinutes()) + ':' + pad(time.getSeconds());
    var html = '<span class="dlg-mark ' + (ok ? 'ok' : 'err') + '">' + (ok ? icon('check', 14) : icon('alert', 14)) + '</span>' +
      '<span class="dlg-time">' + ts + '</span> ' +
      '<span class="dlg-model">' + escapeHtml(state.bareModel(r.model || '\u2014')) + '</span>' +
      ' \u2192 <span class="dlg-acct">' + escapeHtml(accountName(r)) + '</span>';
    var badges = '';
    if (r.mirrored) badges += '<span class="badge badge-deepPurple">mirror</span>';
    if (r.replayId) badges += '<span class="badge badge-teal">replay</span>';
    if (r.cacheHit) badges += '<span class="badge badge-blueGrey">cache</span>';
    if (badges) html += ' ' + badges;
    var meta = [];
    meta.push(String(r.status));
    meta.push(FMT.latency(r.latencyMs));
    if (r.tokens && (r.tokens.input || r.tokens.output)) {
      meta.push(FMT.compact(r.tokens.input || 0) + ' in / ' + FMT.compact(r.tokens.output || 0) + ' out');
    }
    if (r.estimatedCost) meta.push(FMT.money(r.estimatedCost));
    html += ' <span class="dlg-meta">\u00b7 ' + meta.map(escapeHtml).join(' \u00b7 ') + '</span>';
    if (r.error) html += '<div class="dlg-err">' + escapeHtml(r.error) + '</div>';
    row.innerHTML = html;

    if (r.captured && r.id) {
      var btn = document.createElement('button');
      btn.className = 'btn btn-ghost btn-sm replay-btn';
      btn.innerHTML = icon('refresh', 13) + ' Replay';
      btn.addEventListener('click', function () {
        btn.disabled = true;
        api.post('/api/requests/' + encodeURIComponent(r.id) + '/replay').then(function (res) {
          if (res && res.ok) toast('Replay ok (status ' + res.status + ')', 'success');
          else toast('Replay failed (status ' + (res && res.status || '?') + ')', 'error');
          state.refresh();
        }).catch(function (e) {
          toast('Replay failed: ' + ((e && e.data && e.data.error) || (e && e.message) || 'error'), 'error');
        }).finally(function () { btn.disabled = false; });
      });
      row.appendChild(btn);
    }
    return row;
  }

  function accountCard(a, d) {
    var cls = 'account-card';
    var stateName = accountStatus(a);
    if (stateName === 'rate-limited' || stateName === 'invalid key') cls += ' card-red';
    else if (stateName === 'active') cls += ' card-green';

    var providerLabel = (a.provider === 'commandcode') ? 'Command Code' : 'OpenCode Go';
    var providerCls = (a.provider === 'commandcode') ? 'badge-indigo' : 'badge-teal';

    var html = '<div class="' + cls + '">';
    html += '<div class="account-head">';
    html += '<div class="account-name-wrap"><span class="account-name">' + escapeHtml(a.name) + '</span>';
    html += ' <span class="badge ' + providerCls + '">' + escapeHtml(providerLabel) + '</span></div>';
    html += '<span class="badge ' + statusBadgeCls(stateName) + '">' + escapeHtml(stateName) + '</span></div>';
    html += '<div class="account-key">' + escapeHtml(a.keyMasked || '') + '</div>';

    // Three gauges: 5-hour / Weekly / Monthly.
    html += '<div class="gauge-row">';
    ['rolling', 'weekly', 'monthly'].forEach(function (name) {
      var win = state.quotaWindow(a, name);
      var level = FMT.quotaLevel(win.percent, win.status);
      var est = FMT.dollarEstimate(win, name);
      html += '<div class="gauge-cell">';
      html += '<div class="gauge-wrap" data-gauge="' + name + '" data-percent="' + (win.percent || 0) + '"></div>';
      html += '<div class="gauge-label">' + FMT.windowLabel(name) + '</div>';
      html += '<div class="gauge-est">' + (est ? escapeHtml(est) : '<span class="muted">\u2014</span>') + '</div>';
      html += '<div class="gauge-count">' + escapeHtml(FMT.countdown(win.resetsAt)) + '</div>';
      html += '</div>';
    });
    html += '</div>';
    html += '</div>';
    return html;
  }

  function accountStatus(a) {
    if (!a.enabled) return 'paused';
    if (a.invalid) return 'invalid key';
    if (a.state === 'rate-limited') return 'rate-limited';
    if (a.state === 'near-limit') return 'near limit';
    return 'active';
  }

  function statusBadgeCls(s) {
    switch (s) {
      case 'active': return 'badge-green';
      case 'near limit': return 'badge-amber';
      case 'paused': return 'badge-grey';
      default: return 'badge-red';
    }
  }

  // Wire up dashboard-specific buttons after render.
  function wireDashboard() {
    var retry = $('#err-retry');
    if (retry) retry.addEventListener('click', function () { state.refresh(); });
    var recheck = $('#dash-recheck');
    if (recheck) recheck.addEventListener('click', function () {
      api.post('/api/actions/recheck').then(function () { return state.refresh(); })
        .then(function () { toast('Quota re-check scheduled', 'success'); })
        .catch(function () { toast('Re-check failed', 'error'); });
    });
    var openLog = $('[data-action="open-log"]');
    if (openLog) openLog.addEventListener('click', openRequestLog);
    // Mount gauges.
    $$('#view .gauge-wrap').forEach(function (wrap) {
      var pct = Number(wrap.getAttribute('data-percent')) || 0;
      var g = Gauge(pct, { size: 72, stroke: 7, className: 'gauge-' + FMT.quotaLevel(pct, 'ok') });
      wrap.appendChild(g);
    });
  }

  // The live-row enter animation fires only when a NEW request arrives (the
  // request count grew); a plain re-render must not replay it.
  var lastLiveCount = 0;

  registerView('dashboard', function (d) {
    var reqs = (d && d.requests) || [];
    var grew = reqs.length > lastLiveCount;
    lastLiveCount = reqs.length;
    var html = renderDashboard(d);
    var view = viewEl;
    view.innerHTML = html;
    if (grew) {
      // Apply the enter animation to the newest row after the DOM lands.
      var first = $('.live-row', view);
      if (first) first.classList.add('live-row-enter');
    }
    wireDashboard();
  });

  registerView('statistics', renderStatisticsView);
  registerView('accounts', stubView(6, 'Accounts'));
  registerView('routing', stubView(7, 'Routing'));
  registerView('settings', stubView(8, 'Settings'));
  registerView('models', stubView(9, 'Models'));

  // ------------------------------------------------------------------
  // Statistics (Phase 4)
  // ------------------------------------------------------------------

  // statsState holds the statistics view's fetch cache + the active hours
  // window. The 2s auto-refresh interval is cleared on navigation.
  var statsState = {
    hours: 24,
    data: null,
    timer: null,
    userSel: null,
    modelSel: null
  };

  // stopStatsRefresh cancels the 2s auto-refresh timer (called on nav away).
  function stopStatsRefresh() {
    if (statsState.timer) {
      clearInterval(statsState.timer);
      statsState.timer = null;
    }
  }

  // fetchStats loads /api/stats?hours=N and caches it.
  function fetchStats(hours) {
    return api.get('/api/stats', { query: { hours: hours || statsState.hours } }).then(function (res) {
      statsState.data = res && res.stats;
      return statsState.data;
    });
  }

  // renderStatisticsView is the statistics view renderer (registered as the
  // "statistics" view). It re-renders on each state change and every 2s.
  function renderStatisticsView(d) {
    var html = '<div class="view-header">' +
      '<div><h2>Statistics</h2>' +
      '<p class="view-sub">content-free \u00b7 auto-refresh 2s</p></div>' +
      '<div class="view-actions">' + statsSegmented() + '</div></div>';

    if (!statsState.data) {
      html += '<div class="empty-state"><div class="empty-icon">' + icon('chart', 28) + '</div>' +
        '<h3>Loading statistics\u2026</h3></div>';
      viewEl.innerHTML = html;
      wireStatsSegmented();
      startStatsRefresh();
      fetchStats().then(function () { renderStatisticsView(d); }).catch(function () {});
      return;
    }

    var s = statsState.data;
    html += kpiGrid(s);
    html += '<div class="stats-cols">' + perUserCard(s) + perModelCard(s) + '</div>';
    html += perUserModelCard(s);
    viewEl.innerHTML = html;
    wireStatsSegmented();
    wireStatsCards();
    startStatsRefresh();
  }

  // statsSegmented renders the 1h | 24h | 7d | All segmented control.
  function statsSegmented() {
    var opts = [
      { v: 1, label: '1h' },
      { v: 24, label: '24h' },
      { v: 168, label: '7d' },
      { v: 0, label: 'All' }
    ];
    return '<div class="segmented" data-role="stats-window">' +
      opts.map(function (o) {
        return '<button class="seg-btn' + (o.v === statsState.hours ? ' active' : '') + '" data-hours="' + o.v + '">' +
          escapeHtml(o.label) + '</button>';
      }).join('') + '</div>';
  }

  // wireStatsSegmented binds the segmented control's change → fetch.
  function wireStatsSegmented() {
    $$('.segmented[data-role="stats-window"] .seg-btn').forEach(function (btn) {
      btn.addEventListener('click', function () {
        statsState.hours = Number(btn.getAttribute('data-hours'));
        $$('.segmented[data-role="stats-window"] .seg-btn').forEach(function (b) {
          b.classList.toggle('active', b === btn);
        });
        fetchStats().then(function () {
          renderStatisticsView(state.data);
        }).catch(function () {});
      });
    });
  }

  // startStatsRefresh starts (or restarts) the 2s auto-refresh.
  function startStatsRefresh() {
    if (statsState.timer) clearInterval(statsState.timer);
    statsState.timer = setInterval(function () {
      fetchStats().then(function () {
        renderStatisticsView(state.data);
      }).catch(function () {});
    }, 2000);
  }

  // kpiGrid renders the 4 KPI cards (requests, tokens, errors, avg latency).
  function kpiGrid(s) {
    var cards = [
      { key: 'requests', label: 'Requests', icon: 'bolt', tint: 'kpi-blue',
        value: String(s.totalRequests), fmt: null, click: null },
      { key: 'tokens', label: 'Tokens', icon: 'chart', tint: 'kpi-teal',
        value: String(s.totalTokens), fmt: FMT.compact, click: null },
      { key: 'errors', label: 'Errors', icon: 'alert', tint: 'kpi-red',
        value: String(s.errorRequests), fmt: null, click: 'errors' },
      { key: 'latency', label: 'Avg latency', icon: 'clock', tint: 'kpi-amber',
        value: String(Math.round(s.avgLatencyMs)), fmt: FMT.latency, click: null }
    ];
    return '<div class="kpi-grid">' + cards.map(function (c) {
      var v = c.fmt ? c.fmt(c.value) : c.value;
      return '<div class="kpi-card ' + c.tint + (c.click ? ' kpi-click' : '') + '" data-kpi="' + c.key + '">' +
        '<div class="kpi-icon">' + icon(c.icon, 18) + '</div>' +
        '<div class="kpi-val" data-value="' + escapeHtml(String(c.value)) + '" data-display="' + escapeHtml(v) + '">' +
        escapeHtml(v) + '</div>' +
        '<div class="kpi-label">' + escapeHtml(c.label) + '</div></div>';
    }).join('') + '</div>';
  }

  // wireStatsCards binds KPI card actions (errors → error log dialog) and
  // per-user rows (click → user usage chart dialog).
  function wireStatsCards() {
    var errCard = $('.kpi-card[data-kpi="errors"]');
    if (errCard) errCard.addEventListener('click', function () { openErrorLog(); });
    $$('#view .user-row').forEach(function (row) {
      row.addEventListener('click', function () {
        openUserChart(row.getAttribute('data-user'));
      });
    });
  }

  // perUserCard renders the per-user card (sorted by requests desc).
  function perUserCard(s) {
    var users = Object.keys(s.perUser || {}).map(function (id) { return s.perUser[id]; })
      .sort(function (a, b) { return b.requests - a.requests; });
    var html = '<div class="card stat-card"><div class="card-header"><h3>' + icon('users', 16) +
      ' Per user</h3><span class="stat-count">' + users.length + '</span></div>';
    if (!users.length) {
      html += '<div class="stat-empty">No user traffic yet</div></div>';
      return html;
    }
    html += '<div class="stat-rows">';
    users.forEach(function (u) {
      var name = u.userName || u.userId || 'unknown';
      var sub = u.requests + ' req \u00b7 ' + FMT.compact(u.tokens) + ' tok \u00b7 ' +
        FMT.latency(u.avgLatencyMs) + ' avg \u00b7 ' + u.errorRequests + ' errors';
      if (u.monthlyBudget > 0) {
        sub += ' \u00b7 ' + FMT.money(u.estimatedCost) + '/' + FMT.money(u.monthlyBudget) + '$/mo';
      }
      var modelCount = Object.keys(u.models || {}).length;
      html += '<div class="stat-row user-row" data-user="' + escapeHtml(u.userId) + '">' +
        '<div class="avatar">' + escapeHtml((name.charAt(0) || '?').toUpperCase()) + '</div>' +
        '<div class="stat-info"><div class="stat-name">' + escapeHtml(name) + '</div>' +
        '<div class="stat-sub">' + escapeHtml(sub) + '</div></div>' +
        '<span class="stat-trail">' + modelCount + ' models \u203a</span></div>';
    });
    html += '</div></div>';
    return html;
  }

  // perModelCard renders the per-model card (sorted by tokens desc).
  function perModelCard(s) {
    var models = Object.keys(s.perModel || {}).map(function (m) { return s.perModel[m]; })
      .sort(function (a, b) { return b.tokens - a.tokens; });
    var html = '<div class="card stat-card"><div class="card-header"><h3>' + icon('tag', 16) +
      ' Per model</h3><span class="stat-count">' + models.length + '</span></div>';
    if (!models.length) {
      html += '<div class="stat-empty">No model traffic yet</div></div>';
      return html;
    }
    html += '<div class="stat-rows">';
    models.forEach(function (m) {
      var prov = providerLabel(m.provider);
      var sub = m.requests + ' req \u00b7 ' + FMT.compact(m.tokens) + ' tok (in ' +
        FMT.compact(m.tokensIn) + ' / out ' + FMT.compact(m.tokensOut) + ') \u00b7 ' +
        FMT.latency(m.avgLatencyMs) + ' avg \u00b7 ' + m.errorRequests + ' errors';
      html += '<div class="stat-row model-row">' +
        '<div class="stat-info"><div class="stat-name">' + escapeHtml(state.bareModel(m.model)) + '</div>' +
        '<div class="stat-sub">' + escapeHtml(sub) + '</div></div>' +
        '<span class="stat-trail"><span class="badge ' + prov.cls + '">' + escapeHtml(prov.label) + '</span> ' +
        escapeHtml(FMT.compact(Math.round(m.tps || 0))) + ' tok/s</span></div>';
    });
    html += '</div></div>';
    return html;
  }

  // perUserModelCard renders the per-user × model card (native <details>).
  function perUserModelCard(s) {
    var users = Object.keys(s.perUser || {}).map(function (id) { return s.perUser[id]; })
      .sort(function (a, b) { return b.tokens - a.tokens; });
    var html = '<div class="card stat-card"><div class="card-header"><h3>' + icon('split', 16) +
      ' Per user \u00d7 model</h3></div>';
    if (!users.length) {
      html += '<div class="stat-empty">No user traffic yet</div></div>';
      return html;
    }
    html += '<div class="details-group">';
    users.forEach(function (u) {
      var name = u.userName || u.userId || 'unknown';
      var rows = Object.keys(u.models || {}).map(function (k) { return u.models[k]; })
        .sort(function (a, b) { return b.tokens - a.tokens; });
      html += '<details class="details-item"><summary>' +
        '<span class="avatar avatar-sm">' + escapeHtml((name.charAt(0) || '?').toUpperCase()) + '</span>' +
        '<span class="details-sum-name">' + escapeHtml(name) + '</span>' +
        '<span class="details-sum-meta">' + rows.length + ' models \u00b7 ' +
        FMT.compact(u.tokens) + ' tok</span></summary>';
      html += '<div class="details-body">';
      rows.forEach(function (m) {
        var prov = providerLabel(m.provider);
        html += '<div class="um-row">' +
          '<span class="um-model">' + escapeHtml(state.bareModel(m.model)) + '</span>' +
          '<span class="badge ' + prov.cls + '">' + escapeHtml(prov.label) + '</span>' +
          '<span class="um-meta">' + m.requests + ' req \u00b7 ' + FMT.compact(m.tokens) +
          ' tok \u00b7 ' + FMT.compact(Math.round(m.tps || 0)) + ' tok/s</span></div>';
      });
      html += '</div></details>';
    });
    html += '</div></div>';
    return html;
  }

  // providerLabel maps a provider string to {label, badge class}.
  function providerLabel(p) {
    if (p === 'commandcode') return { label: 'Command Code', cls: 'badge-indigo' };
    if (p === 'opencode') return { label: 'OpenCode Go', cls: 'badge-teal' };
    return { label: '\u2014', cls: 'badge-grey' };
  }

  // openErrorLog fetches the last 200 requests and shows the non-ok ones.
  function openErrorLog() {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading error log\u2026</div>';
    openModal('Error log', holder, { width: '640px' });
    api.get('/api/requests', { query: { n: 200 } }).then(function (res) {
      var reqs = (res && res.requests || []).filter(function (r) {
        return r.status < 200 || r.status >= 400;
      });
      holder.innerHTML = '';
      if (!reqs.length) {
        holder.innerHTML = '<div class="dlg-empty">No errors in the last 200 requests</div>';
        return;
      }
      reqs.forEach(function (r) {
        var pad = function (x) { return (x < 10 ? '0' : '') + x; };
        var d = new Date(r.time);
        var ts = pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
        var prov = providerLabel(r.provider);
        var user = r.userName || r.userId || 'no user';
        var row = document.createElement('div');
        row.className = 'dlg-row err-row';
        row.innerHTML = '<span class="dlg-mark err">' + icon('alert', 14) + '</span>' +
          '<span class="dlg-time">' + ts + '</span> ' +
          '<span class="dlg-model">' + escapeHtml(state.bareModel(r.model || '\u2014')) + '</span> ' +
          '<span class="badge ' + prov.cls + '">' + escapeHtml(prov.label) + '</span>' +
          ' <span class="dlg-acct">' + escapeHtml(user) + '</span>' +
          '<span class="dlg-meta">\u00b7 ' + escapeHtml(String(r.status)) + ' \u00b7 ' +
          escapeHtml(FMT.latency(r.latencyMs)) + '</span>' +
          (r.error ? '<div class="dlg-err err3">' + escapeHtml(r.error) + '</div>' : '');
        holder.appendChild(row);
      });
    }).catch(function (e) {
      holder.innerHTML = '<div class="dlg-empty">Failed to load error log: ' +
        escapeHtml((e && e.message) || 'error') + '</div>';
    });
  }

  // openUserChart opens the user usage dialog (timeseries chart + filters).
  function openUserChart(userId) {
    var holder = document.createElement('div');
    holder.className = 'chart-dlg';
    var name = 'User usage';
    var u = state.userById(userId);
    if (u && u.name) name += ' \u2014 ' + u.name;
    else if (userId) name += ' \u2014 ' + userId;

    var chips = document.createElement('div');
    chips.className = 'chart-filters';
    holder.appendChild(chips);
    var winRow = document.createElement('div');
    winRow.className = 'chart-windows';
    holder.appendChild(winRow);

    var legend = document.createElement('div');
    legend.className = 'chart-legend';
    legend.innerHTML = '<span><i class="sw sw-in"></i>Input</span>' +
      '<span><i class="sw sw-out"></i>Output</span>' +
      '<span><i class="sw sw-cache"></i>Cache</span>';
    holder.appendChild(legend);

    var box = document.createElement('div');
    box.className = 'chart-box';
    holder.appendChild(box);
    box.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';

    var dlg = openModal(name, holder, { width: '720px' });

    var winBtns = [
      { v: 1, label: '1h' }, { v: 24, label: '24h' }, { v: 168, label: '7d' }
    ];
    var curHours = 24;
    var curModel = '';

    function render() {
      box.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
      api.get('/api/stats/timeseries', {
        query: { userId: userId, model: curModel, hours: curHours, bucket: '5m' }
      }).then(function (res) {
        var ts = res && res.timeseries;
        box.innerHTML = '';
        if (!ts || !ts.buckets || !ts.buckets.length) {
          box.innerHTML = '<div class="dlg-empty">No data</div>';
          return;
        }
        var series = ts.buckets.map(function (b) {
          return { t: new Date(b.time).getTime(), input: b.input || 0, output: b.output || 0, cache: b.cache || 0 };
        });
        box.appendChild(AreaChart(series, { width: 660, height: 240 }));
        if (ts.models && ts.models.length && !curModel) {
          chips.innerHTML = '';
          var all = document.createElement('button');
          all.className = 'chip' + (curModel === '' ? ' active' : '');
          all.textContent = 'All models';
          all.addEventListener('click', function () {
            curModel = '';
            renderChips();
            render();
          });
          chips.appendChild(all);
          ts.models.forEach(function (m) {
            var b = document.createElement('button');
            b.className = 'chip' + (curModel === m ? ' active' : '');
            b.textContent = state.bareModel(m);
            b.addEventListener('click', function () {
              curModel = m;
              renderChips();
              render();
            });
            chips.appendChild(b);
          });
        }
      }).catch(function () {
        box.innerHTML = '<div class="dlg-empty">Failed to load chart data</div>';
      });
    }

    function renderChips() {
      $$('.chip', chips).forEach(function (c) {
        var on = (curModel === '' && c.textContent === 'All models') || c.textContent === state.bareModel(curModel);
        c.classList.toggle('active', on);
      });
    }

    winRow.innerHTML = winBtns.map(function (w) {
      return '<button class="seg-btn' + (w.v === curHours ? ' active' : '') + '" data-hours="' + w.v + '">' +
        w.label + '</button>';
    }).join('');
    winRow.addEventListener('click', function (e) {
      var btn = e.target.closest('.seg-btn');
      if (!btn) return;
      curHours = Number(btn.getAttribute('data-hours'));
      $$('.seg-btn', winRow).forEach(function (b) { b.classList.toggle('active', b === btn); });
      render();
    });

    render();
    return dlg;
  }

  // ------------------------------------------------------------------
  document.addEventListener('DOMContentLoaded', boot);
})();
