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

    // Live line placeholder (Phase 4 fills the animated row).
    html += '<div class="card live-card"><div class="card-header">' +
      '<h3>' + icon('bolt', 16) + ' Live</h3>' +
      '<button class="btn btn-ghost btn-sm" data-action="open-log">Request log</button></div>' +
      '<div class="live-empty">No requests yet \u2014 proxied traffic will stream here.</div></div>';
    return html;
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
    // Mount gauges.
    $$('#view .gauge-wrap').forEach(function (wrap) {
      var pct = Number(wrap.getAttribute('data-percent')) || 0;
      var g = Gauge(pct, { size: 72, stroke: 7, className: 'gauge-' + FMT.quotaLevel(pct, 'ok') });
      wrap.appendChild(g);
    });
  }

  registerView('dashboard', function (d) {
    var html = renderDashboard(d);
    var view = viewEl;
    view.innerHTML = html;
    wireDashboard();
  });

  registerView('statistics', stubView(5, 'Statistics'));
  registerView('accounts', stubView(6, 'Accounts'));
  registerView('routing', stubView(7, 'Routing'));
  registerView('settings', stubView(8, 'Settings'));
  registerView('models', stubView(9, 'Models'));

  // ------------------------------------------------------------------
  document.addEventListener('DOMContentLoaded', boot);
})();
