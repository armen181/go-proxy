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

    // --- close kebab menus when clicking anywhere outside one ---
    document.addEventListener('click', function (e) {
      if (!e.target.closest('.kebab-wrap')) closeKebabs();
    });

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
  registerView('accounts', renderAccountsView);
  registerView('routing', renderRoutingView);
  registerView('settings', stubView(8, 'Settings'));
  registerView('models', stubView(9, 'Models'));

  // ------------------------------------------------------------------
  // Accounts (Phase 5): Providers + Users panes.
  // ------------------------------------------------------------------
  var accountsPane = 'providers'; // 'providers' | 'users' (persisted)

  // renderAccountsView is the accounts view renderer. It re-renders the whole
  // pane on every state change (state.onState → renderView).
  function renderAccountsView(d) {
    var html = '<div class="view-header">' +
      '<div><h2>Accounts</h2>' +
      '<p class="view-sub">Provider subscriptions and API users</p></div></div>' +
      '<div class="pane-toggle" data-role="accounts-pane">' +
      '<button class="pane-btn' + (accountsPane === 'providers' ? ' active' : '') + '" data-pane="providers">Providers</button>' +
      '<button class="pane-btn' + (accountsPane === 'users' ? ' active' : '') + '" data-pane="users">Users</button>' +
      '</div>';
    html += accountsPane === 'users' ? usersPane(d) : providersPane(d);
    viewEl.innerHTML = html;
    wireAccountsPane();
    if (accountsPane === 'providers') wireProvidersPane();
    else wireUsersPane();
  }

  function wireAccountsPane() {
    $$('.pane-toggle[data-role="accounts-pane"] .pane-btn').forEach(function (btn) {
      btn.addEventListener('click', function () {
        accountsPane = btn.getAttribute('data-pane');
        renderView();
      });
    });
  }

  // ------------------------------------------------------------------
  // Providers pane
  // ------------------------------------------------------------------
  function providersPane(d) {
    var accounts = (d && d.accounts) || [];
    var preferred = (d && d.routing && d.routing.preferred) || '';
    var html = '<div class="view-header">' +
      '<div><h2>Priority order</h2><p class="view-sub">(drag to reorder)</p></div>' +
      '<div class="view-actions">' +
      '<button class="btn btn-primary" id="acct-add"><span>' + icon('plus', 15) + '</span> Add account</button>' +
      '</div></div>';
    if (!accounts.length) {
      return html + '<div class="empty-state"><div class="empty-icon">' + icon('users', 28) + '</div>' +
        '<h3>No accounts yet</h3>' +
        '<p>Add your first OpenCode Go or Command Code key. Accounts are probed and validated before they can serve traffic.</p></div>';
    }
    html += '<div class="account-list" data-role="account-list">';
    accounts.forEach(function (a, i) {
      html += accountRow(a, i, preferred);
    });
    html += '</div>';
    return html;
  }

  function accountRow(a, i, preferredId) {
    var chips = '';
    if (a.provider === 'commandcode') {
      chips += '<span class="chip chip-indigo">command</span>';
    }
    if (preferredId && preferredId === a.id) {
      chips += '<span class="chip chip-green">preferred</span>';
    }
    var st = accountStatus(a);
    if (st === 'rate-limited') chips += '<span class="chip chip-red">rate-limited</span>';

    var labels = '';
    if (!a.enabled) labels += '<span class="dt-sub muted">paused</span>';
    if (a.invalid) labels += '<span class="dt-sub err">invalid key</span>';

    return '<div class="account-row" draggable="true" data-id="' + escapeHtml(a.id) + '" data-i="' + i + '">' +
      '<span class="drag-handle">' + icon('drag', 18) + '</span>' +
      '<div class="ar-main">' +
      '<div class="ar-title">' + escapeHtml(a.name) + ' ' + chips + '</div>' +
      '<div class="ar-sub"><span class="mono">' + escapeHtml(a.keyMasked || '') + '</span> ' + labels + '</div>' +
      '</div>' +
      '<div class="ar-actions">' +
      '<button class="icon-btn" data-action="reveal" data-id="' + escapeHtml(a.id) + '" title="Reveal key" aria-label="Reveal key">' + icon('eye', 16) + '</button>' +
      '<div class="kebab-wrap">' +
      '<button class="icon-btn kebab-btn" data-action="kebab" data-id="' + escapeHtml(a.id) + '" aria-label="Account menu">' + icon('dots', 16) + '</button>' +
      '<div class="kebab-menu" hidden>' +
      '<button class="kebab-item" data-action="edit">' + icon('edit', 14) + ' Edit</button>' +
      '<button class="kebab-item" data-action="pause">' + icon(a.enabled ? 'pause' : 'play', 14) + ' ' + (a.enabled ? 'Pause' : 'Resume') + '</button>' +
      '<button class="kebab-item kebab-danger" data-action="delete">' + icon('trash', 14) + ' Delete</button>' +
      '</div></div>' +
      '</div></div>';
  }

  // wireProvidersPane binds drag-and-drop, reveal, kebab + wizard triggers.
  function wireProvidersPane() {
    var add = $('#acct-add');
    if (add) add.addEventListener('click', function () { openAccountWizard(null); });

    var list = $('[data-role="account-list"]');
    if (!list) return;
    var dragId = null;

    $$('.account-row', list).forEach(function (row) {
      row.addEventListener('dragstart', function (e) {
        dragId = row.getAttribute('data-id');
        row.classList.add('dragging');
        e.dataTransfer.effectAllowed = 'move';
        e.dataTransfer.setData('text/plain', dragId);
      });
      row.addEventListener('dragend', function () {
        row.classList.remove('dragging');
        $$('.account-row', list).forEach(function (r) { r.classList.remove('drag-over'); });
      });
      row.addEventListener('dragover', function (e) {
        e.preventDefault();
        e.dataTransfer.dropEffect = 'move';
        row.classList.add('drag-over');
      });
      row.addEventListener('dragleave', function () {
        row.classList.remove('drag-over');
      });
      row.addEventListener('drop', function (e) {
        e.preventDefault();
        row.classList.remove('drag-over');
        if (!dragId) return;
        var rows = $$('.account-row', list);
        var from = rows.map(function (r) { return r.getAttribute('data-id'); }).indexOf(dragId);
        var to = rows.indexOf(row);
        if (from < 0 || to < 0 || from === to) return;
        var order = rows.map(function (r) { return r.getAttribute('data-id'); });
        order.splice(to, 1);
        order.splice(from, 0, dragId);
        api.put('/api/accounts/order', { order: order }).then(function () {
          state.refresh();
          toast('Priority order saved', 'success');
        }).catch(function (e) {
          toast('Reorder failed: ' + ((e && e.data && e.data.error) || 'error'), 'error');
        });
      });
    });

    // Row-level icon buttons (delegated — rows re-render on reorder).
    list.addEventListener('click', function (e) {
      var btn = e.target.closest('[data-action]');
      if (!btn) return;
      var id = btn.getAttribute('data-id');
      if (id === null) return; // kebab menu items carry no data-id; handled below
      var action = btn.getAttribute('data-action');
      var acct = state.accountById(id);
      if (!acct) return;
      if (action === 'reveal') revealKey(acct);
      else if (action === 'kebab') toggleKebab(btn);
      else if (action === 'edit') openAccountWizard(acct);
      else if (action === 'pause') {
        api.put('/api/accounts', { id: acct.id, enabled: !acct.enabled }).then(function () {
          state.refresh();
          toast(acct.enabled ? 'Account paused' : 'Account resumed', 'success');
        }).catch(function (err) {
          toast('Update failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
        });
      } else if (action === 'delete') {
        confirmDialog('Remove "' + acct.name + '"? This cannot be undone.', {
          title: 'Delete account?', confirmLabel: 'Delete', danger: true
        }).then(function (ok) {
          if (!ok) return;
          api.del('/api/accounts/' + encodeURIComponent(acct.id)).then(function () {
            state.refresh();
            toast('Account deleted', 'success');
          }).catch(function (err) {
            toast('Delete failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        });
      }
    });

    // Kebab menu items are wired separately (they are re-rendered with the row).
    $$('.kebab-item', list).forEach(function (item) {
      item.addEventListener('click', function (e) {
        e.stopPropagation();
        var menu = item.closest('.kebab-menu');
        var btn = menu && menu.previousElementSibling;
        var id = btn && btn.getAttribute('data-id');
        var acct = id && state.accountById(id);
        if (!acct) return;
        menu.hidden = true;
        var action = item.getAttribute('data-action');
        if (action === 'edit') openAccountWizard(acct);
        else if (action === 'pause') {
          api.put('/api/accounts', { id: acct.id, enabled: !acct.enabled }).then(function () {
            state.refresh();
            toast(acct.enabled ? 'Account paused' : 'Account resumed', 'success');
          }).catch(function (err) {
            toast('Update failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        } else if (action === 'delete') {
          confirmDialog('Remove "' + acct.name + '"? This cannot be undone.', {
            title: 'Delete account?', confirmLabel: 'Delete', danger: true
          }).then(function (ok) {
            if (!ok) return;
            api.del('/api/accounts/' + encodeURIComponent(acct.id)).then(function () {
              state.refresh();
              toast('Account deleted', 'success');
            }).catch(function (err) {
              toast('Delete failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
            });
          });
        }
      });
    });

    // Close kebab menus on outside click (global, wired once at boot).
  }

  // closeKebabs hides every open kebab menu (called on outside click).
  function closeKebabs() {
    $$('.kebab-menu').forEach(function (m) { m.hidden = true; });
  }

  function toggleKebab(btn) {
    var menu = btn.nextElementSibling;
    var open = menu && !menu.hidden;
    closeKebabs();
    if (menu) menu.hidden = open;
  }

  // revealKey shows the raw key (GET /api/state?showKeys=1) or the masked form.
  function revealKey(acct) {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
    openModal('API key \u2014 ' + escapeHtml(acct.name), holder, { width: '480px' });
    api.get('/api/state', { query: { showKeys: 1 } }).then(function (snap) {
      var found = null;
      (snap && snap.accounts || []).forEach(function (a) {
        if (a.id === acct.id) found = a;
      });
      var key = (found && found.key) ? found.key : acct.keyMasked;
      holder.innerHTML = '<div class="token-dialog"><div class="token-value mono">' +
        escapeHtml(key) + '</div>' +
        '<button class="btn btn-secondary btn-sm token-copy"><span>' + icon('copy', 14) + '</span> Copy</button></div>';
      var copyBtn = $('.token-copy', holder);
      if (copyBtn) copyBtn.addEventListener('click', function () {
        navigator.clipboard.writeText(key).then(function () {
          toast('Copied', 'success');
        }).catch(function () {
          toast('Copy failed', 'error');
        });
      });
    }).catch(function (err) {
      holder.innerHTML = '<div class="dlg-empty">Failed to load key: ' +
        escapeHtml((err && err.message) || 'error') + '</div>';
    });
  }

  // ------------------------------------------------------------------
  // Add/Edit account wizard (5 steps with progress dots)
  // ------------------------------------------------------------------
  function openAccountWizard(acct) {
    var isEdit = !!acct;
    var state2 = {
      step: 0,
      provider: acct ? acct.provider : 'opencode',
      name: acct ? acct.name : '',
      key: '',
      testing: false,
      testResult: null,
      error: null
    };

    var holder = document.createElement('div');
    holder.className = 'wizard';
    var dlg = openModal(isEdit ? 'Edit account' : 'Add account', holder, { width: '480px' });

    function render() {
      var labels = ['Provider', 'Name', 'API key', 'Test', 'Save'];
      var dots = '<div class="wizard-dots">' + labels.map(function (l, i) {
        return '<span class="wizard-dot' + (i <= state2.step ? ' active' : '') + '" title="' + escapeHtml(l) + '"></span>';
      }).join('') + '</div>';

      var body = '';
      switch (state2.step) {
        case 0:
          body = '<div class="wizard-step">' +
            '<label class="field-label">Provider</label>' +
            '<div class="radio-card' + (state2.provider === 'opencode' ? ' selected' : '') + '" data-provider="opencode">' +
            '<div class="rc-title">OpenCode Go</div>' +
            '<div class="rc-sub">opencode.ai/zen/go</div></div>' +
            '<div class="radio-card' + (state2.provider === 'commandcode' ? ' selected' : '') + '" data-provider="commandcode">' +
            '<div class="rc-title">Command Code</div>' +
            '<div class="rc-sub">api.commandcode.ai</div></div></div>';
          break;
        case 1:
          body = '<div class="wizard-step"><label class="field-label">Account name</label>' +
            '<input type="text" class="field-input" id="wiz-name" placeholder="e.g. Work, Personal" value="' + escapeHtml(state2.name) + '"></div>';
          break;
        case 2:
          body = '<div class="wizard-step"><label class="field-label">API key</label>' +
            '<input type="password" class="field-input" id="wiz-key" placeholder="' +
            (isEdit ? 'Leave blank to keep the current key' : (state2.provider === 'commandcode' ? 'Command Code API key' : 'sk-\u2026 (OpenCode Go subscription key)')) +
            '" value="' + escapeHtml(state2.key) + '"></div>';
          break;
        case 3:
          if (isEdit && !state2.key) {
            body = '<div class="wizard-step">' + (state2.testResult
              ? '<div class="test-ok">' + icon('check', 16) + ' ' + escapeHtml(state2.testResult) + '</div>'
              : '<p class="wiz-hint">Test the saved account against its provider usage API before saving.</p>') +
              '<button class="btn btn-primary" id="wiz-test">' + icon('bolt', 15) + ' Test connection</button></div>';
          } else {
            // No server-side "probe arbitrary key" endpoint exists — the key
            // is validated server-side on save, so the Test step just notes it.
            body = '<div class="wizard-step"><p class="wiz-hint">Key will be validated on save.</p></div>';
          }
          break;
        case 4:
          body = '<div class="wizard-step"><p class="wiz-hint">Save \u201c' + escapeHtml(state2.name) +
            '\u201d? The key is stored encrypted by the core.</p></div>';
          break;
      }
      holder.innerHTML = dots + body + (state2.error ? '<div class="field-error">' + escapeHtml(state2.error) + '</div>' : '');

      var footer = document.createElement('div');
      footer.className = 'modal-footer';
      var back = document.createElement('button');
      back.className = 'btn';
      back.textContent = 'Back';
      back.disabled = state2.step === 0;
      back.addEventListener('click', function () {
        state2.step -= 1;
        state2.error = null;
        render();
      });
      footer.appendChild(back);

      var next = document.createElement('button');
      next.className = 'btn btn-primary';
      if (state2.step <= 2) {
        next.textContent = 'Next';
        next.addEventListener('click', function () {
          if (state2.step === 1 && !$('#wiz-name').value.trim()) {
            state2.error = 'Name is required';
            render();
            return;
          }
          if (state2.step === 2 && !isEdit && !$('#wiz-key').value.trim()) {
            state2.error = 'API key is required';
            render();
            return;
          }
          // Capture the field values before advancing.
          if (state2.step === 1) state2.name = $('#wiz-name').value.trim();
          if (state2.step === 2) state2.key = $('#wiz-key').value.trim();
          state2.step += 1;
          state2.error = null;
          render();
        });
      } else if (state2.step === 3) {
        if (isEdit && !state2.key) {
          // Existing account: Test connection (server probe) or Skip test.
          next.textContent = state2.testResult ? 'Save' : 'Skip test';
          next.addEventListener('click', function () {
            if (state2.testResult) { state2.step = 4; state2.error = null; render(); }
            else doSave();
          });
        } else {
          // New account / new key: no live probe → straight to Save.
          next.textContent = 'Save';
          next.addEventListener('click', function () { doSave(); });
        }
      } else {
        next.textContent = 'Save';
        next.addEventListener('click', doSave);
      }
      footer.appendChild(next);

      // Re-wire per-step interactions.
      var cards = $$('.radio-card', holder);
      cards.forEach(function (c) {
        c.addEventListener('click', function () {
          state2.provider = c.getAttribute('data-provider');
          $$('.radio-card', holder).forEach(function (x) { x.classList.toggle('selected', x === c); });
        });
      });
      var testBtn = $('#wiz-test');
      if (testBtn) testBtn.addEventListener('click', doTest);

      // Replace the previous footer (steps re-render inside the same modal).
      var oldFooter = $('.modal-footer', dlg.body);
      if (oldFooter) oldFooter.remove();
      dlg.body.appendChild(footer);
    }

    function doTest() {
      state2.testing = true;
      state2.error = null;
      var btn = $('#wiz-test');
      if (btn) { btn.classList.add('is-loading'); btn.disabled = true; }
      // Existing account with no new key: the server probes the saved key.
      api.post('/api/accounts/' + encodeURIComponent(acct.id) + '/test').then(function (res) {
        var usage = (res && res.usage) || {};
        var pct = function (w) { return w && w.percent != null ? w.percent : '?'; };
        state2.testing = false;
        state2.testResult = 'Account probe OK. Usage \u2014 5h: ' + pct(usage.rolling) +
          '% \u00b7 weekly: ' + pct(usage.weekly) + '% \u00b7 monthly: ' + pct(usage.monthly) + '%';
        render();
      }).catch(function (err) {
        state2.testing = false;
        state2.error = 'Test failed: ' + ((err && err.data && err.data.error) || (err && err.message) || 'error');
        render();
      });
    }

    function doSave() {
      var payload = { name: state2.name, provider: state2.provider };
      if (isEdit) {
        payload.id = acct.id;
        if (state2.key) payload.key = state2.key;
        api.put('/api/accounts', payload).then(onSaved).catch(onSaveErr);
      } else {
        payload.key = state2.key;
        api.post('/api/accounts', payload).then(onSaved).catch(onSaveErr);
      }
      function onSaved() {
        dlg.close();
        state.refresh();
        toast(isEdit ? 'Account updated' : 'Account added', 'success');
      }
      function onSaveErr(err) {
        state2.error = 'Save failed: ' + ((err && err.data && err.data.error) || (err && err.message) || 'error');
        state2.testing = false;
        render();
      }
    }

    render();
  }

  // ------------------------------------------------------------------
  // Users pane
  // ------------------------------------------------------------------
  function usersPane(d) {
    var users = (d && d.users) || [];
    var html = '<div class="view-header">' +
      '<div><h2>API users \u00b7 ' + users.length + ' users</h2></div>' +
      '<div class="view-actions">' +
      '<button class="btn btn-primary" id="user-add"><span>' + icon('plus', 15) + '</span> Add user</button>' +
      '</div></div>';
    if (!users.length) {
      return html + '<div class="empty-state"><div class="empty-icon">' + icon('users', 28) + '</div>' +
        '<h3>No users yet</h3>' +
        '<p>Create a user to get a token, then point a client at the proxy with it to track usage per user.</p></div>';
    }
    html += '<div class="account-list" data-role="user-list">';
    users.forEach(function (u) {
      html += userRow(u);
    });
    html += '</div>';
    return html;
  }

  function userRow(u) {
    var bits = [];
    if (!u.lastSeen) bits.push('never used');
    else bits.push('last seen ' + fmtDateTime(u.lastSeen));
    bits.push('created ' + fmtDateTime(u.createdAt));
    if (u.monthlyBudget > 0) bits.push('budget ' + FMT.money(u.monthlyBudget) + '/mo');
    if (u.rpm > 0 || u.tpm > 0) bits.push('rpm ' + u.rpm + ' \u00b7 tpm ' + u.tpm);
    if (u.allowedModels && u.allowedModels.length) bits.push('only: ' + u.allowedModels.join(', '));
    if (u.deniedModels && u.deniedModels.length) bits.push('deny: ' + u.deniedModels.join(', '));

    return '<div class="user-row" data-id="' + escapeHtml(u.id) + '">' +
      '<div class="avatar">' + escapeHtml((u.name.charAt(0) || '?').toUpperCase()) + '</div>' +
      '<div class="ar-main">' +
      '<div class="ar-title">' + escapeHtml(u.name) + (u.enabled ? '' : ' <span class="chip chip-grey">disabled</span>') + '</div>' +
      '<div class="ar-sub dt-sub">' + escapeHtml(bits.join(' \u00b7 ')) + '</div>' +
      '</div>' +
      '<div class="ar-actions">' +
      '<div class="kebab-wrap">' +
      '<button class="icon-btn kebab-btn" data-action="kebab" data-id="' + escapeHtml(u.id) + '" aria-label="User menu">' + icon('dots', 16) + '</button>' +
      '<div class="kebab-menu" hidden>' +
      '<button class="kebab-item" data-action="toggle">' + icon(u.enabled ? 'pause' : 'play', 14) + ' ' + (u.enabled ? 'Disable' : 'Enable') + '</button>' +
      '<button class="kebab-item" data-action="budget">' + icon('tag', 14) + ' ' + (u.monthlyBudget > 0 ? 'Edit budget' : 'Set monthly budget') + '</button>' +
      '<button class="kebab-item" data-action="limits">' + icon('clock', 14) + ' ' + (u.rpm > 0 || u.tpm > 0 ? 'Edit limits' : 'Set rate limits') + '</button>' +
      '<button class="kebab-item" data-action="models">' + icon('split', 14) + ' ' + (u.allowedModels && u.allowedModels.length || u.deniedModels && u.deniedModels.length ? 'Edit model access' : 'Set model access') + '</button>' +
      '<button class="kebab-item" data-action="regenerate">' + icon('refresh', 14) + ' Regenerate token</button>' +
      '<button class="kebab-item kebab-danger" data-action="delete">' + icon('trash', 14) + ' Delete</button>' +
      '</div></div>' +
      '</div></div>';
  }

  function wireUsersPane() {
    var add = $('#user-add');
    if (add) add.addEventListener('click', openAddUserDialog);

    var list = $('[data-role="user-list"]');
    if (!list) return;
    list.addEventListener('click', function (e) {
      var btn = e.target.closest('.kebab-btn');
      if (!btn) return;
      toggleKebab(btn);
    });

    $$('.kebab-item', list).forEach(function (item) {
      item.addEventListener('click', function (e) {
        e.stopPropagation();
        var menu = item.closest('.kebab-menu');
        var btn = menu && menu.previousElementSibling;
        var id = btn && btn.getAttribute('data-id');
        var u = id && state.userById(id);
        if (!u) return;
        menu.hidden = true;
        var action = item.getAttribute('data-action');
        if (action === 'toggle') {
          patchUser(u.id, { enabled: !u.enabled }).then(function () {
            toast(u.enabled ? 'User disabled' : 'User enabled', 'success');
          });
        } else if (action === 'budget') editUserBudget(u);
        else if (action === 'limits') editUserLimits(u);
        else if (action === 'models') editUserModels(u);
        else if (action === 'regenerate') regenerateUserToken(u);
        else if (action === 'delete') deleteUser(u);
      });
    });

    // Close kebab menus on outside click (global, wired once at boot).
  }

  // patchUser PATCHes only the changed fields, then refreshes + toasts.
  function patchUser(id, fields) {
    return api.patch('/api/users/' + encodeURIComponent(id), fields).then(function () {
      state.refresh();
      return state.data;
    });
  }

  function fmtDateTime(iso) {
    if (!iso) return '\u2014';
    var d = new Date(iso);
    if (isNaN(d.getTime()) || d.getTime() === 0) return '\u2014';
    return d.toISOString().slice(0, 10) + ' ' + fmtPad2(d.getHours()) + ':' + fmtPad2(d.getMinutes());
  }
  function fmtPad2(x) { return (x < 10 ? '0' : '') + x; }

  // openAddUserDialog: name + monthly budget → POST → one-time token dialog.
  function openAddUserDialog() {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="field"><label class="field-label">User name</label>' +
      '<input type="text" class="field-input" id="new-user-name" placeholder="e.g. Team member, CI bot"></div>' +
      '<div class="field"><label class="field-label">Monthly budget ($)</label>' +
      '<input type="number" class="field-input" id="new-user-budget" min="0" step="0.01" placeholder="0 = unlimited"></div>';
    openModal('Add user', holder, {
      width: '420px',
      actions: [
        { label: 'Cancel' },
        { label: 'Create', variant: 'btn-primary', onClick: function () {
          var name = $('#new-user-name').value.trim();
          if (!name) return false;
          var budget = parseFloat($('#new-user-budget').value);
          if (isNaN(budget) || budget < 0) budget = 0;
          api.post('/api/users', { name: name, monthlyBudget: budget }).then(function (created) {
            toast('User created', 'success');
            state.refresh();
            showTokenDialog(created && created.token, 'User created \u2014 save the token', created && created.name);
          }).catch(function (err) {
            toast('Create failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
            return false;
          });
          return false; // dialog closes only after the POST resolves
        } }
      ]
    });
  }

  // showTokenDialog renders the one-time token with a copy button.
  function showTokenDialog(token, title, userName) {
    var holder = document.createElement('div');
    holder.innerHTML = '<p class="wiz-hint">' + (userName ? 'User: ' + escapeHtml(userName) + '<br>' : '') +
      'This token is shown only once. The client presents it as ' +
      '<code>Authorization: Bearer &lt;token&gt;</code> on the proxy port so requests are attributed to this user.</p>' +
      '<div class="token-dialog"><div class="token-value mono">' + escapeHtml(token || '') + '</div>' +
      '<button class="btn btn-secondary btn-sm token-copy"><span>' + icon('copy', 14) + '</span> Copy</button></div>';
    openModal(title || 'One-time token', holder, { width: '480px', dismissible: false });
    var copyBtn = $('.token-copy', holder);
    if (copyBtn) copyBtn.addEventListener('click', function () {
      navigator.clipboard.writeText(token || '').then(function () {
        toast('Token copied', 'success');
      }).catch(function () {
        toast('Copy failed', 'error');
      });
    });
  }

  function editUserBudget(u) {
    var prefilled = u.monthlyBudget > 0 ? String(Number(u.monthlyBudget)) : '';
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="field"><label class="field-label">Monthly budget ($) \u2014 ' + escapeHtml(u.name) + '</label>' +
      '<input type="number" class="field-input" id="budget-val" min="0" step="0.01" value="' + escapeHtml(prefilled) + '" placeholder="0 = unlimited"></div>';
    openModal('Monthly budget', holder, {
      width: '420px',
      actions: [
        { label: 'Cancel' },
        { label: 'Save', variant: 'btn-primary', onClick: function () {
          var v = parseFloat($('#budget-val').value);
          if (isNaN(v) || v < 0) v = 0;
          patchUser(u.id, { monthlyBudget: v }).then(function () {
            toast('Budget saved', 'success');
          }).catch(function (err) {
            toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        } }
      ]
    });
  }

  function editUserLimits(u) {
    var holder = document.createElement('div');
    holder.innerHTML =
      '<div class="field"><label class="field-label">Requests per minute (RPM)</label>' +
      '<input type="number" class="field-input" id="rpm-val" min="0" step="1" value="' + (u.rpm > 0 ? u.rpm : '') + '" placeholder="0 = unlimited"></div>' +
      '<div class="field"><label class="field-label">Tokens per minute (TPM)</label>' +
      '<input type="number" class="field-input" id="tpm-val" min="0" step="1" value="' + (u.tpm > 0 ? u.tpm : '') + '" placeholder="0 = unlimited"></div>';
    openModal('Rate limits \u2014 ' + escapeHtml(u.name), holder, {
      width: '420px',
      actions: [
        { label: 'Cancel' },
        { label: 'Save', variant: 'btn-primary', onClick: function () {
          var rpm = parseInt($('#rpm-val').value, 10);
          var tpm = parseInt($('#tpm-val').value, 10);
          if (isNaN(rpm) || rpm < 0) rpm = 0;
          if (isNaN(tpm) || tpm < 0) tpm = 0;
          patchUser(u.id, { rpm: rpm, tpm: tpm }).then(function () {
            toast('Rate limits saved', 'success');
          }).catch(function (err) {
            toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        } }
      ]
    });
  }

  // splitModels splits comma/space-separated model lists.
  function splitModels(text) {
    return String(text || '').split(/[,\s]+/).map(function (s) { return s.trim(); })
      .filter(function (s) { return s; });
  }

  function editUserModels(u) {
    var holder = document.createElement('div');
    holder.innerHTML =
      '<div class="field"><label class="field-label">Allowed models</label>' +
      '<textarea class="field-textarea" id="allowed-val" rows="3" placeholder="Comma/space separated. Empty = all models.">' +
      escapeHtml((u.allowedModels || []).join(', ')) + '</textarea></div>' +
      '<div class="field"><label class="field-label">Denied models</label>' +
      '<textarea class="field-textarea" id="denied-val" rows="3" placeholder="Comma/space separated. Denied wins over allowed.">' +
      escapeHtml((u.deniedModels || []).join(', ')) + '</textarea></div>';
    openModal('Model access \u2014 ' + escapeHtml(u.name), holder, {
      width: '420px',
      actions: [
        { label: 'Cancel' },
        { label: 'Save', variant: 'btn-primary', onClick: function () {
          patchUser(u.id, {
            allowedModels: splitModels($('#allowed-val').value),
            deniedModels: splitModels($('#denied-val').value)
          }).then(function () {
            toast('Model access saved', 'success');
          }).catch(function (err) {
            toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        } }
      ]
    });
  }

  function regenerateUserToken(u) {
    confirmDialog('The current token for "' + u.name + '" will stop working.', {
      title: 'Regenerate token?', confirmLabel: 'Regenerate'
    }).then(function (ok) {
      if (!ok) return;
      api.post('/api/users/' + encodeURIComponent(u.id) + '/regenerate-token').then(function (res) {
        state.refresh();
        toast('Token regenerated', 'success');
        showTokenDialog(res && res.token, 'New token \u2014 shown once', u.name);
      }).catch(function (err) {
        toast('Regenerate failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      });
    });
  }

  function deleteUser(u) {
    confirmDialog('Remove "' + u.name + '"? Their token stops working and statistics stay in the log.', {
      title: 'Delete user?', confirmLabel: 'Delete', danger: true
    }).then(function (ok) {
      if (!ok) return;
      api.del('/api/users/' + encodeURIComponent(u.id)).then(function () {
        state.refresh();
        toast('User deleted', 'success');
      }).catch(function (err) {
        toast('Delete failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      });
    });
  }

  // ------------------------------------------------------------------
  // Routing (Phase 5): pin models to ordered account chains.
  // ------------------------------------------------------------------
  function renderRoutingView(d) {
    var r = (d && d.routing) || {};
    var rules = r.rules || [];
    var paused = !!r.paused;
    var wildcard = null;
    var specific = [];
    rules.forEach(function (rule) {
      if (rule.model === '*') wildcard = rule;
      else specific.push(rule);
    });
    specific.sort(function (a, b) { return a.model < b.model ? -1 : a.model > b.model ? 1 : 0; });

    var html = '<div class="view-header">' +
      '<div><h2>Model routing</h2><p class="view-sub">(pin models to account chains)</p></div>' +
      '<div class="view-actions">' +
      '<label class="pause-toggle" title="Pause / resume all routing">' +
      '<span class="pause-label">' + (paused ? 'Paused' : 'Pause') + '</span>' +
      '<span class="switch"><input type="checkbox" id="routing-pause"' + (paused ? ' checked' : '') + '><span class="track"></span></span>' +
      '</label>' +
      '<button class="btn btn-secondary" id="routing-refresh"><span>' + icon('refresh', 15) + '</span> Refresh catalog</button>' +
      '<button class="btn btn-primary" id="routing-add"><span>' + icon('plus', 15) + '</span> Add rule</button>' +
      '</div></div>';

    if (!rules.length) {
      html += '<div class="empty-state"><div class="empty-icon">' + icon('route', 28) + '</div>' +
        '<h3>No routing rules</h3>' +
        '<p>All models use the global account order. Add a rule to pin a model to an ordered chain.</p></div>';
    } else {
      html += '<div class="rule-list">';
      html += ruleRow(wildcard || { model: '*', chain: [] }, true);
      specific.forEach(function (rule) {
        html += ruleRow(rule, false);
      });
      html += '</div>';
    }
    viewEl.innerHTML = html;
    wireRoutingView(d);
  }

  function ruleRow(rule, isWildcard) {
    var d = state.data;
    var model = rule.model;
    var protocol = isWildcard ? null : (((d && d.modelProtocols) || {})[model] || 'chat');
    var protoCls = protocol === 'responses' ? 'proto-indigo' : protocol === 'messages' ? 'proto-amber' : 'proto-blueGrey';
    var names = {};
    ((d && d.accounts) || []).forEach(function (a) { names[a.id] = a.name; });
    var chainLabel = rule.chain && rule.chain.length
      ? rule.chain.map(function (id) { return names[id] || id; }).join(' \u2192 ')
      : 'global account order';

    return '<div class="rule-row" data-model="' + escapeHtml(model) + '">' +
      '<span class="rule-icon">' + icon(isWildcard ? 'infinity' : 'route', 18) + '</span>' +
      '<div class="rule-main">' +
      '<div class="rule-title">' + escapeHtml(isWildcard ? '* (default)' : model) +
      (protocol ? ' <span class="protocol-chip ' + protoCls + '">' + escapeHtml(protocol) + '</span>' : '') + '</div>' +
      '<div class="rule-sub">' + escapeHtml(isWildcard ? 'Default chain: ' : 'Chain: ') + escapeHtml(chainLabel) + '</div>' +
      '</div>' +
      '<div class="ar-actions">' +
      '<button class="icon-btn" data-action="edit" data-model="' + escapeHtml(model) + '" title="Edit rule">' + icon('edit', 16) + '</button>' +
      '<button class="icon-btn" data-action="delete" data-model="' + escapeHtml(model) + '" title="Delete rule">' + icon('trash', 16) + '</button>' +
      '</div></div>';
  }

  function wireRoutingView(d) {
    var r = (d && d.routing) || {};

    var pause = $('#routing-pause');
    if (pause) pause.addEventListener('change', function () {
      var target = pause.checked ? '/api/actions/pause' : '/api/actions/resume';
      api.post(target).then(function () {
        state.refresh();
        toast(pause.checked ? 'Routing paused' : 'Routing resumed', 'success');
      }).catch(function () {
        toast('Pause toggle failed', 'error');
        pause.checked = !pause.checked;
      });
    });

    var refresh = $('#routing-refresh');
    if (refresh) refresh.addEventListener('click', function () {
      refresh.classList.add('is-loading');
      refresh.disabled = true;
      api.post('/api/actions/refresh-models').then(function (res) {
        state.refresh();
        toast('Catalog refreshed: ' + (res && res.count || 0) + ' models', 'success');
      }).catch(function (err) {
        toast('Catalog refresh failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      }).finally(function () {
        refresh.classList.remove('is-loading');
        refresh.disabled = false;
      });
    });

    var add = $('#routing-add');
    if (add) add.addEventListener('click', function () { openRuleDialog(null, false, d); });

    $$('.rule-row [data-action]').forEach(function (btn) {
      btn.addEventListener('click', function () {
        var model = btn.getAttribute('data-model');
        var action = btn.getAttribute('data-action');
        var rules = (d.routing && d.routing.rules) || [];
        var rule = null;
        rules.forEach(function (x) { if (x.model === model) rule = x; });
        if (action === 'edit') openRuleDialog(rule, model === '*', d);
        else if (action === 'delete') {
          var next = rules.filter(function (x) { return x.model !== model; });
          api.put('/api/routing', { rules: next, preferred: (d.routing && d.routing.preferred) || '' })
            .then(function () {
              state.refresh();
              toast('Rule removed', 'success');
            }).catch(function (err) {
              toast('Delete failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
            });
        }
      });
    });
  }

  // openRuleDialog: model dropdown (hidden for wildcard) + ordered chain of
  // all accounts with checkboxes; Save disabled when the chain is empty.
  function openRuleDialog(rule, isWildcard, d) {
    d = d || state.data;
    var models = (d && d.models) || [];
    var accounts = (d && d.accounts) || [];
    var rules = (d && d.routing && d.routing.rules) || [];
    var preferred = (d && d.routing && d.routing.preferred) || '';
    var editing = !!rule;

    var st = {
      model: rule ? rule.model : '',
      chain: (rule && rule.chain) ? rule.chain.slice() : [],
      included: {},
      dirty: false
    };
    (rule && rule.chain || []).forEach(function (id) { st.included[id] = true; });

    var holder = document.createElement('div');
    holder.className = 'rule-dialog';
    var dlg = openModal(isWildcard ? 'Default chain (*)' : (editing ? 'Edit rule' : 'Add rule'), holder, { width: '480px' });

    function render() {
      var html = '';
      if (!isWildcard) {
        html += '<div class="field"><label class="field-label">Model</label>' +
          '<div class="select-wrap"><select class="field-select" id="rule-model">' +
          '<option value="">Select a model\u2026</option>' +
          models.map(function (m) {
            return '<option value="' + escapeHtml(m) + '"' + (m === st.model ? ' selected' : '') + '>' + escapeHtml(m) + '</option>';
          }).join('') + '</select></div></div>';
      }
      html += '<div class="field"><label class="field-label">Ordered chain (checked, top = preferred)</label>' +
        '<div class="chain-list" id="chain-list">' +
        accounts.map(function (a, i) {
          var on = !!st.included[a.id];
          return '<div class="chain-row' + (on ? ' checked' : '') + '" data-id="' + escapeHtml(a.id) + '">' +
            '<label class="chain-check"><input type="checkbox" data-id="' + escapeHtml(a.id) + '"' + (on ? ' checked' : '') + '><span></span></label>' +
            '<span class="chain-name">' + escapeHtml(a.name) + '</span>' +
            '<span class="chain-actions">' +
            '<button class="icon-btn chain-up" data-id="' + escapeHtml(a.id) + '" title="Move up">' + icon('chevron-up', 14) + '</button>' +
            '<button class="icon-btn chain-down" data-id="' + escapeHtml(a.id) + '" title="Move down">' + icon('chevron-down', 14) + '</button>' +
            '</span></div>';
        }).join('') + '</div></div>';
      holder.innerHTML = html;

      var footer = document.createElement('div');
      footer.className = 'modal-footer';
      var cancel = document.createElement('button');
      cancel.className = 'btn';
      cancel.textContent = 'Cancel';
      cancel.addEventListener('click', dlg.close);
      footer.appendChild(cancel);
      var save = document.createElement('button');
      save.className = 'btn btn-primary';
      save.textContent = 'Save';
      save.disabled = st.chain.length === 0;
      save.addEventListener('click', function () {
        var model = isWildcard ? '*' : ($('#rule-model').value || st.model);
        if (!model) { toast('Pick a model', 'error'); return; }
        var next = rules.filter(function (x) { return x.model !== (editing ? rule.model : model); });
        if (isWildcard) next = next.filter(function (x) { return x.model !== '*'; });
        var specific = next.filter(function (x) { return x.model !== '*'; });
        specific.push({ model: model, chain: st.chain });
        specific.sort(function (a, b) { return a.model < b.model ? -1 : a.model > b.model ? 1 : 0; });
        var wildcards = next.filter(function (x) { return x.model === '*'; });
        if (isWildcard) wildcards = [{ model: '*', chain: st.chain }];
        var full = specific.concat(wildcards);
        api.put('/api/routing', { rules: full, preferred: preferred }).then(function () {
          dlg.close();
          state.refresh();
          toast('Routing saved', 'success');
        }).catch(function (err) {
          toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
        });
      });
      footer.appendChild(save);

      // Replace the previous footer (the chain list re-renders in place).
      var oldFooter = $('.modal-footer', dlg.body);
      if (oldFooter) oldFooter.remove();
      dlg.body.appendChild(footer);

      // Wire chain interactions.
      $$('.chain-check input', holder).forEach(function (cb) {
        cb.addEventListener('change', function () {
          var id = cb.getAttribute('data-id');
          st.included[id] = cb.checked;
          if (cb.checked) {
            if (st.chain.indexOf(id) < 0) st.chain.push(id);
          } else {
            st.chain = st.chain.filter(function (x) { return x !== id; });
          }
          render();
        });
      });
      $$('.chain-up', holder).forEach(function (btn) {
        btn.addEventListener('click', function () {
          moveChain(btn.getAttribute('data-id'), -1);
        });
      });
      $$('.chain-down', holder).forEach(function (btn) {
        btn.addEventListener('click', function () {
          moveChain(btn.getAttribute('data-id'), 1);
        });
      });
    }

    // moveChain reorders st.chain by one step (only among checked rows).
    function moveChain(id, dir) {
      var idx = st.chain.indexOf(id);
      if (idx < 0) return;
      var target = idx + dir;
      if (target < 0 || target >= st.chain.length) return;
      var tmp = st.chain[idx];
      st.chain[idx] = st.chain[target];
      st.chain[target] = tmp;
      render();
    }

    render();
  }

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
