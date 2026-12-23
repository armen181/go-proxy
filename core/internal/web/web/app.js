// GoProxy web UI — boot, hash router, view registry, event wiring, login/
// logout flow, toasts + modals. Plain script (no modules): load order is
// icons.js → format.js → charts.js → api.js → state.js → app.js.
(function () {
  'use strict';

  var $ = function (sel, root) { return (root || document).querySelector(sel); };
  var $$ = function (sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); };

  var loginScreen, appShell, viewEl, navItems, toastStack, modalRoot;

  // One-line summary of a POST /api/actions/refresh-models reply: the model
  // count per provider, with any provider's own error appended.
  function catalogRefreshSummary(res) {
    var parts = [];
    var names = [['opencode', 'OpenCode'], ['open-design', 'Open-Design'], ['commandcode', 'Command Code']];
    names.forEach(function (n) {
      var p = (res && res[n[0]]) || {};
      var part = n[1] + ' ' + (p.models || 0);
      if (p.error) part += ' (' + p.error + ')';
      parts.push(part);
    });
    return 'Catalog refreshed: ' + parts.join(', ');
  }

  // ------------------------------------------------------------------
  // Toasts
  // ------------------------------------------------------------------
  // errorsCleared is the "Clear errors" mark (RFC3339, '' when none) as the
  // last stats reply gave it, and the mark before this page's last clear
  // (null when this page did not clear), which Undo sends back.
  var errorsCleared = { at: '', previous: null };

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
  // openModals is the stack of open dialogs; Escape closes the top-most one.
  var openModals = [];
  // Keyboard activation for role="button" elements (KPI cards, sortable
  // headers, clickable rows): Enter and Space behave like a click.
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Enter' && e.key !== ' ') return;
    var t = e.target;
    if (!t || !t.getAttribute || t.getAttribute('role') !== 'button') return;
    if (t.tagName === 'BUTTON' || t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT') return;
    e.preventDefault();
    t.click();
  });

  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape' || !openModals.length) return;
    e.preventDefault();
    var top = openModals[openModals.length - 1];
    if (top.canDismiss && !top.canDismiss()) return;
    top.close();
  });

  function openModal(title, bodyEl, opts) {
    opts = opts || {};
    var opener = document.activeElement;
    // dismissible: false only keeps a click beside the dialog from closing it.
    // locked (setDismissible(false)) keeps it open until its own button closes it.
    var locked = false;
    var overlay = document.createElement('div');
    overlay.className = 'modal-backdrop';
    var box = document.createElement('div');
    box.className = 'modal';
    box.setAttribute('role', 'dialog');
    box.setAttribute('aria-modal', 'true');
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

    var entry = null;
    function closeModal() {
      if (entry === null) return;
      entry = null;
      openModals = openModals.filter(function (m) { return m.close !== closeModal; });
      overlay.remove();
      if (opts.onClose) opts.onClose();
      // Return focus to whatever opened the dialog, if it is still on the page.
      if (opener && opener.focus && document.body.contains(opener)) opener.focus();
    }
    entry = { close: closeModal };
    entry.canDismiss = function () { return !locked; };
    openModals.push(entry);
    closeBtn.addEventListener('click', function () { if (!locked) closeModal(); });
    overlay.addEventListener('click', function (e) {
      if (e.target === overlay && opts.dismissible !== false && !locked) closeModal();
    });
    closeBtn.focus();
    // setDismissible(false) keeps the dialog open until its own button closes it
    // (Escape, the close button and a click beside it are then ignored).
    return {
      close: closeModal, overlay: overlay, body: bodyWrap,
      setDismissible: function (v) {
        locked = !v;
        closeBtn.hidden = locked;
      }
    };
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
  // The pages behind the phone tab bar's "More" tab (the rest of the drawer).
  var MORE_VIEWS = ['accounts', 'routing', 'models', 'settings'];

  function currentRoute() {
    var h = location.hash.replace(/^#\/?/, '').split('?')[0];
    // #machines/<id> is the Remote PC page of the machines view.
    if (h.indexOf('machines/') === 0) h = 'machines';
    // hasOwnProperty guard: #/constructor etc. would otherwise resolve to a
    // prototype function.
    if (!Object.prototype.hasOwnProperty.call(views, h)) return 'dashboard';
    return h;
  }

  function renderView(animated) {
    var name = currentRoute();
    var render = views[name];
    if (!render) name = 'dashboard';
    CURRENT_VIEW = name;
    if (term && location.hash !== term.hash) termDispose();
    // The statistics auto-refresh timer only runs while the view is active.
    if (name !== 'statistics') stopStatsRefresh();
    if (name !== 'sessions') stopSessionsRefresh();
    if (name !== 'dashboard') stopDashTimer();
    if (name !== 'machines') stopMachinesTimer();
    navItems.forEach(function (item) {
      var active = item.getAttribute('data-view') === name;
      item.classList.toggle('active', active);
      item.setAttribute('aria-current', active ? 'page' : 'false');
      if (active) {
        var topTitle = $('#topbar-title');
        if (topTitle) topTitle.textContent = item.querySelector('.nav-label').textContent;
      }
    });
    // Phone tab bar: the current tab is marked; "More" is marked when the
    // current page is one of the drawer's own pages.
    $$('#tabbar .tab-item[data-view]').forEach(function (tab) {
      var on = tab.getAttribute('data-view') === name;
      tab.classList.toggle('active', on);
      if (on) tab.setAttribute('aria-current', 'page'); else tab.removeAttribute('aria-current');
    });
    var more = $('#tab-more');
    if (more) {
      var moreOn = MORE_VIEWS.indexOf(name) >= 0;
      more.classList.toggle('active', moreOn);
      if (moreOn) more.setAttribute('aria-current', 'page'); else more.removeAttribute('aria-current');
    }
    // The fadeUp animation runs only on real navigation (hash change, boot).
    // Data re-renders (the 2s stats refresh, SSE ticks) must NOT re-trigger
    // it — that caused the UI to blink on every state update.
    if (animated) {
      viewEl.classList.remove('fadeUp');
      // Force reflow so the animation restarts on repeated navigations.
      void viewEl.offsetWidth;
      viewEl.classList.add('fadeUp');
    }
    try {
      render(state.data);
    } catch (e) {
      viewEl.innerHTML = '<div class="error-state"><p>View error: ' + escapeHtml(String(e && e.message || e)) + '</p></div>';
    }
    markTitleDup();
  }

  // Phone: the top bar already shows the page title, so the view's own heading
  // (and its sub line) is hidden when it says the same thing (mobile.css).
  function markTitleDup() {
    var h = $('#view .view-header h2');
    var top = $('#topbar-title');
    var same = !!(h && top && h.textContent.trim() === top.textContent.trim());
    viewEl.classList.toggle('title-dup', same);
  }

  // ------------------------------------------------------------------
  // Topbar + nav state
  // ------------------------------------------------------------------
  // Mobile nav drawer open state lives on #app-shell as a class (CSP-safe).
  function setNavOpen(open) {
    var shell = $('#app-shell');
    if (!shell) return;
    shell.classList.toggle('nav-open', !!open);
    var btn = $('#nav-toggle');
    if (btn) btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    var more = $('#tab-more');
    if (more) more.setAttribute('aria-expanded', open ? 'true' : 'false');
  }

  function updateTopbar() {
    var d = state.data;
    var dot = $('#topbar .status-dot');
    var text = $('#topbar .status-text');
    var versionEl = $('#core-version');
    var livePill = $('#live-pill');
    var linksEl = $('#status-links');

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

    // Helper links next to the status line: agent skills, and the Models page
    // of this web UI. The proxy speaks http, so the links use http unless the
    // owner set a public URL; the host is the one this page was opened with.
    if (linksEl) {
      if (state.live && d) {
        var port = (d.settings && d.settings.proxyPort) || 4880;
        var pubUrl = state.opencode && state.opencode.publicURL;
        var host = location.hostname;
        if (host.indexOf(':') >= 0) host = '[' + host + ']';
        var base = pubUrl ? String(pubUrl).replace(/\/+$/, '') : 'http://' + host + ':' + port;
        var items = [
          ['/skills', 'Agent skills index (JSON)'],
          ['/skill.md', 'Agent skill: how to configure a coding agent'],
          ['/llms.txt', 'llms.txt index'],
          ['#/models', 'Models in this web UI']
        ];
        linksEl.innerHTML = items.map(function (it) {
          if (it[0].charAt(0) === '#') {
            return '<a class="status-link" href="' + escapeHtml(it[0]) + '" title="' + escapeHtml(it[1]) + '">' +
              escapeHtml(it[0]) + '</a>';
          }
          var url = base + it[0];
          return '<a class="status-link" href="' + escapeHtml(url) + '" target="_blank" rel="noopener" title="' +
            escapeHtml(it[1] + ' \u2014 ' + url) + '">' + escapeHtml(it[0]) + '</a>';
        }).join(' ');
      } else {
        linksEl.innerHTML = '';
      }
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
  // note says why the login is needed, in place of the usual line.
  function showLogin(note) {
    termDispose();
    $('.login-sub').textContent = note || 'Sign in with your username and password';
    appShell.hidden = true;
    loginScreen.hidden = false;
    // Brand glyphs: the login clock and the rail logo are plain <span>s that
    // get their inline SVG here (they are not wired in the static HTML).
    var clock = $('#login-clock');
    if (clock) clock.innerHTML = icon('clock', 28);
    var logo = $('#rail-logo');
    if (logo) logo.innerHTML = icon('clock', 18);
    // Prefill the username from the last successful login (falling back to
    // the last known state's adminUsername). The password field is always
    // cleared.
    var uname = $('#login-username');
    var known = localStorage.getItem('goproxy.user') ||
      (state.data && state.data.settings && state.data.settings.adminUsername);
    uname.value = known || '';
    $('#login-password').value = '';
    uname.focus();
  }

  // Notification bell: last 50 notification entries from
  // GET /api/events/history, updated live by the notification SSE event.
  var notifItems = [];
  function notifSeenMs() {
    try { return Number(localStorage.getItem('goproxy.notif.seen')) || 0; } catch (e) { return 0; }
  }
  function renderNotifBadge() {
    var badge = $('#notif-badge');
    if (!badge) return;
    var seen = notifSeenMs();
    var n = 0;
    notifItems.forEach(function (e) {
      var t = Date.parse(e.time || '');
      if (isFinite(t) && t > seen) n++;
    });
    if (n > 0) { badge.hidden = false; badge.textContent = n > 99 ? '99+' : String(n); }
    else badge.hidden = true;
  }
  function fetchNotifications() {
    if (!api.getSession()) return Promise.resolve();
    return api.get('/api/events/history', { query: { limit: 50 }, quiet: true }).then(function (r) {
      notifItems = (r && r.events) || [];
      renderNotifBadge();
    }).catch(function () {});
  }
  function openNotifications() {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
    openModal('Notifications', holder, { width: '560px' });
    fetchNotifications().then(function () {
      if (!notifItems.length) {
        holder.innerHTML = '<div class="dlg-empty">No notifications yet. Here you see when no account can serve, a key is rejected, a session waits long, a request fails, or a Remote PC needs you.</div>';
        return;
      }
      holder.innerHTML = notifItems.map(function (e) {
        var t = e.time ? agoText(e.time) : '';
        return '<div class="notif-row"><div><span class="notif-title">' + escapeHtml(e.title || e.type || 'Notification') + '</span>' +
          '<span class="notif-meta">' + escapeHtml(t) + '</span></div>' +
          (e.message ? '<div class="notif-msg">' + escapeHtml(e.message) + '</div>' : '') + '</div>';
      }).join('');
      try { localStorage.setItem('goproxy.notif.seen', String(Date.now())); } catch (e2) {}
      renderNotifBadge();
    }).catch(function () { holder.innerHTML = '<div class="dlg-empty">Could not load notifications.</div>'; });
  }
  state.onNotification = function (ev) {
    if (!ev) return;
    notifItems.unshift({ time: ev.time || new Date().toISOString(), type: ev.type, title: ev.title || 'Notification', message: ev.message || '', severity: ev.severity });
    notifItems = notifItems.slice(0, 50);
    renderNotifBadge();
  };

  function showApp() {
    loginScreen.hidden = true;
    appShell.hidden = false;
    renderView(true); // initial paint: animate in once
    updateTopbar();
    fetchNotifications();
  }

  function doLogout() {
    var tok = api.getSession();
    state.disconnect();
    if (tok) {
      // POST FIRST (Authorization: Bearer is read at call time) so the server
      // actually invalidates the session; clearing the token before the POST
      // would send it unauthenticated and leave the session alive until TTL.
      api.post('/api/auth/logout', null, { quiet: true }).catch(function () {});
    }
    api.clearSession();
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
  // Phone viewport: the visible height and the on-screen keyboard
  // ------------------------------------------------------------------
  // visualViewport gives the area above the keyboard. It goes to CSS custom
  // properties on the root element (--vvh, --vvt, --kb): sheets and the
  // terminal read them in mobile.css. A focused text field with the keyboard up
  // sets kbd-open on the shell, which hides the tab bar.
  function isTextField(el) {
    if (!el || !el.tagName) return false;
    if (el.tagName === 'TEXTAREA' || el.tagName === 'SELECT') return true;
    if (el.tagName === 'INPUT') return !/^(checkbox|radio|range|button|submit|reset|file|color|hidden)$/.test(el.type);
    return !!el.isContentEditable;
  }

  function syncVisualViewport() {
    var vv = window.visualViewport;
    if (vv && vv.scale > 1.05) return; // zoomed in with two fingers, no keyboard
    var root = document.documentElement;
    var h = vv ? vv.height : window.innerHeight;
    var top = vv ? vv.offsetTop : 0;
    var kb = Math.max(0, window.innerHeight - h - top);
    root.style.setProperty('--vvh', Math.round(h) + 'px');
    root.style.setProperty('--vvt', Math.round(top) + 'px');
    root.style.setProperty('--kb', Math.round(kb) + 'px');
    var shell = $('#app-shell');
    if (shell) shell.classList.toggle('kbd-open', kb > 120 && isTextField(document.activeElement));
  }

  // ------------------------------------------------------------------
  // Theme: system preference by default, with a Light/Dark/System toggle in
  // Settings (localStorage key goproxy.theme).
  // ------------------------------------------------------------------
  function applyTheme() {
    var pref = 'system';
    try { pref = localStorage.getItem('goproxy.theme') || 'system'; } catch (e) {}
    if (pref !== 'light' && pref !== 'dark') pref = 'system';
    var dark = pref === 'dark';
    if (pref === 'system' && window.matchMedia) {
      dark = window.matchMedia('(prefers-color-scheme: dark)').matches;
    }
    document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light');
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute('content', dark ? '#0B1220' : '#1565C0');
    var sel = document.getElementById('set-theme');
    if (sel && sel.value !== pref) sel.value = pref;
    return pref;
  }
  applyTheme();
  if (window.matchMedia) {
    var themeQuery = window.matchMedia('(prefers-color-scheme: dark)');
    var onSystemTheme = function () {
      var pref = 'system';
      try { pref = localStorage.getItem('goproxy.theme') || 'system'; } catch (e) {}
      if (pref === 'system') applyTheme();
    };
    if (themeQuery.addEventListener) themeQuery.addEventListener('change', onSystemTheme);
    else if (themeQuery.addListener) themeQuery.addListener(onSystemTheme);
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
        setNavOpen(false);
        location.hash = '#/' + item.getAttribute('data-view');
      });
    });

    // --- mobile drawer (≤768px): hamburger, backdrop, Escape ---
    $('#nav-toggle').addEventListener('click', function () {
      setNavOpen(!$('#app-shell').classList.contains('nav-open'));
    });
    $('#nav-backdrop').addEventListener('click', function () { setNavOpen(false); });
    // --- phone tab bar: "More" opens the same drawer ---
    $('#tab-more').addEventListener('click', function () {
      setNavOpen(!$('#app-shell').classList.contains('nav-open'));
    });
    if (window.visualViewport) {
      window.visualViewport.addEventListener('resize', syncVisualViewport);
      window.visualViewport.addEventListener('scroll', syncVisualViewport);
    }
    window.addEventListener('resize', syncVisualViewport);
    document.addEventListener('focusin', syncVisualViewport);
    document.addEventListener('focusout', function () { setTimeout(syncVisualViewport, 50); });
    syncVisualViewport();
    document.addEventListener('keydown', function (e) {
      if (e.key === 'Escape' && $('#app-shell').classList.contains('nav-open')) setNavOpen(false);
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
      var username = $('#login-username').value.trim();
      var password = $('#login-password').value;
      if (!username || !password) return;
      err.hidden = true;
      var btn = $('#login-submit');
      btn.classList.add('is-loading');
      btn.disabled = true;
      api.post('/api/auth/login', { username: username, password: password }, { quiet: true }).then(function (res) {
        if (res && res.session) {
          if (res.mustChangePassword) {
            api.setSession(res.session);
            return showForceChangeModal(username, res.session, password);
          }
          api.setSession(res.session);
          // Remember the username so the next login screen prefills it.
          localStorage.setItem('goproxy.user', username);
          $('#login-password').value = '';
          // Session ready → refresh state, start SSE, show the app.
          return state.refresh().then(function () {
            state.connect();
            showApp();
            toast('Welcome back', 'success');
          });
        }
        throw new Error('no session returned');
      }).catch(function (err2) {
        var msg = 'Invalid username or password.';
        var data = err2 && err2.data;
        if (!err2 || !err2.status) {
          msg = 'Cannot reach GoProxy. Is the daemon running?';
        } else if (err2.status === 429) {
          var retry = (data && data.error && data.error.retryAfterSecs) || 600;
          msg = 'Too many failed attempts. Try again in ' + fmtLockout(retry) + '.';
        } else if (err2.status === 403) {
          msg = 'Login refused: this page is not allowed to sign in to GoProxy (origin not allowed).';
        } else if (err2.status === 421) {
          msg = 'Login refused: this address is not allowed to reach GoProxy (host not allowed).';
        } else if (err2.status === 400) {
          msg = 'Login failed: GoProxy could not read the login request.';
        } else if (err2.status >= 500) {
          msg = 'Login failed: GoProxy returned a server error (' + err2.status + ').';
        }
        err.textContent = msg;
        err.hidden = false;
      }).finally(function () {
        btn.classList.remove('is-loading');
        btn.disabled = false;
      });
    });

    // --- notification bell (topbar) ---
    var bellBtn = $('#notif-bell');
    if (bellBtn) bellBtn.addEventListener('click', openNotifications);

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
    api.onPasswordChangeRequired = function () {
      showForceChangeModal(localStorage.getItem('goproxy.user') || '', api.getSession(), '');
    };
    state.toast = toast;
    state.onSignin = signinToast;

    // --- state subscription: rerender current view + topbar ---
    // Two update modes (no more full-page flicker on every SSE event):
    //  - 'live' deltas (requests/quota/account-state) → in-place patch of the
    //    current view; views with nothing live to show are left untouched.
    //  - 'full' (navigation, config/route/model changes, resync) → re-render.
    state.onState(function (d, kind) {
      updateTopbar();
      if (kind === 'live') {
        patchCurrentView();
        return;
      }
      // Never wipe in-flight form input: while a text-like input/textarea/
      // select in the view has focus (settings commit on change/blur), skip
      // the full re-render — a state event would otherwise discard what the
      // user is typing. Checkbox/radio toggles are exempt: they commit on
      // change and must re-render immediately to show the new state.
      var ae = document.activeElement;
      if (ae && (
        (ae.tagName === 'TEXTAREA' || ae.tagName === 'SELECT') ||
        (ae.tagName === 'INPUT' && ae.type !== 'checkbox' && ae.type !== 'radio')
      )) return;
      renderView(false);
    });

    // patchCurrentView applies an in-place update for the active view. Views
    // without live content (routing, settings, models) are simply skipped —
    // their data is unaffected by request/quota/account events. Returns true
    // when a patch was applied.
    function patchCurrentView() {
      switch (CURRENT_VIEW) {
        case 'dashboard': return patchDashboard(state.data);
        case 'accounts': return patchAccounts(state.data);
        case 'statistics': return patchStatistics();
        case 'sessions': return patchSessions(false);
        default: return false;
      }
    }

    // --- hash router ---
    window.addEventListener('hashchange', function () { setNavOpen(false); renderView(true); });

    // --- boot: session check ---
    if (api.getSession()) {
      // Validate against the server: valid → app; invalid → login. Use the
      // Bearer header (api.get) instead of ?token= so the session never lands
      // in a URL / query string.
      api.get('/api/auth/session').then(function (res) {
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

  // forceChangeOpen guards against stacking the modal when several calls get
  // the 403 at once.
  var forceChangeOpen = false;

  // showForceChangeModal asks for a new password before anything else works.
  // currentPassword is prefilled when the user just typed it at login.
  function showForceChangeModal(username, session, currentPassword) {
    if (forceChangeOpen) return Promise.resolve(false);
    forceChangeOpen = true;
    var holder = document.createElement('div');
    holder.innerHTML =
      '<p class="confirm-text mb-12">Your password must be changed before you can continue.</p>' +
      '<div class="field"><label class="field-label">Current password</label><input type="password" id="force-current" class="field-input" value="' + escapeHtml(currentPassword || '') + '" autocomplete="current-password"></div>' +
      '<div class="field"><label class="field-label">New password</label><input type="password" id="force-new" class="field-input" placeholder="At least 12 characters, not \'admin\'" autocomplete="new-password"></div>' +
      '<div class="field"><label class="field-label">Confirm new password</label><input type="password" id="force-confirm" class="field-input" placeholder="Repeat new password" autocomplete="new-password"></div>' +
      '<div class="field-error" id="force-error" hidden></div>';
    var m = openModal('Change password', holder, { dismissible: false, width: '420px' });
    var errEl = $('#force-error', holder);
    function submitForceChange() {
      var np = $('#force-new', holder).value;
      var cp = $('#force-confirm', holder).value;
      var curPw = $('#force-current', holder).value;
      errEl.hidden = true;
      if (!curPw) { errEl.textContent = 'Enter your current password.'; errEl.hidden = false; return Promise.resolve(false); }
      if (!np || np.length < 12) { errEl.textContent = 'New password must be at least 12 characters.'; errEl.hidden = false; return Promise.resolve(false); }
      if (np === 'admin') { errEl.textContent = 'New password must not be \'admin\'.'; errEl.hidden = false; return Promise.resolve(false); }
      if (np !== cp) { errEl.textContent = 'Passwords do not match.'; errEl.hidden = false; return Promise.resolve(false); }
      return api.post('/api/auth/change-password', { currentPassword: curPw, newPassword: np }).then(function () {
        m.close();
        forceChangeOpen = false;
        localStorage.setItem('goproxy.user', username);
        $('#login-password').value = '';
        return state.refresh().then(function () { state.connect(); showApp(); toast('Password changed', 'success'); });
      }).catch(function (e) {
        var msg = (e && e.data && e.data.error) || 'Failed to change password';
        errEl.textContent = msg; errEl.hidden = false;
        return false;
      });
    }
    // Wire footer actions manually (openModal with no actions).
    var footer = document.createElement('div');
    footer.className = 'modal-footer';
    var btn = document.createElement('button');
    btn.className = 'btn btn-primary';
    btn.textContent = 'Change password';
    btn.addEventListener('click', function () { submitForceChange(); });
    holder.appendChild(footer);
    footer.appendChild(btn);
    // Allow Enter to submit.
    holder.addEventListener('keydown', function (e) { if (e.key === 'Enter') submitForceChange(); });
    return new Promise(function () {}); // block login chain — modal owns the flow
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

  // copyText writes to the clipboard with a fallback for non-secure contexts.
  function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(text);
    }
    return new Promise(function (resolve, reject) {
      var ta = document.createElement('textarea');
      ta.value = text;
      ta.className = 'copy-fallback';
      document.body.appendChild(ta);
      ta.select();
      try {
        if (document.execCommand('copy')) resolve();
        else reject(new Error('copy failed'));
      } catch (e) {
        reject(e);
      } finally {
        document.body.removeChild(ta);
      }
    });
  }

  // --- Phase 3 stub views (full renderers land in later phases) ---
  // (Removed in Phase 6: every view has a real renderer now.)

  // Dashboard: stub with live status line + account card placeholders. Full
  // gauges/live-line land in Phase 4; this already renders per-account
  // health so the shell has real data to chew on.
  // cacheGuardBannerInner lists sessions the cache guard stopped because
  // their prompt cache kept missing (each further request would re-send the
  // whole context at full price). Starting a new session in opencode is the
  // usual way out; Unblock lets this one continue anyway.
  function cacheGuardBannerInner(d) {
    var cg = (d && d.cacheGuard) || {};
    var blocked = cg.blocked || [];
    if (!blocked.length) return '';
    var rows = blocked.map(function (s) {
      var sid = String(s.id || '');
      var short = sid.length > 18 ? sid.slice(0, 8) + '\u2026' + sid.slice(-6) : sid;
      var wasted = s.wastedTokens >= 1e6 ? (s.wastedTokens / 1e6).toFixed(1) + 'M' : Math.round((s.wastedTokens || 0) / 1000) + 'k';
      var when = s.blockedAt ? new Date(s.blockedAt).toLocaleTimeString() : '';
      return '<div class="cg-row"><span class="cg-sid" title="' + escapeHtml(sid) + '">' + escapeHtml(short) + '</span>' +
        '<span class="muted">' + escapeHtml((s.model || '') + ' \u00b7 ' + (s.misses || 0) + '/' + (s.evaluated || 0) +
          ' misses \u00b7 ~' + wasted + ' tokens re-sent' + (s.cause ? ' \u00b7 cause: ' + s.cause : '') + (when ? ' \u00b7 at ' + when : '')) + '</span>' +
        '<button class="btn btn-ghost btn-sm" data-action="cg-unblock" data-sid="' + escapeHtml(sid) + '">Unblock</button></div>';
    }).join('');
    return '<div class="cg-banner"><div class="cg-title">' + icon('alert', 16) +
      ' Stopped ' + blocked.length + ' session' + (blocked.length > 1 ? 's' : '') +
      ': the prompt cache kept missing, so every request re-sent the whole context at full price. ' +
      'Start a new session in opencode, or unblock to continue. <a href="#/sessions">View sessions</a></div>' + rows + '</div>';
  }

  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('[data-action="cg-unblock"]');
    if (!btn) return;
    e.preventDefault();
    e.stopPropagation();
    var sid = btn.getAttribute('data-sid');
    btn.disabled = true;
    api.post('/api/cache-guard/sessions/' + encodeURIComponent(sid) + '/unblock')
      .then(function () { return state.refresh(); })
      .then(function () { toast('Session unblocked', 'success'); })
      .catch(function () { btn.disabled = false; toast('Unblock failed', 'error'); });
  });

  // ------------------------------------------------------------------
  // Sessions: opencode sessions of the last 25 hours + "Pause in peak hours"
  // ------------------------------------------------------------------
  var sessState = { data: null, error: '', timer: null, inflight: null, lastFetch: 0, open: {}, edit: null, expanded: {} };

  function sessionsLoadError(e) {
    if (!e || !e.status) return 'GoProxy is unreachable. Check that the daemon is running.';
    var d = e.data;
    if (d && d.error) return typeof d.error === 'string' ? d.error : (d.error.message || 'error');
    return e.message || ('HTTP ' + e.status);
  }

  function fetchSessions() {
    if (sessState.inflight) return sessState.inflight;
    sessState.inflight = api.get('/api/sessions', { quiet: true }).then(function (d) {
      sessState.data = d;
      sessState.error = '';
      sessState.lastFetch = Date.now();
    }).catch(function (e) {
      sessState.error = sessionsLoadError(e);
      throw e;
    }).finally(function () { sessState.inflight = null; });
    return sessState.inflight;
  }

  function startSessionsRefresh() {
    if (!sessState.timer) sessState.timer = setInterval(function () {
      if (CURRENT_VIEW === 'sessions') patchSessions(true);
    }, 15000);
  }

  function stopSessionsRefresh() {
    if (sessState.timer) { clearInterval(sessState.timer); sessState.timer = null; }
  }

  // patchSessions refreshes the list in place (throttled for live events).
  function patchSessions(force) {
    if (!force && Date.now() - sessState.lastFetch < 3000) return true;
    fetchSessions().then(paintSessions).catch(function () { paintSessions(true); });
    return true;
  }

  function paintSessions(force) {
    var el = $('#sess-body', viewEl);
    if (!el || CURRENT_VIEW !== 'sessions') return;
    if (sessState.edit && !force) return; // an hours editor is open
    var html = sessionsContentHTML();
    if (el._fp !== html) { el._fp = html; el.innerHTML = html; }
  }

  function sessionsContentHTML() {
    if (sessState.data) return sessionsBodyHTML(sessState.data);
    if (sessState.error) {
      return '<div class="error-state"><div class="error-icon">' + icon('alert', 26) + '</div>' +
        '<h3>Could not load sessions</h3><p>' + escapeHtml(sessState.error) + '</p>' +
        '<button class="btn btn-secondary btn-sm" data-action="sess-retry">Retry</button></div>';
    }
    return '<div class="empty-state"><div class="empty-icon">' + icon('clock', 28) + '</div><h3>Loading sessions\u2026</h3></div>';
  }

  function renderSessionsView() {
    viewEl.innerHTML = '<div class="view-header"><div><h2>Sessions</h2>' +
      '<p class="view-sub">opencode sessions that used GoProxy in the last 25 hours</p></div></div>' +
      '<div id="sess-body">' + sessionsContentHTML() + '</div>';
    startSessionsRefresh();
    fetchSessions().then(paintSessions).catch(function () { paintSessions(true); });
  }

  function timeAgo(iso) {
    var t = new Date(iso).getTime();
    if (!isFinite(t)) return '';
    var s = Math.max(0, Math.round((Date.now() - t) / 1000));
    if (s < 60) return 'just now';
    var m = Math.round(s / 60);
    if (m < 60) return m + ' min ago';
    var h = Math.floor(m / 60);
    return h + 'h ' + (m % 60) + 'm ago';
  }

  function localHM(d) {
    return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  }

  // dayLabel: "today", "tomorrow" or the weekday, in local time.
  function dayLabel(d) {
    var now = new Date();
    var a = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime();
    var b = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
    var diff = Math.round((b - a) / 86400000);
    if (diff === 0) return 'today';
    if (diff === 1) return 'tomorrow';
    return d.toLocaleDateString([], { weekday: 'long' });
  }

  function untilText(iso) {
    var ms = new Date(iso).getTime() - Date.now();
    if (!isFinite(ms) || ms <= 0) return 'now';
    var m = Math.round(ms / 60000);
    if (m < 60) return m + ' min';
    return Math.floor(m / 60) + 'h ' + (m % 60) + 'm';
  }

  // scheduleText renders the UTC windows in the browser's local time.
  function scheduleText(windows) {
    if (!windows || !windows.length) return 'No peak hours configured.';
    var DAYS = { mon: 'Mon', tue: 'Tue', wed: 'Wed', thu: 'Thu', fri: 'Fri', sat: 'Sat', sun: 'Sun', '*': 'Every day' };
    return windows.map(function (w) {
      var days = (w.days || []).map(function (d) { return DAYS[d] || d; });
      var dayTxt = days.join(', ') === 'Mon, Tue, Wed, Thu, Fri' ? 'Mon–Fri' : days.join(', ');
      var f = w.from.split(':'), t = w.to.split(':');
      var from = new Date(Date.UTC(2026, 0, 5, +f[0], +f[1])), to = new Date(Date.UTC(2026, 0, 5, +t[0], +t[1]));
      return dayTxt + ' ' + localHM(from) + '–' + localHM(to) + ' (' + w.from + '–' + w.to + ' UTC)';
    }).join(' · ');
  }

  function peakStripHTML(p) {
    p = p || {};
    var main;
    if (p.active) {
      var end = new Date(p.windowEnd);
      main = '<span class="peak-ic peak-on">' + icon('bolt', 16) + '</span><div><strong>DeepSeek peak hours now</strong> — until ' +
        escapeHtml(localHM(end)) + ' (' + escapeHtml(untilText(p.windowEnd)) + ' left). Sessions with “Pause in peak hours” are waiting and will continue by themselves.</div>';
    } else if (p.nextStart) {
      var ns = new Date(p.nextStart), ne = new Date(p.nextEnd);
      main = '<span class="peak-ic peak-off">' + icon('clock', 16) + '</span><div><strong>Off-peak now</strong> — next peak ' +
        escapeHtml(dayLabel(ns)) + ' ' + escapeHtml(localHM(ns)) + '–' + escapeHtml(localHM(ne)) + ' (in ' + escapeHtml(untilText(p.nextStart)) + ').</div>';
    } else {
      main = '<span class="peak-ic peak-off">' + icon('clock', 16) + '</span><div>No peak hours configured.</div>';
    }
    return '<div class="card peak-strip' + (p.active ? ' is-peak' : '') + '">' + main +
      '<details class="peak-sched"><summary>Schedule</summary><p>' + escapeHtml(scheduleText(p.windows)) +
      '</p><p class="muted">Peak pricing is 2× for ' + escapeHtml((p.models || []).join(', ') || 'DeepSeek') + ' models. Times shown in your local time.</p></details></div>';
  }

  function modelMatches(model, models) {
    var m = String(model || '').toLowerCase();
    return (models || []).some(function (p) { return p && m.indexOf(String(p).toLowerCase()) >= 0; });
  }

  function sessionStatus(s, p) {
    var h = s.pauseHours || p;
    if (s.blocked) return { cls: 'badge-red', text: 'Stopped by cache guard' };
    if (s.waiting) return { cls: 'badge-amber', text: (h.custom ? 'Waiting (pause hours)' : 'Waiting for off-peak') + ' \u00b7 continues ' + localHM(new Date(h.windowEnd)) };
    var idle = (Date.now() - new Date(s.lastSeen).getTime()) / 60000;
    if (idle < 10) return { cls: 'badge-green', text: 'Working' };
    return { cls: 'badge-grey', text: 'Idle' };
  }

  function sessionStats(s) {
    var bits = [];
    if (s.model) bits.push(s.model);
    bits.push('last active ' + timeAgo(s.lastSeen));
    bits.push(s.requests + ' request' + (s.requests === 1 ? '' : 's'));
    if (s.inputTokens) bits.push(FMT.compact(s.inputTokens + s.outputTokens) + ' tokens');
    if (s.cacheHitPct != null) bits.push('cache ' + s.cacheHitPct + '%');
    return bits.join(' · ');
  }

  function infoButtonHTML(s) {
    return '<button class="sess-info" data-action="sess-info" data-sid="' + escapeHtml(s.id) +
      '" title="Show full title" aria-label="Show full title">\u24D8</button>';
  }

  // sessionCompactHTML is one row for an idle session (details on demand).
  function sessionCompactHTML(s, st, applies) {
    return '<div class="card sess-card is-compact">' +
      '<div class="sess-compact">' +
      '<div class="sess-name" title="' + escapeHtml(s.id) + '">' + escapeHtml(s.name) + '</div>' + infoButtonHTML(s) +
      '<span class="sess-compact-meta muted">' + escapeHtml((s.model ? s.model + ' \u00b7 ' : '') + 'last active ' + timeAgo(s.lastSeen)) + '</span>' +
      '<span class="badge ' + st.cls + '">' + escapeHtml(st.text) + '</span>' +
      '<label class="sess-switch sess-switch-only" title="Pause in peak hours"><span class="switch"><input type="checkbox" data-sess-pause="' + escapeHtml(s.id) + '"' +
      (s.pausePeak ? ' checked' : '') + (applies ? '' : ' disabled') + ' aria-label="Pause in peak hours"><span class="track"></span></span></label>' +
      '<button class="btn btn-ghost btn-sm sess-details" data-action="sess-toggle" data-sid="' + escapeHtml(s.id) + '">' +
      icon('chevron-down', 14) + ' Details</button>' +
      '</div></div>';
  }

  // defaultsRowHTML is the switch for new sessions (under the peak strip).
  function defaultsRowHTML(d) {
    var on = !!(d && d.pauseNewSessions);
    return '<div class="card sess-defaults"><label class="sess-switch"><span class="switch"><input type="checkbox" data-sess-default' +
      (on ? ' checked' : '') + '><span class="track"></span></span>' +
      '<span><strong>Pause new sessions in peak hours</strong><br><span class="muted">New opencode sessions start with Pause in peak hours on. ' +
      'You can still change each session.</span></span></label></div>';
  }

  function sessionsBodyHTML(d) {
    d = d || {};
    var list = d.sessions || [];
    var p = d.peak || {};
    var html = peakStripHTML(p);
    if (d.enabled === false) return html + '<div class="empty-state"><h3>Session tracking is off</h3></div>';
    html += defaultsRowHTML(d.defaults);
    var byId = {};
    list.forEach(function (s) { byId[s.id] = s; });
    var kids = {};
    var tops = [];
    list.forEach(function (s) {
      if (s.parentId && byId[s.parentId]) (kids[s.parentId] = kids[s.parentId] || []).push(s);
      else tops.push(s);
    });
    if (!tops.length) {
      return html + '<div class="empty-state"><div class="empty-icon">' + icon('clock', 28) + '</div>' +
        '<h3>No opencode sessions in the last 25 hours</h3>' +
        '<p>Sessions appear here as soon as opencode sends a request through GoProxy.</p></div>';
    }
    html += '<div class="sess-list">';
    tops.forEach(function (s) {
      var st = sessionStatus(s, p);
      var subs = kids[s.id] || [];
      var hrs = s.pauseHours || { custom: false, windows: p.windows, active: p.active, windowEnd: p.windowEnd };
      var applies = hrs.custom || !s.model || modelMatches(s.model, p.models);
      var hint;
      if (!applies) hint = 'Only DeepSeek has peak pricing \u2014 this session uses ' + s.model + '. Set custom hours to pause it anyway.';
      else if (s.waiting) hint = 'Waiting now; opencode continues by itself at ' + localHM(new Date(hrs.windowEnd)) + '.';
      else if (s.pausePeak && hrs.active) hint = 'Pause hours now \u2014 the next request will wait until ' + localHM(new Date(hrs.windowEnd)) + '.';
      else hint = 'During its pause hours opencode waits and continues by itself afterwards \u2014 no need to type \u201ccontinue\u201d.';
      var idleCard = st.text === 'Idle';
      if (idleCard && !sessState.expanded[s.id] && !(sessState.edit && sessState.edit.id === s.id)) {
        html += sessionCompactHTML(s, st, applies);
        return;
      }
      html += '<div class="card sess-card' + (s.waiting ? ' is-waiting' : '') + (s.blocked ? ' is-blocked' : '') + '">' +
        '<div class="sess-head"><div class="sess-name" title="' + escapeHtml(s.id) + '">' + escapeHtml(s.name) + '</div>' + infoButtonHTML(s) +
        '<span class="badge ' + st.cls + '">' + escapeHtml(st.text) + '</span></div>' +
        '<div class="sess-meta muted">' + escapeHtml(sessionStats(s)) + '</div>' +
        '<div class="sess-controls">' +
        '<label class="sess-switch"><span class="switch"><input type="checkbox" data-sess-pause="' + escapeHtml(s.id) + '"' +
        (s.pausePeak ? ' checked' : '') + (applies ? '' : ' disabled') + '><span class="track"></span></span>' +
        '<span><strong>Pause in peak hours</strong><br><span class="muted">' + escapeHtml(hint) + '</span></span></label>' +
        '<div class="sess-actions">' +
        (s.waiting ? '<button class="btn btn-secondary btn-sm" data-action="sess-resume" data-sid="' + escapeHtml(s.id) + '">Resume now</button>' : '') +
        (s.blocked ? '<button class="btn btn-secondary btn-sm" data-action="cg-unblock" data-sid="' + escapeHtml(s.id) + '">Unblock</button>' : '') +
        (idleCard ? '<button class="btn btn-ghost btn-sm" data-action="sess-toggle" data-sid="' + escapeHtml(s.id) + '">Collapse</button>' : '') +
        '</div></div>' + pauseHoursLine(s, hrs);
      if (subs.length) {
        var open = !!sessState.open[s.id];
        html += '<button class="sess-subs-toggle" data-action="sess-subs" data-sid="' + escapeHtml(s.id) + '">' +
          icon(open ? 'chevron-down' : 'chevron-up', 14) + ' ' + subs.length + ' subagent' + (subs.length === 1 ? '' : 's') +
          ' <span class="muted">· follow this session’s switch</span></button>';
        if (open) {
          html += '<ul class="sess-subs">' + subs.map(function (c) {
            var cs = sessionStatus(c, p);
            return '<li><span class="sess-sub-name">' + escapeHtml(c.name) + '</span> <span class="badge ' + cs.cls + '">' +
              escapeHtml(cs.text) + '</span> <span class="muted">' + escapeHtml(sessionStats(c)) + '</span></li>';
          }).join('') + '</ul>';
        }
      }
      html += '</div>';
    });
    return html + '</div>';
  }

  // One set of delegated handlers (the list is re-rendered in place).
  document.addEventListener('change', function (e) {
    var cb = e.target;
    if (!cb || !cb.getAttribute || !cb.getAttribute('data-sess-pause')) return;
    var sid = cb.getAttribute('data-sess-pause');
    var on = cb.checked;
    cb.disabled = true;
    api.put('/api/sessions/' + encodeURIComponent(sid), { pausePeak: on }).then(function () {
      toast(on ? 'This session will wait during peak hours' : 'Peak-hour pause off for this session', 'success');
      return fetchSessions().then(function () { paintSessions(true); });
    }).catch(function () {
      cb.checked = !on;
      cb.disabled = false;
      toast('Could not change the setting', 'error');
    });
  });

  document.addEventListener('change', function (e) {
    var cb = e.target;
    if (!cb || !cb.hasAttribute || !cb.hasAttribute('data-sess-default')) return;
    var on = cb.checked;
    cb.disabled = true;
    api.put('/api/sessions/defaults', { pauseNewSessions: on }).then(function () {
      toast(on ? 'New sessions will start paused in peak hours' : 'New sessions will not start paused', 'success');
      return fetchSessions().then(function () { paintSessions(true); });
    }).catch(function () {
      cb.checked = !on;
      cb.disabled = false;
      toast('Could not change the setting', 'error');
    });
  });

  // showSessionInfo opens the full title, first prompt and facts of a session.
  function showSessionInfo(sid) {
    var s = ((sessState.data && sessState.data.sessions) || []).filter(function (x) { return x.id === sid; })[0];
    if (!s) return;
    var holder = document.createElement('div');
    holder.className = 'sess-info-body';
    var rows = [];
    if (s.title) rows.push(['Title', s.title, false]);
    rows.push(['First prompt', s.firstPromptFull || s.firstPrompt || '\u2014', true]);
    rows.push(['Model', s.model || '\u2014', false]);
    rows.push(['Session ID', s.id, false]);
    rows.push(['First seen', s.firstSeen ? new Date(s.firstSeen).toLocaleString() : '\u2014', false]);
    rows.forEach(function (r) {
      var row = document.createElement('div');
      row.className = 'sess-info-row';
      var k = document.createElement('div');
      k.className = 'sess-info-key muted';
      k.textContent = r[0];
      var v = document.createElement('div');
      v.className = 'sess-info-val' + (r[2] ? ' sess-info-prompt' : '');
      v.textContent = r[1];
      row.appendChild(k);
      row.appendChild(v);
      holder.appendChild(row);
    });
    openModal(s.name || 'Session', holder, { width: '640px' });
  }

  document.addEventListener('click', function (e) {
    var el = e.target.closest && e.target.closest('[data-action="sess-info"],[data-action="sess-toggle"]');
    if (!el) return;
    e.preventDefault();
    var sid = el.getAttribute('data-sid');
    if (el.getAttribute('data-action') === 'sess-info') { showSessionInfo(sid); return; }
    sessState.expanded[sid] = !sessState.expanded[sid];
    readHoursEditor();
    paintSessions(true);
  });

  document.addEventListener('click', function (e) {
    var el = e.target.closest && e.target.closest('[data-action="sess-retry"]');
    if (!el) return;
    e.preventDefault();
    el.disabled = true;
    sessState.error = '';
    el.textContent = 'Retrying\u2026';
    fetchSessions().then(function () { paintSessions(true); }).catch(function () { paintSessions(true); });
  });

  document.addEventListener('click', function (e) {
    var el = e.target.closest && e.target.closest('[data-action="sess-resume"],[data-action="sess-subs"]');
    if (!el) return;
    e.preventDefault();
    var sid = el.getAttribute('data-sid');
    if (el.getAttribute('data-action') === 'sess-subs') {
      sessState.open[sid] = !sessState.open[sid];
      paintSessions();
      return;
    }
    el.disabled = true;
    api.post('/api/sessions/' + encodeURIComponent(sid) + '/resume').then(function () {
      toast('Resumed — this session runs now, during peak hours', 'success');
      return fetchSessions().then(function () { paintSessions(true); });
    }).catch(function () { el.disabled = false; toast('Resume failed', 'error'); });
  });

  // ---- per-session pause hours (windows are UTC; shown/edited in local time)
  var DAY_KEYS = ['mon', 'tue', 'wed', 'thu', 'fri', 'sat', 'sun'];
  var DAY_NAMES = { mon: 'Mon', tue: 'Tue', wed: 'Wed', thu: 'Thu', fri: 'Fri', sat: 'Sat', sun: 'Sun' };

  function pad2(n) { return n < 10 ? '0' + n : String(n); }

  // Reference week: Monday 2026-01-05 (UTC). Local conversions go through it.
  function utcSpecToLocal(day, hhmm) {
    var i = day === '*' ? 0 : DAY_KEYS.indexOf(day);
    var t = hhmm.split(':');
    var d = new Date(Date.UTC(2026, 0, 5 + i, +t[0], +t[1]));
    return { day: DAY_KEYS[(d.getDay() + 6) % 7], hm: pad2(d.getHours()) + ':' + pad2(d.getMinutes()) };
  }

  function hoursSummary(windows) {
    if (!windows || !windows.length) return 'none';
    var groups = {};
    windows.forEach(function (w) {
      (w.days || []).forEach(function (d) {
        (d === '*' ? DAY_KEYS : [d]).forEach(function (dd) {
          var a = utcSpecToLocal(dd, w.from), b = utcSpecToLocal(dd, w.to);
          var key = a.hm + '–' + b.hm;
          (groups[key] = groups[key] || []).push(a.day);
        });
      });
    });
    return Object.keys(groups).map(function (k) {
      var ds = groups[k].filter(function (v, i, arr) { return arr.indexOf(v) === i; })
        .sort(function (x, y) { return DAY_KEYS.indexOf(x) - DAY_KEYS.indexOf(y); });
      var label = ds.join(',') === 'mon,tue,wed,thu,fri' ? 'Mon–Fri' :
        ds.length === 7 ? 'Every day' : ds.map(function (d) { return DAY_NAMES[d]; }).join(', ');
      return label + ' ' + k;
    }).join(' · ');
  }

  function pauseHoursLine(s, hrs) {
    var editing = sessState.edit && sessState.edit.id === s.id;
    var line = '<div class="sess-hours"><span class="muted">Pause hours:</span> ' +
      (hrs.custom ? '<strong>Custom</strong> — ' : 'DeepSeek peak — ') + escapeHtml(hoursSummary(hrs.windows)) +
      ' <span class="muted">(your time)</span>' +
      (editing ? '' : ' <button class="btn-link" data-action="sess-hours-edit" data-sid="' + escapeHtml(s.id) + '">Change</button>') + '</div>';
    if (!editing) return line;
    var e = sessState.edit;
    var off = e.mode === 'custom' ? '' : ' disabled';
    var dayBoxes = DAY_KEYS.map(function (d) {
      return '<label class="sess-day"><input type="checkbox" data-hours-day="' + d + '"' + (e.days.indexOf(d) >= 0 ? ' checked' : '') + off + '> ' + DAY_NAMES[d] + '</label>';
    }).join('');
    return line + '<div class="sess-hours-editor" data-sid="' + escapeHtml(s.id) + '">' +
      '<label class="sess-radio"><input type="radio" name="hours-mode" value="default"' + (e.mode === 'default' ? ' checked' : '') +
      '> DeepSeek peak hours <span class="muted">(default)</span></label>' +
      '<label class="sess-radio"><input type="radio" name="hours-mode" value="custom"' + (e.mode === 'custom' ? ' checked' : '') +
      '> Custom hours for this session</label>' +
      '<div class="sess-hours-custom' + (e.mode === 'custom' ? '' : ' is-disabled') + '">' +
      '<label>From <input type="time" class="field-input" data-hours-from value="' + escapeHtml(e.from) + '"' + off + '></label>' +
      '<label>To <input type="time" class="field-input" data-hours-to value="' + escapeHtml(e.to) + '"' + off + '></label>' +
      '<div class="sess-days">' + dayBoxes + '</div>' +
      '<p class="muted">Your local time. Custom hours pause this session whatever model it uses; its subagents follow.</p></div>' +
      '<div class="sess-hours-buttons"><button class="btn btn-ghost btn-sm" data-action="sess-hours-cancel">Cancel</button>' +
      '<button class="btn btn-primary btn-sm" data-action="sess-hours-save" data-sid="' + escapeHtml(s.id) + '">Save</button></div></div>';
  }

  // localToUTCWindows converts local days + from/to into UTC window specs
  // (a range crossing UTC midnight is expressed as from > to).
  function localToUTCWindows(days, from, to) {
    var f = from.split(':'), t = to.split(':');
    var mins = ((+t[0] * 60 + +t[1]) - (+f[0] * 60 + +f[1]) + 1440) % 1440;
    if (mins === 0) return null;
    var groups = {};
    days.forEach(function (d) {
      var i = DAY_KEYS.indexOf(d);
      var start = new Date(2026, 0, 5 + i, +f[0], +f[1]); // local Monday 2026-01-05 + i
      var end = new Date(start.getTime() + mins * 60000);
      var day = DAY_KEYS[(start.getUTCDay() + 6) % 7];
      var key = pad2(start.getUTCHours()) + ':' + pad2(start.getUTCMinutes()) + '-' + pad2(end.getUTCHours()) + ':' + pad2(end.getUTCMinutes());
      (groups[key] = groups[key] || []).push(day);
    });
    return Object.keys(groups).map(function (k) {
      var p = k.split('-');
      return { days: groups[k], from: p[0], to: p[1] };
    });
  }

  function openHoursEditor(sid) {
    sessState.expanded[sid] = true;
    var s = ((sessState.data && sessState.data.sessions) || []).filter(function (x) { return x.id === sid; })[0];
    var hrs = (s && s.pauseHours) || {};
    var e = { id: sid, mode: hrs.custom ? 'custom' : 'default', from: '10:00', to: '14:00', days: ['mon', 'tue', 'wed', 'thu', 'fri'] };
    if (hrs.custom && hrs.windows && hrs.windows.length) {
      var w0 = hrs.windows[0], d0 = w0.days[0] === '*' ? 'mon' : w0.days[0];
      e.from = utcSpecToLocal(d0, w0.from).hm;
      e.to = utcSpecToLocal(d0, w0.to).hm;
      e.days = [];
      hrs.windows.forEach(function (ww) {
        (ww.days || []).forEach(function (d) {
          (d === '*' ? DAY_KEYS : [d]).forEach(function (dd) {
            var ld = utcSpecToLocal(dd, ww.from).day;
            if (e.days.indexOf(ld) < 0) e.days.push(ld);
          });
        });
      });
    }
    sessState.edit = e;
    paintSessions(true);
  }

  function readHoursEditor() {
    var ed = $('.sess-hours-editor', viewEl);
    var e = sessState.edit;
    if (!ed || !e) return e;
    var m = ed.querySelector('input[name="hours-mode"]:checked');
    e.mode = m ? m.value : e.mode;
    var f = ed.querySelector('[data-hours-from]'), t = ed.querySelector('[data-hours-to]');
    if (f && f.value) e.from = f.value;
    if (t && t.value) e.to = t.value;
    e.days = Array.prototype.slice.call(ed.querySelectorAll('[data-hours-day]:checked')).map(function (x) { return x.getAttribute('data-hours-day'); });
    return e;
  }

  document.addEventListener('change', function (e) {
    if (e.target && e.target.name === 'hours-mode') { readHoursEditor(); paintSessions(true); }
  });

  document.addEventListener('click', function (e) {
    var el = e.target.closest && e.target.closest('[data-action="sess-hours-edit"],[data-action="sess-hours-cancel"],[data-action="sess-hours-save"]');
    if (!el) return;
    e.preventDefault();
    var act = el.getAttribute('data-action');
    if (act === 'sess-hours-edit') { openHoursEditor(el.getAttribute('data-sid')); return; }
    if (act === 'sess-hours-cancel') { sessState.edit = null; paintSessions(true); return; }
    var ed = readHoursEditor();
    var payload;
    if (ed.mode === 'default') payload = { pauseWindows: null };
    else {
      if (!ed.days.length) { toast('Pick at least one day', 'error'); return; }
      var wins = localToUTCWindows(ed.days, ed.from, ed.to);
      if (!wins) { toast('From and To must differ', 'error'); return; }
      payload = { pauseWindows: wins };
    }
    el.disabled = true;
    api.put('/api/sessions/' + encodeURIComponent(ed.id), payload).then(function () {
      toast(ed.mode === 'default' ? 'Back to DeepSeek peak hours' : 'Custom pause hours saved', 'success');
      sessState.edit = null;
      return fetchSessions().then(function () { paintSessions(true); });
    }).catch(function (err) {
      el.disabled = false;
      toast('Could not save: ' + ((err && err.data && err.data.error) || 'error'), 'error');
    });
  });

  // sessionsSummaryHTML is the dashboard's one-line Sessions card.
  function sessionsSummaryHTML(d) {
    var s = d && d.sessions;
    if (!s || !s.enabled) return '';
    var p = s.peak || {};
    var bits = [s.active + ' session' + (s.active === 1 ? '' : 's') + ' in the last 25 h'];
    if (s.waiting) bits.push(s.waiting + ' waiting for off-peak');
    if (s.blocked) bits.push(s.blocked + ' stopped');
    var peakTxt = p.active ? 'Peak hours until ' + localHM(new Date(p.windowEnd)) :
      (p.nextStart ? 'Off-peak · next peak ' + dayLabel(new Date(p.nextStart)) + ' ' + localHM(new Date(p.nextStart)) : '');
    return '<a class="card sess-summary" href="#/sessions"><span class="peak-ic ' + (p.active ? 'peak-on' : 'peak-off') + '">' +
      icon(p.active ? 'bolt' : 'clock', 16) + '</span><span><strong>Sessions</strong> · ' + escapeHtml(bits.join(' · ')) +
      (peakTxt ? ' <span class="muted">· ' + escapeHtml(peakTxt) + '</span>' : '') + '</span><span class="sess-summary-go">Open →</span></a>';
  }

  // warningsBannerInner renders the daemon's startup warnings (for example a
  // bind that fell back to loopback because no auth is configured). An empty
  // list renders nothing.
  function warningsBannerInner(d) {
    var list = (d && d.warnings) || [];
    if (!list.length) return '';
    return '<div class="warn-banner" role="alert"><div class="warn-title">' + icon('alert', 16) +
      '<span>Attention needed</span></div>' +
      list.map(function (m) { return '<p class="warn-line">' + escapeHtml(m) + '</p>'; }).join('') + '</div>';
  }

  function renderDashboard(d) {
    var accounts0 = (d && d.accounts) || [];
    var preferred = (d && d.routing && d.routing.preferred) || '';
    var prefOptions = '<option value="">Auto (health + order)</option>' +
      accounts0.map(function (a) {
        return '<option value="' + escapeHtml(a.id) + '"' +
          (a.id === preferred ? ' selected' : '') + '>' +
          escapeHtml(a.name) + ' [' + escapeHtml(a.provider || 'opencode') + ']</option>';
      }).join('');
    var html = '<div class="view-header">' +
      '<div><h2>Dashboard</h2>' +
      '<p class="view-sub">Live quota overview for your provider accounts</p></div>' +
      '<div class="view-actions dash-actions">' +
      '<select class="field-select dash-pref" id="dash-preferred" title="Preferred account for un-pinned models">' + prefOptions + '</select>' +
      '<button class="btn btn-secondary dash-recheck" id="dash-recheck"><span>' + icon('refresh', 15) + '</span> Re-check</button>' +
      '</div></div>' +
      '<div id="dash-warnings">' + warningsBannerInner(d) + '</div>';

    if (!state.live) {
      return html + '<div class="error-state"><div class="error-icon">' + icon('alert', 26) + '</div>' +
        '<h3>Core not reachable</h3><p>The goproxyd daemon is not answering on the admin port.</p>' +
        '<button class="btn btn-primary" id="err-retry">Retry</button></div>';
    }

    html += '<div id="cg-banner">' + cacheGuardBannerInner(d) + '</div>';
    html += '<div id="sess-summary">' + sessionsSummaryHTML(d) + '</div>';
    html += '<div class="today-strip" id="dash-today">' + todayStripInner(dashToday.data) + '</div>';
    html += '<div id="dash-active" class="active-panel"></div>';

    var accounts = (d && d.accounts) || [];
    if (!accounts.length && !((d && d.groups) || []).length) {
      return html + '<div class="empty-state"><div class="empty-icon">' + icon('users', 28) + '</div>' +
        '<h3>No providers yet</h3>' +
        '<p>Add your first OpenCode Go or Command Code key, or a provider group, in the Accounts tab. Or bring back a GoProxy you had before.</p>' +
        '<div class="empty-actions"><a class="btn btn-primary" href="#/accounts">Add an account</a>' + RESTORE_BUTTON + '</div></div>';
    }

    html += '<div class="health-total" id="dash-health">' + healthLineHTML(d && d.health5m, 'All providers') + '</div>' +
      '<div class="health-total" id="dash-forecast">' + poolForecastHTML(d) + '</div>';

    // Provider group cards: aggregate quota across member accounts.
    var groups = (d && d.groups) || [];
    // Accounts that belong to a group are shown ONLY inside their group —
    // hide them from the individual account grid (they're already covered by
    // the group card's sum).
    var groupedIds = {};
    groups.forEach(function (g) {
      (g.accounts || []).forEach(function (id) { groupedIds[id] = true; });
    });
    var ungrouped = accounts.filter(function (a) { return !groupedIds[a.id]; });

    if (groups.length) {
      html += '<div class="group-grid">';
      groups.forEach(function (g) {
        html += groupCard(g, d);
      });
      html += '</div>';
    }

    if (ungrouped.length) {
      html += '<div class="account-grid">';
      ungrouped.forEach(function (a) {
        html += accountCard(a, d);
      });
      html += '</div>';
    }
    html += '<div class="card routing-summary" id="dash-routing">' + dashRoutingHTML(d) + '</div>';

    // Live line (Phase 4): the last ~6 proxied requests, animated.
    html += '<div class="card live-card"><div class="card-header">' +
      '<h3>' + icon('bolt', 16) + ' Live</h3>' +
      '<button class="btn btn-ghost btn-sm" data-action="open-log">Request log</button></div>' +
      '<div class="live-rows" data-count="' + escapeHtml(String((d.requests || []).length)) + '"></div>' +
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

  // dashRoutingHTML is the routing line: the existing routing wording, the
  // account that will serve the next un-pinned request (estimated from the
  // state snapshot) and a link to the Routing view.
  function dashRoutingHTML(d) {
    var next = nextAccountFor(d);
    var nextHTML = '';
    if (next && next.name) {
      nextHTML = ' <span class="routing-next">Next request \u2192 <strong>' + escapeHtml(next.name) + '</strong>' +
        (next.provider ? ' <span class="muted">(' + escapeHtml(next.provider) + ')</span>' : '') +
        (next.note ? ' <span class="muted">' + escapeHtml(next.note) + '</span>' : '') + '</span>';
    } else if (next) {
      nextHTML = ' <span class="routing-next muted">' + escapeHtml(next.note) + '</span>';
    }
    return icon('split', 16) + ' <span class="routing-text">' + escapeHtml(state.routingSummary(d)) + '.</span>' +
      nextHTML + ' <a class="routing-link" href="#/routing">Open Routing \u2192</a>';
  }

  // nextAccountFor estimates which account serves the next un-pinned request,
  // mirroring the router's flat order: the preferred account first, then the
  // global order. Strict pass = healthy and under the switch threshold; the
  // fallback pass accepts an over-threshold account that is not hard-limited.
  // Returns null when it cannot be known from the state.
  function nextAccountFor(d) {
    var r = d && d.routing;
    if (!r) return null;
    if (r.next) {
      if (!r.next.accountId) return { name: '', note: r.next.note || '', dependsOnModel: r.next.dependsOnModel };
      var prov = r.next.provider === 'commandcode' ? 'Command Code' : (r.next.provider === 'open-design' ? 'Open-Design' : 'OpenCode Go');
      return { name: r.next.accountName || r.next.accountId, provider: prov,
        note: r.next.bestEffort ? '(over the switch threshold)' : '' };
    }
    if (r.paused) return { name: '', note: 'routing is paused, requests are refused' };
    var groups = (d.groups || []).filter(function (g) { return g.enabled && !g.paused; });
    if (groups.length) return { name: '', note: 'depends on the model (provider groups decide)' };
    var accs = d.accounts || [];
    var byId = {};
    accs.forEach(function (a) { byId[a.id] = a; });
    var chain = [];
    var seen = {};
    var push = function (id) { if (byId[id] && !seen[id]) { seen[id] = true; chain.push(byId[id]); } };
    if (r.preferred) push(r.preferred);
    (r.order || []).forEach(push);
    accs.forEach(function (a) { push(a.id); });
    var hardOff = function (a) {
      if (!a.enabled || a.invalid || a.noApiAccess) return true;
      if (a.cooldownUntil && Date.parse(a.cooldownUntil) > Date.now()) return true;
      return false;
    };
    var pick = null, soft = false;
    for (var i = 0; i < chain.length && !pick; i++) {
      var a = chain[i];
      if (hardOff(a) || a.state === 'rate-limited') continue;
      if (a.state === 'ok' || a.state === 'unknown' || !a.state) pick = a;
    }
    if (!pick) {
      for (var j = 0; j < chain.length && !pick; j++) {
        if (!hardOff(chain[j]) && chain[j].state !== 'rate-limited') { pick = chain[j]; soft = true; }
      }
    }
    if (!pick) return { name: '', note: 'no account can serve right now (all out of quota or benched)' };
    var prov = pick.provider === 'commandcode' ? 'Command Code' : (pick.provider === 'open-design' ? 'Open-Design' : 'OpenCode Go');
    return { name: pick.name, provider: prov, note: soft ? '(over the switch threshold)' : '' };
  }

  // liveRow renders one request line. The first row is the newest — it gets
  // the slide+fade enter animation when the request count changes.
  function liveRow(r, i) {
    var code = Number(r.status) || 0;
    var ok = code >= 200 && code < 400;
    var cancelled = code === 499;
    var pillCls = ok ? 'st-ok' : (cancelled ? 'st-cancel' : 'st-err');
    var pillTxt = String(r.status || '—') + (cancelled ? ' cancelled' : '');
    var iso = r.time ? String(r.time) : '';
    var line = '<span class="live-ago" data-ago="' + escapeHtml(iso) + '">' + escapeHtml(agoText(iso)) + '</span>' +
      '<span class="st-pill ' + pillCls + '">' + escapeHtml(pillTxt) + '</span>' +
      '<span class="live-model">' + escapeHtml(state.bareModel(r.model || '—')) + '</span>' +
      ' → <span class="live-acct">' + escapeHtml(accountName(r)) + '</span>' +
      ' <span class="live-lat">' + escapeHtml(FMT.latency(r.latencyMs)) + '</span>';
    var bits = [];
    if (r.tokens && (r.tokens.input || r.tokens.output)) {
      var tok = 'in ' + FMT.compact(r.tokens.input || 0);
      if (r.tokens.cached) tok += ' · cached ' + FMT.compact(r.tokens.cached);
      tok += ' · out ' + FMT.compact(r.tokens.output || 0);
      bits.push('<span class="live-tokens">' + escapeHtml(tok) + '</span>');
    }
    if (r.estimatedCost) {
      bits.push('<span class="live-cost">' + escapeHtml(FMT.money(r.estimatedCost)) + '</span>');
    }
    var speed = FMT.reply(r);
    if (speed) bits.push('<span class="live-speed" title="Output tokens per second from the first to the last token, and the wait for the first token. A dash: not measured (no streaming, or a very short answer).">' + escapeHtml(speed) + '</span>');
    if (r.replayId) bits.push('<span class="badge badge-teal">replay</span>');
    if (bits.length) line += '<span class="live-meta">' + bits.join(' ') + '</span>';
    if (r.error) line += '<div class="live-err">' + escapeHtml(r.error) + '</div>';
    return '<div class="live-row' + (i === 0 ? ' live-row-enter' : '') + '" data-key="' + escapeHtml(reqKey(r)) + '" data-i="' + i + '">' + line + '</div>';
  }

  // agoText renders an ISO timestamp as a relative age: "12 s ago", "3 min
  // ago", "2 h ago", then the local date. Refreshed by dashTick.
  function agoText(iso) {
    var t = Date.parse(iso || '');
    if (!isFinite(t)) return '—';
    var s = Math.floor((Date.now() - t) / 1000);
    if (s < 0) s = 0;
    if (s < 5) return 'just now';
    if (s < 60) return s + ' s ago';
    if (s < 3600) return Math.floor(s / 60) + ' min ago';
    if (s < 86400) return Math.floor(s / 3600) + ' h ago';
    return new Date(t).toLocaleString();
  }

  // accountName resolves a request's accountId to the display name (fallback
  // to the raw id, then "unknown").
  function accountName(r) {
    if (!r.accountId) return '\u2014';
    var a = state.accountById(r.accountId);
    return (a && a.name) ? a.name : r.accountId;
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
    if (r.replayId) badges += '<span class="badge badge-teal">replay</span>';
    if (badges) html += ' ' + badges;
    var meta = [];
    meta.push(String(r.status));
    meta.push(FMT.latency(r.latencyMs));
    if (r.tokens && (r.tokens.input || r.tokens.output)) {
      var tokTxt = FMT.compact(r.tokens.input || 0) + ' in / ' + FMT.compact(r.tokens.output || 0) + ' out';
      if (r.tokens.cached) tokTxt += ' \u00b7 ' + FMT.compact(r.tokens.cached) + ' cached';
      meta.push(tokTxt);
    }
    if (Number(r.status) >= 200 && Number(r.status) < 400) {
      meta.push('speed ' + FMT.speed(r.speedTps));
      if (FMT.firstToken(r)) meta.push('first token ' + FMT.firstToken(r));
    }
    if (r.estimatedCost) meta.push(FMT.money(r.estimatedCost));
    if (r.imagesShrunk) {
      meta.push('Screenshots: ' + r.imagesShrunk + ' shrunk, ' + ((r.imageBytesSaved || 0) / 1e6).toFixed(1) + ' MB saved');
    }
    html += ' <span class="dlg-meta">\u00b7 ' + meta.map(escapeHtml).join(' \u00b7 ') + '</span>';
    if (r.error) html += '<div class="dlg-err">' + escapeHtml(r.error) + '</div>';
    row.innerHTML = html;

    if (r.sessionId) {
      var tl = document.createElement('button');
      tl.className = 'btn btn-ghost btn-sm replay-btn';
      tl.innerHTML = icon('clock', 13) + ' Timeline';
      tl.addEventListener('click', function () { openSessionTimeline(r.sessionId); });
      row.appendChild(tl);
    }
    var det = document.createElement('button');
    det.className = 'btn btn-ghost btn-sm replay-btn';
    det.innerHTML = icon('search', 13) + ' Details';
    det.addEventListener('click', function () { openRequestDetails(r); });
    row.appendChild(det);
    if (r.id && state.data && state.data.settings && state.data.settings.captureResponses) {
      var ib = document.createElement('button');
      ib.className = 'btn btn-ghost btn-sm replay-btn';
      ib.innerHTML = icon('search', 13) + ' Inspect';
      ib.addEventListener('click', function () { openInspect(r.id, r); });
      row.appendChild(ib);
    }
    if (r.captured && r.id) {
      var btn = document.createElement('button');
      btn.className = 'btn btn-ghost btn-sm replay-btn';
      btn.innerHTML = icon('refresh', 13) + ' Replay';
      btn.addEventListener('click', function () {
        btn.disabled = true;
        api.post('/api/requests/' + encodeURIComponent(r.id) + '/replay').then(function (res) {
          if (res && res.ok) toast('Replay ok (status ' + res.status + ')', 'success');
          else toast('Replay failed (status ' + (res && res.status || '?') + ')', 'error');
          state.refreshQuiet();
        }).catch(function (e) {
          toast('Replay failed: ' + ((e && e.data && e.data.error) || (e && e.message) || 'error'), 'error');
        }).finally(function () { btn.disabled = false; });
      });
      row.appendChild(btn);
    }
    return row;
  }

  // requestReportText builds the copyable drill-down report for one request:
  // phases (pause, upload/first token, generation), guard cut and each
  // upstream attempt with its response ids.
  function requestReportText(r) {
    var lines = [];
    lines.push('GoProxy request report');
    lines.push('time: ' + (r.time || ''));
    lines.push('status: ' + (r.status || ''));
    lines.push('model: ' + (r.model || ''));
    if (r.provider) lines.push('provider: ' + r.provider);
    if (r.accountId) lines.push('account: ' + r.accountId);
    if (r.sessionId) lines.push('session: ' + r.sessionId);
    if (r.userId) lines.push('user: ' + (r.userName || r.userId));
    lines.push('latencyMs: ' + (r.latencyMs || 0));
    lines.push('pausedMs: ' + (r.pausedMs || 0));
    lines.push('firstTokenMs: ' + (r.firstTokenMs || 0));
    lines.push('phases: pause=' + (r.pausedMs || 0) + 'ms, upload/prefill=' +
      Math.max(0, (Number(r.firstTokenMs) || 0) - (Number(r.pausedMs) || 0)) + 'ms, generation=' + (r.generationMs || 0) + 'ms');
    lines.push('speed: ' + FMT.speed(r.speedTps));
    if (r.tokens && r.tokens.reported) {
      lines.push('tokens: input=' + (r.tokens.input || 0) + ', cached=' + (r.tokens.cached || 0) +
        ', output=' + (r.tokens.output || 0) + ', cacheWrite=' + (r.tokens.cacheWrite || 0));
    }
    if (r.estimatedCost) lines.push('estimatedCostUSD: ' + r.estimatedCost);
    if (r.contextGuard) {
      var g = r.contextGuard;
      lines.push('contextGuard: ' + (g.overflow ? 'overflow ' : 'cut ') +
        (g.estBefore || '?') + ' -> ' + (g.estAfter || '?') + ' tokens (limit ' + (g.limit || '?') +
        ', budget ' + (g.budget || '?') + ', dropped ' + (g.droppedMsgs || 0) + ' msgs/' + (g.droppedUnits || 0) +
        ' units' + (g.retried ? ', retried after upstream 400' : '') + ')');
    }
    var tries = r.tries || [];
    if (tries.length) {
      lines.push('tries (' + tries.length + '):');
      tries.forEach(function (t, i) {
        lines.push('  ' + (i + 1) + '. account=' + (t.accountId || '?') + (t.provider ? ' (' + t.provider + ')' : '') +
          ' status=' + (t.status || 0) + ' duration=' + (t.durationMs || 0) + 'ms' +
          (t.requestId ? ' ids=' + t.requestId : '') + (t.error ? ' error=' + t.error : ''));
      });
    }
    if (r.error) lines.push('error: ' + r.error);
    return lines.join('\n');
  }

  function openRequestDetails(r) {
    var report = requestReportText(r);
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="inspect-pane"><div class="inspect-head">Request drill-down' +
      ' <button class="btn btn-secondary btn-sm" id="report-copy">' + icon('copy', 12) + ' Copy report for Open-Design</button></div>' +
      '<pre class="inspect-pre">' + escapeHtml(report) + '</pre></div>';
    openModal('Request details \u00b7 ' + (r && r.model ? state.bareModel(r.model) : 'request'), holder, { width: '640px' });
    var btn = $('#report-copy', holder);
    if (btn) btn.addEventListener('click', function () {
      navigator.clipboard.writeText(report).then(function () { toast('Report copied', 'success'); });
    });
  }

  // prettyJSON formats a JSON string (or raw text) for display; returns the
  // original text when it isn't valid JSON.
  function prettyJSON(text) {
    try { return JSON.stringify(JSON.parse(text), null, 2); } catch (e) { return text; }
  }

  // openInspect shows the captured request + response content for one request
  // id (Inspect view; both endpoints 404 when capture was off at request
  // time).
  function openInspect(id, r) {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
    openModal('Inspect request \u00b7 ' + (r && r.model ? state.bareModel(r.model) : id), holder, { width: '860px' });
    Promise.all([
      api.get('/api/requests/' + encodeURIComponent(id) + '/body').catch(function () { return null; }),
      api.get('/api/requests/' + encodeURIComponent(id) + '/response').catch(function () { return null; })
    ]).then(function (results) {
      var reqBody = results[0];
      var resp = results[1];
      holder.innerHTML = '';

      var okReq = reqBody && !(reqBody.error);
      var paneReq = '<div class="inspect-pane"><div class="inspect-head">Request' +
        (okReq ? ' <button class="btn btn-ghost btn-sm inspect-copy" data-pane="req">' + icon('copy', 12) + ' Copy</button>' : '') +
        '</div>';
      if (okReq) {
        var reqText = typeof reqBody === 'string' ? reqBody : JSON.stringify(reqBody);
        paneReq += '<pre class="inspect-pre">' + escapeHtml(prettyJSON(reqText)) + '</pre>';
      } else {
        paneReq += '<div class="dlg-empty">Request body not captured (enable "Capture request bodies")</div>';
      }
      paneReq += '</div>';

      var okResp = resp && !(resp.error) && resp.body;
      var paneResp = '<div class="inspect-pane"><div class="inspect-head">Response' +
        (okResp ? ' <span class="dlg-meta">' + escapeHtml(String(resp.status || '')) +
          (resp.truncated ? ' \u00b7 truncated' : '') + '</span>' +
          ' <button class="btn btn-ghost btn-sm inspect-copy" data-pane="resp">' + icon('copy', 12) + ' Copy</button>' : '') +
        '</div>';
      if (okResp) {
        var respText = '';
        try { respText = atob(resp.body); } catch (e) { respText = String(resp.body); }
        paneResp += '<pre class="inspect-pre">' + escapeHtml(prettyJSON(respText)) + '</pre>';
      } else {
        paneResp += '<div class="dlg-empty">Response not captured (enable "Capture responses (Inspect)")</div>';
      }
      paneResp += '</div>';

      holder.innerHTML = '<div class="inspect-grid">' + paneReq + paneResp + '</div>';

      holder.querySelectorAll('.inspect-copy').forEach(function (btn) {
        btn.addEventListener('click', function () {
          var pre = btn.closest('.inspect-pane').querySelector('.inspect-pre');
          if (pre) {
            navigator.clipboard.writeText(pre.textContent).then(function () { toast('Copied', 'success'); });
          }
        });
      });
    });
  }

  function vpnBadgeForAccount(a) {
    // Reads state.vpn[account.id] → chip: error / egress / connected / connecting.
    // Duplicate detection: same egress as another account → red badge.
    var vs = null;
    if (state.vpnFor) vs = state.vpnFor(a.id);
    else if (state.data && state.data.vpn) vs = state.data.vpn[a.id];
    if (!vs) return '';
    var egress = vs.egressIp || vs.egressIP || '';
    var errMsg = vs.error || '';
    if (errMsg) return '<span class="badge badge-red" title="' + escapeHtml(errMsg) + '">VPN: error</span>';
    if (egress) {
      var dup = false;
      var vpns = (state.data && state.data.vpn) || {};
      var count = 0;
      for (var k in vpns) if (Object.prototype.hasOwnProperty.call(vpns, k)) {
        var v = vpns[k];
        var ip = v && (v.egressIp || v.egressIP || '');
        if (ip === egress) count++;
      }
      dup = count > 1;
      var cls = dup ? 'badge-red' : 'badge-teal';
      var title = dup ? 'Duplicate IP — VPNs should differ: ' + egress : egress;
      return '<span class="badge ' + cls + '" title="' + escapeHtml(title) + '">' + escapeHtml(egress) + '</span>';
    }
    if (vs.connected) return '<span class="badge badge-green">VPN: connected</span>';
    if (vs.enabled) return '<span class="badge badge-amber">VPN: connecting\u2026</span>';
    return '';
  }

  // accountSlot wraps one part of an account card. Every card has the same
  // six parts in the same order (head, key, bench, plan, tracked, bars), so
  // the cards of a row share their track heights through subgrid. An empty
  // part stays in place with no text and is hidden from screen readers.
  // Health levels: the dot colour and what it means (last 5 minutes).
  var HEALTH_TITLES = {
    green: 'Healthy: requests go through, failures under 20 %, first token under 30 s',
    amber: 'Degraded: 20 % to 50 % failed, or the first token takes 30 s or more',
    red: 'Failing: more than half of the requests failed',
    none: 'No requests in the last 5 minutes'
  };

  // healthLineHTML renders the last-5-minutes health (from /api/state
  // health5m): requests, failed, average speed, average first token, and a
  // coloured dot. prefix names the scope on the total line.
  function healthLineHTML(h, prefix) {
    var lvl = (h && h.level) || 'none';
    var lead = prefix ? prefix + ' \u00b7 ' : '';
    var text;
    if (!h || !h.requests) {
      text = lead + 'no requests in the last 5 minutes';
    } else {
      // Speed and first token only when a request had them (a short or failed
      // answer has no meaningful speed).
      var parts = ['last 5 min', h.requests + (h.requests === 1 ? ' request' : ' requests'), (h.failed || 0) + ' failed'];
      if (h.speedSamples > 0) parts.push(FMT.speed(h.speedTps));
      if (h.firstTokenSamples > 0) parts.push(FMT.latency(h.firstTokenMs) + ' first token');
      text = lead + parts.join(' \u00b7 ');
    }
    return '<div class="health-line health-' + lvl + '" title="' + escapeHtml(HEALTH_TITLES[lvl] || '') + '">' +
      '<span class="health-dot" aria-hidden="true"></span><span class="health-text">' + escapeHtml(text) + '</span></div>';
  }

  // poolForecastHTML is the dashboard's line about the whole pool.
  function poolForecastHTML(d) {
    var text = FMT.poolOut(d && d.quotaForecast, d && d.accounts);
    return !text ? '' : '<div class="health-line health-amber" title="From the current pace of every account, its resets and its bench">' +
      '<span class="health-dot" aria-hidden="true"></span><span class="health-text">' + escapeHtml(text) + '</span></div>';
  }

  function accountSlot(cls, inner) {
    return '<div class="account-slot ' + cls + '"' + (inner ? '' : ' aria-hidden="true"') + '>' +
      (inner || '') + '</div>';
  }

  // accountCard renders one account card. With healthOff the health slot is
  // left empty: the live patch fingerprints the card without it, and updates
  // the health line in place (patchAccountHealth), so the card is not redrawn.
  function accountCard(a, d, healthOff) {
    var cls = 'account-card';
    var stateName = accountStatus(a);
    if (stateName === 'rate-limited' || stateName === 'benched' || stateName === 'invalid key' || stateName === 'no api access') cls += ' card-red';
    else if (stateName === 'active') cls += ' card-green';

    var providerLabel = (a.provider === 'commandcode') ? 'Command Code' : (a.provider === 'open-design' ? 'Open-Design' : 'OpenCode Go');
    var providerCls = (a.provider === 'commandcode') ? 'badge-indigo' : (a.provider === 'open-design' ? 'badge-deepPurple' : 'badge-teal');
    var gvEnabled = !!(d && d.settings && d.settings.globalVpn && d.settings.globalVpn.enabled);
    var vpnBadge = '';
    if (gvEnabled) vpnBadge = vpnBadgeForAccount(a);
    else if (a.vpn && a.vpn.enabled) vpnBadge = vpnBadgeForAccount(a);

    var html = '<div class="' + cls + '" data-aid="' + escapeHtml(a.id) + '">';
    html += '<div class="account-head">';
    html += '<div class="account-name-wrap"><span class="account-name">' + escapeHtml(a.name) + '</span>';
    html += ' <span class="badge ' + providerCls + '">' + escapeHtml(providerLabel) + '</span>' + (vpnBadge ? ' ' + vpnBadge : '') + '</div>';
    html += '<span class="badge ' + statusBadgeCls(stateName) + '">' + escapeHtml(stateName) + '</span></div>';
    html += '<div class="account-key">' + escapeHtml(a.keyMasked || '') + '</div>';
    html += accountSlot('account-health', healthOff ? '' : healthLineHTML(a.health5m));
    html += accountSlot('account-bench', benchLine(a));
    html += accountSlot('account-plan', controlPlanLine(a));
    html += accountSlot('account-tracked', localUsageLine(a));

    // Usage bars per window (5-hour / Weekly / Monthly; Open-Design reports only
    // the 5-hour and 7-day windows). Open-Design shows its control-plane credits;
    // the other providers show percent of the $ allowance. With no control key
    // the reading is unsupported: no bars, just the note.
    var gaugesUnsupported = a.provider === 'open-design' && a.quota && a.quota.unsupported;
    html += accountSlot('account-bars', gaugesUnsupported ? '' : accountWindowsHTML(a));
    html += '</div>';
    return html;
  }

  // accountWindows lists an account's usage windows for the account card.
  // Each entry: label, percent, used/limit in the provider's unit (credits for
  // Open-Design control windows, else $ of the allowance), resetsAt, and
  // known=false when the account has no reading yet.
  function accountWindows(a) {
    if (a.windows && a.windows.length) {
      return a.windows.map(function (w) {
        return {
          name: w.name, label: w.label, unit: w.unit, percent: w.percent,
          used: w.used, limit: w.limit, resetsAt: w.resetsAt || '',
          known: !!w.known, status: w.status, fullAt: w.fullAt || '',
          ratePerHour: w.ratePerHour || 0,
          gpCredits: w.goproxyCredits || 0, gpList: w.goproxyListUsd || 0
        };
      });
    }
    var names = (a.provider === 'open-design') ? ['rolling', 'weekly'] : ['rolling', 'weekly', 'monthly'];
    var ctl = (a.quota && a.quota.control && a.quota.control.windows) || [];
    return names.map(function (name) {
      var win = state.quotaWindow(a, name);
      var w = { name: name, label: FMT.windowLabel(name), unit: 'usd', percent: 0, used: 0, limit: 0, resetsAt: '', known: false, status: win.status };
      var cw = null;
      if (a.provider === 'open-design') {
        var want = name === 'rolling' ? 18000 : 604800;
        ctl.forEach(function (c) { if (c && c.durationSeconds === want) cw = c; });
      }
      if (cw && cw.limitCredits > 0) {
        w.unit = 'credits';
        w.used = Number(cw.usedCredits) || 0;
        w.limit = Number(cw.limitCredits) || 0;
        w.percent = Number(cw.percent) || 0;
        w.resetsAt = cw.resetsAt || '';
        w.known = true;
      } else {
        w.percent = Number(win.percent) || 0;
        w.resetsAt = win.resetsAt || '';
        if (a.provider === 'open-design') {
          // Control windows missing: percent only (no credit total to show).
          w.unit = 'percent';
          w.known = !!cw || hasResetAt(w.resetsAt) || w.percent > 0;
        } else {
          var allow = FMT.effectiveAllowance(win, name);
          w.limit = allow;
          w.used = allow * w.percent / 100;
          w.known = hasResetAt(w.resetsAt) || w.percent > 0;
        }
      }
      return w;
    });
  }

  // hasResetAt: a real reset timestamp (the zero time means "never polled").
  function hasResetAt(iso) {
    var t = Date.parse(iso || '');
    return isFinite(t) && t > 0;
  }

  // accountWindowsHTML renders the usage bars: "used / limit" in the provider's
  // unit, the bar, and "resets in …" (exact local time in the tooltip).
  function accountWindowsHTML(a) {
    var rows = accountWindows(a).map(function (w) {
      if (!w.known) {
        return '<div class="win-row win-unknown"><div class="win-head"><span class="win-label">' +
          escapeHtml(w.label) + '</span><span class="win-val">no reading yet</span></div></div>';
      }
      var pct = Math.max(0, Math.min(100, w.percent));
      // The main number is the percent used. Dollar windows add the amount as
      // small grey text; the exact numbers (credits or dollars) are in the
      // bar's tooltip.
      var val = Math.round(pct) + ' %';
      var amt = '';
      var exact = Math.round(pct) + ' %';
      if (w.unit === 'credits') {
        exact = FMT.compact(w.used) + ' of ' + FMT.compact(w.limit) + ' credits (' + Math.round(pct) + ' %)';
      } else if (w.unit !== 'percent') {
        amt = ' <span class="win-amt">\u00b7 ' + escapeHtml(usd(w.used) + ' of ' + usd(w.limit)) + '</span>';
        exact = usd(w.used) + ' of ' + usd(w.limit) + ' (' + Math.round(pct) + ' %)';
      }
      var lvl = FMT.quotaLevel(pct, w.status);
      var reset = '';
      if (hasResetAt(w.resetsAt)) {
        reset = '<span class="win-reset" data-reset-at="' + escapeHtml(w.resetsAt) + '" title="' +
          escapeHtml(new Date(w.resetsAt).toLocaleString()) + '">' + escapeHtml(FMT.countdown(w.resetsAt)) + '</span>';
      }
      var full = FMT.fullAt(w);
      if (full) {
        reset += ' <span class="win-full" title="At this pace the window reaches 100% at ' +
          escapeHtml(new Date(w.fullAt).toLocaleString()) + '">\u00b7 full ~' + escapeHtml(full) + '</span>';
      }
      return '<div class="win-row"><div class="win-head"><span class="win-label">' + escapeHtml(w.label) +
        '</span><span class="win-val">' + escapeHtml(val) + amt + '</span></div>' +
        '<div class="win-bar" title="' + escapeHtml(exact) + '"><div class="win-fill win-' + lvl + '" data-percent="' + escapeHtml(String(pct)) + '"></div></div>' +
        '<div class="win-foot">' + reset + '</div>' +
        (w.gpList > 0 ? '<div class="win-count" title="GoProxy\u2019s own count of the requests it sent in this window: Open-Design\u2019s list price, and the plan credits they use">GoProxy sent ' +
          escapeHtml(plCredits(w.gpCredits)) + ' credits \u00b7 list price ' + escapeHtml(plMoney(w.gpList)) + '</div>' : '') +
        '</div>';
    });
    return '<div class="win-list">' + rows.join('') + '</div>';
  }

  // usd formats a dollar amount for a usage bar (no em-dash for zero).
  function usd(x) {
    var v = Number(x) || 0;
    return '$' + (v % 1 === 0 ? v.toFixed(0) : v.toFixed(2));
  }

  // mountBars sets each .win-fill width from its data-percent. Width is set
  // through the CSSOM (not a style attribute), which the CSP allows.
  function mountBars(root) {
    $$('.win-fill', root).forEach(function (el) {
      el.style.width = (Number(el.getAttribute('data-percent')) || 0) + '%';
    });
  }

  // benchLine shows an account the proxy took out of rotation after it
  // answered "out of quota/balance" or "rate limited": when it comes back,
  // why, and a Clear button (e.g. after topping up the wallet early).
  function benchLine(a) {
    if (!a.cooldownUntil) return '';
    var t = new Date(a.cooldownUntil).getTime();
    if (!isFinite(t) || t <= Date.now()) return '';
    var when = new Date(t);
    var pad = function (n) { return n < 10 ? '0' + n : String(n); };
    var stamp = when.getFullYear() + '-' + pad(when.getMonth() + 1) + '-' + pad(when.getDate()) +
      ' ' + pad(when.getHours()) + ':' + pad(when.getMinutes());
    var back = FMT.countdown(a.cooldownUntil).replace(/^resets/, 'back');
    return '<div class="bench-line"><span>Benched until ' + escapeHtml(stamp) + ' \u00b7 ' +
      escapeHtml(a.cooldownReason || 'limit') + ' \u00b7 ' + escapeHtml(back) + '</span>' +
      ' <button class="btn btn-ghost btn-sm" data-action="acct-clear-cooldown" data-aid="' +
      escapeHtml(a.id) + '" title="Put this account back into rotation now">Clear</button></div>';
  }

  // One delegated listener: account cards are re-rendered in place, so a
  // per-card listener would be lost on the next patch.
  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('[data-action="acct-clear-cooldown"]');
    if (!btn) return;
    e.preventDefault();
    e.stopPropagation();
    var id = btn.getAttribute('data-aid');
    btn.disabled = true;
    api.post('/api/accounts/' + encodeURIComponent(id) + '/clear-cooldown')
      .then(function () { return state.refresh(); })
      .then(function () { toast('Account back in rotation', 'success'); })
      .catch(function () { btn.disabled = false; toast('Could not clear the bench', 'error'); });
  });

  function accountStatus(a) {
    if (!a.enabled) return 'paused';
    if (a.invalid) return 'invalid key';
    if (a.noApiAccess) return 'no api access';
    if (a.cooldownUntil && new Date(a.cooldownUntil).getTime() > Date.now()) return 'benched';
    if (a.state === 'rate-limited') return 'rate-limited';
    if (a.state === 'near-limit') return 'near limit';
    return 'active';
  }

  // groupCard renders one provider group's aggregate quota card: summed spend
  // across member accounts, the max percent (the "most loaded" member matches
  // the switch-threshold semantics), member count and enabled/paused state.
  // Clicking the card opens a popup with each member provider shown
  // separately (same layout as the dashboard account cards).
  function groupCard(g, d) {
    var members = (g.accounts || []).map(function (id) {
      var a = state.accountById(id);
      return a;
    }).filter(Boolean);
    var anyEnabled = members.some(function (a) { return a.enabled; });
    var cls = 'account-card group-card';
    if (!g.enabled || g.paused || !anyEnabled) cls += ' card-grey';
    else if (members.some(function (a) { return a.state === 'rate-limited' || a.invalid; })) cls += ' card-red';
    else if (members.some(function (a) { return a.state === 'near-limit'; })) cls += ' card-amber';

    var chips = '<span class="badge badge-deepPurple">group</span>';
    if (!g.enabled) chips += '<span class="badge badge-grey">disabled</span>';
    else if (g.paused) chips += '<span class="badge badge-amber">paused</span>';
    chips += '<span class="badge badge-blueGrey">' + members.length + ' acct' + (members.length === 1 ? '' : 's') + '</span>';

    // Aggregate windows: summed spend per window (total across members) plus
    // the max percent (most-loaded member — the switch-threshold view).
    var windows = ['rolling', 'weekly', 'monthly'];
    var html = '<div class="' + cls + '" data-gid="' + escapeHtml(g.id) + '" data-action="grp-open" title="Show group members">';
    html += '<div class="account-head">' +
      '<div class="account-name-wrap"><span class="account-name">' + escapeHtml(g.name) + '</span> ' + chips + '</div>' +
      '<div class="account-head-right">' +
      '<span class="badge ' + (g.enabled && !g.paused ? 'badge-green' : 'badge-grey') + '">' + (g.enabled && !g.paused ? 'active' : g.paused ? 'paused' : 'disabled') + '</span>' +
      '<button class="icon-btn" data-action="grp-open" data-gid="' + escapeHtml(g.id) + '" title="Show group members" aria-label="Show group members">' + icon('chevron-down', 15) + '</button>' +
      '</div></div>';
    html += '<div class="account-key muted">' + members.length + ' account' + (members.length === 1 ? '' : 's') + ' \u2014 click to view each provider</div>';
    html += '<div class="gauge-row">';
    windows.forEach(function (name) {
      var maxPct = 0;
      var sumUsd = 0;
      var sumAllowance = 0;
      var reset = '';
      members.forEach(function (a) {
        var win = state.quotaWindow(a, name);
        if (win.percent > maxPct) maxPct = win.percent;
        if (win.allowance && win.percent) sumUsd += win.allowance * (win.percent / 100);
        sumAllowance += win.allowance || 0;
        if (win.resetsAt && (!reset || win.resetsAt < reset)) reset = win.resetsAt;
      });
      var level = FMT.quotaLevel(maxPct, maxPct >= 100 ? 'rate-limited' : 'ok');
      html += '<div class="gauge-cell">' +
        '<div class="gauge-wrap" data-gauge="' + name + '" data-percent="' + escapeHtml(String(maxPct)) + '"></div>' +
        '<div class="gauge-label">' + FMT.windowLabel(name) + ' <span class="muted">(sum)</span></div>' +
        '<div class="gauge-est">' + (sumUsd > 0 ? escapeHtml(FMT.money(sumUsd)) : '<span class="muted">\u2014</span>') + '</div>' +
        '<div class="gauge-count">' + (reset ? escapeHtml(FMT.countdown(reset)) : '') + '</div>' +
        '</div>';
    });
    html += '</div></div>';
    return html;
  }

  // openGroupMembersPopup opens a modal listing every member account of a
  // group as its own quota card (same rendering as the dashboard account
  // cards), so grouped providers remain individually visible.
  function openGroupMembersPopup(g) {
    var members = (g.accounts || []).map(function (id) {
      var a = state.accountById(id);
      return a;
    }).filter(Boolean);
    var holder = document.createElement('div');
    holder.className = 'grp-members-popup';
    var html = '<div class="grp-popup-head">' +
      '<span class="groups-title-icon">' + icon('layers', 18) + '</span>' +
      '<div><div class="grp-popup-title">' + escapeHtml(g.name) + '</div>' +
      '<div class="grp-popup-sub">' + members.length + ' provider' + (members.length === 1 ? '' : 's') +
      ' \u00b7 failover pool: when one nears its limit the next serves</div></div></div>';
    html += '<div class="grp-members-grid">';
    members.forEach(function (a) {
      html += accountCard(a, state.data);
    });
    html += '</div>';
    holder.innerHTML = html;
    openModal('Group \u2014 ' + g.name, holder, { width: '860px' });
    $$('.gauge-wrap', holder).forEach(mountGauge);
  }

  function statusBadgeCls(s) {
    switch (s) {
      case 'active': return 'badge-green';
      case 'near limit': return 'badge-amber';
      case 'paused': return 'badge-grey';
      case 'no api access': return 'badge-amber';
      case 'benched': return 'badge-amber';
      default: return 'badge-red';
    }
  }

  // Wire up dashboard-specific buttons after render.
  function wireDashboard() {
    var retry = $('#err-retry');
    if (retry) retry.addEventListener('click', function () { state.refresh(); });
    var sel = $('#dash-preferred');
    if (sel) sel.addEventListener('change', function () {
      var v = sel.value;
      var cur = state.data;
      var rules = (cur && cur.routing && cur.routing.rules) || [];
      api.put('/api/routing', { rules: rules, preferred: v }).then(function () {
        return state.refresh();
      }).then(function () {
        toast(v ? 'Preferred set' : 'Preferred cleared \u2014 auto', 'success');
      }).catch(function (e) {
        toast('Preferred failed: ' + ((e && e.data && e.data.error) || 'error'), 'error');
      });
    });
    var recheck = $('#dash-recheck');
    if (recheck) recheck.addEventListener('click', function () {
      api.post('/api/actions/recheck').then(function () { return state.refresh(); })
        .then(function () { toast('Quota re-check scheduled', 'success'); })
        .catch(function () { toast('Re-check failed', 'error'); });
    });
    var activeEl = $('#dash-active');
    if (activeEl) activeEl.addEventListener('click', function (e) {
      var btn = e.target.closest('[data-active-action]');
      if (!btn) return;
      var id = btn.getAttribute('data-active-id');
      var action = btn.getAttribute('data-active-action');
      btn.disabled = true;
      api.post('/api/requests/active/' + encodeURIComponent(id) + '/' + action, {}).then(function () {
        toast(action === 'resume' ? 'Resumed' : 'Request cancelled', 'success');
        fetchActiveRequests(true);
      }).catch(function (err) {
        toast((err && err.data && err.data.error) || (action + ' failed'), 'error');
        btn.disabled = false;
      });
    });
    var openLog = $('[data-action="open-log"]');
    if (openLog) openLog.addEventListener('click', function () { openRequestLog('Request log'); });
    // Group-card click / "open" → show the member providers popup.
    $$('#view .group-card').forEach(function (card) {
      card.addEventListener('click', function (e) {
        if (e.target.closest('[data-action]') && !e.target.closest('[data-action="grp-open"]')) return;
        var gid = card.getAttribute('data-gid');
        var grp = state.groupById(gid);
        if (grp) openGroupMembersPopup(grp);
      });
    });
    // Mount gauges and usage bars.
    $$('#view .gauge-wrap').forEach(mountGauge);
    mountBars($('#view'));
  }

  // mountGauge renders one gauge SVG into a .gauge-wrap from its data-percent.
  function mountGauge(wrap) {
    var pct = Number(wrap.getAttribute('data-percent')) || 0;
    var g = Gauge(pct, { size: 72, stroke: 7, className: 'gauge-' + FMT.quotaLevel(pct, 'ok') });
    wrap.appendChild(g);
  }

  // ------------------------------------------------------------------
  // Dashboard in-place patch (live SSE updates without full re-render)
  // ------------------------------------------------------------------

  // reqKey is a stable identity for a request record (id when captured, else
  // a composite of its immutable fields).
  function reqKey(r) {
    return r.id || (r.time + '|' + (r.model || '') + '|' + (r.accountId || '') + '|' + r.status + '|' + (r.latencyMs || 0));
  }

  // stampDashboardCards records each rendered account card's HTML fingerprint
  // so the live patcher only swaps cards whose content actually changed.
  function stampDashboardCards(d) {
    var grid = $('.account-grid', viewEl);
    if (grid) {
      var accs = (d && d.accounts) || [];
      var groups = (d && d.groups) || [];
      var groupedIds = {};
      groups.forEach(function (g) {
        (g.accounts || []).forEach(function (id) { groupedIds[id] = true; });
      });
      var ungrouped = accs.filter(function (a) { return !groupedIds[a.id]; });
      $$('.account-card', grid).forEach(function (card, i) {
        if (ungrouped[i]) card._fp = accountCard(ungrouped[i], d);
      });
    }
    var ggrid = $('.group-grid', viewEl);
    if (ggrid) {
      var groups = (d && d.groups) || [];
      $$('.group-card', ggrid).forEach(function (card, i) {
        if (groups[i]) card._fp = groupCard(groups[i], d);
      });
    }
  }

  // patchDashboard updates the dashboard in place: account cards are replaced
  // only when their content actually changed, live rows are prepended
  // incrementally, and the routing summary line is refreshed as text. Any
  // structural mismatch (account added/removed/reordered) falls back to a
  // full render. Returns true when patched.
  function patchDashboard(d) {
    var ssum = $('#sess-summary', viewEl);
    if (ssum) {
      var ssh = sessionsSummaryHTML(d);
      if (ssum._fp !== ssh) { ssum._fp = ssh; ssum.innerHTML = ssh; }
    }
    var cgb = $('#cg-banner', viewEl);
    if (cgb) {
      var cgh = cacheGuardBannerInner(d);
      if (cgb._fp !== cgh) { cgb._fp = cgh; cgb.innerHTML = cgh; }
    }
    var wb = $('#dash-warnings', viewEl);
    if (wb) {
      var wh = warningsBannerInner(d);
      if (wb._fp !== wh) { wb._fp = wh; wb.innerHTML = wh; }
    }
    var dh = $('#dash-health', viewEl);
    if (dh) {
      var dhh = healthLineHTML(d && d.health5m, 'All providers');
      if (dh._fp !== dhh) { dh._fp = dhh; dh.innerHTML = dhh; }
    }
    var df = $('#dash-forecast', viewEl);
    if (df) {
      var dfh = poolForecastHTML(d);
      if (df._fp !== dfh) { df._fp = dfh; df.innerHTML = dfh; }
    }
    var grid = $('.account-grid', viewEl);
    var accs = (d && d.accounts) || [];
    if (!grid) {
      // Empty-state / error markup on screen but accounts exist now, or the
      // view was never rendered — fall back to a full render.
      if (accs.length || ((d && d.groups) || []).length) renderView(false);
      return true;
    }

    // Patch the group cards (structural group membership → full re-render).
    var ggrid = $('.group-grid', viewEl);
    var groups = (d && d.groups) || [];
    if (ggrid && groups.length) {
      var gcards = $$('.group-card', ggrid);
      var gIds = gcards.map(function (c) { return c.getAttribute('data-gid'); });
      var wantIds = groups.map(function (g) { return g.id; });
      if (gIds.join('\u0000') !== wantIds.join('\u0000')) {
        renderView(false);
        return true;
      }
      groups.forEach(function (g, i) {
        var html = groupCard(g, d);
        var el = gcards[i];
        if (el._fp === html) return;
        el._fp = html;
        var tpl = document.createElement('template');
        tpl.innerHTML = html.trim();
        var fresh = tpl.content.firstChild;
        if (!fresh) return;
        fresh._fp = html;
        el.replaceWith(fresh);
        $$('.gauge-wrap', fresh).forEach(mountGauge);
        fresh.addEventListener('click', function (e) {
          if (e.target.closest('[data-action]') && !e.target.closest('[data-action="grp-open"]')) return;
          var gid = fresh.getAttribute('data-gid');
          var grp = state.groupById(gid);
          if (grp) openGroupMembersPopup(grp);
        });
      });
    } else if (groups.length && !ggrid) {
      renderView(false);
      return true;
    }

    // The account grid now shows ONLY ungrouped accounts — membership
    // changes (account added/removed from a group) are structural.
    var groupedIds = {};
    groups.forEach(function (g) {
      (g.accounts || []).forEach(function (id) { groupedIds[id] = true; });
    });
    var ungrouped = accs.filter(function (a) { return !groupedIds[a.id]; });
    var cards = $$('.account-card', grid);
    var domIds = cards.map(function (c) { return c.getAttribute('data-aid'); });
    var wantIds = ungrouped.map(function (a) { return a.id; });
    if (domIds.join('\u0000') !== wantIds.join('\u0000')) {
      renderView(false); // membership/order changed → structural
      return true;
    }
    ungrouped.forEach(function (a, i) {
      var el = cards[i];
      patchAccountHealth(el, a);
      var fp = accountCard(a, d, true); // without the health line
      if (el._fp === fp) return; // unchanged → don't touch the DOM
      var tpl = document.createElement('template');
      tpl.innerHTML = accountCard(a, d).trim();
      var fresh = tpl.content.firstChild;
      if (!fresh) return;
      fresh._fp = fp;
      el.replaceWith(fresh);
      $$('.gauge-wrap', fresh).forEach(mountGauge);
      mountBars(fresh);
    });
    patchLiveRows(d);
    // Routing summary line (wording + next account).
    var rs = $('#dash-routing', viewEl);
    if (rs) {
      var sum = dashRoutingHTML(d);
      if (rs._fp !== sum) {
        rs._fp = sum;
        rs.innerHTML = sum;
      }
    }
    patchTodayStrip();
    patchActivePanel();
    fetchActiveRequests(true);
    return true;
  }

  // patchAccountHealth updates the health line of one account card in place.
  function patchAccountHealth(card, a) {
    var slot = card && card.querySelector('.account-health');
    if (!slot) return;
    var html = healthLineHTML(a.health5m);
    if (slot._fp !== html) { slot._fp = html; slot.innerHTML = html; }
  }

  // patchLiveRows incrementally updates the live feed: new requests are
  // prepended (with the enter animation), unchanged rows stay in place (no
  // tear-down, no blink), rows beyond the visible 6 are dropped. When the
  // record set changed in a non-prepend way, the rows are rebuilt.
  function patchLiveRows(d) {
    var card = $('.live-card', viewEl);
    if (!card) return;
    var marker = $('.live-rows', card);
    var reqs = (d && d.requests) || [];
    if (marker) marker.setAttribute('data-count', String(reqs.length));
    var want = reqs.slice(0, 6);
    var have = $$('.live-row', card);
    var haveKeys = have.map(function (el) { return el.getAttribute('data-key'); });
    var wantKeys = want.map(reqKey);
    var tpl = document.createElement('template');

    // Find the offset at which the existing rows line up with the new list
    // (new arrivals shift existing rows down: want = [new..., have...]).
    var offset = -1;
    if (have.length > 0) {
      for (var o = 0; o <= wantKeys.length - haveKeys.length && offset < 0; o++) {
        var match = true;
        for (var i = 0; i < haveKeys.length; i++) {
          if (wantKeys[o + i] !== haveKeys[i]) { match = false; break; }
        }
        if (match) offset = o;
      }
    }

    if (offset > 0 || (offset === 0 && haveKeys.length === wantKeys.length)) {
      // Existing rows still valid: prepend only the newly arrived rows.
      var newOnes = want.slice(0, offset);
      if (newOnes.length && have[0]) {
        var html = '';
        newOnes.forEach(function (r, i) { html += liveRow(r, i); });
        tpl.innerHTML = html;
        var nodes = [].slice.call(tpl.content.childNodes);
        nodes.reverse().forEach(function (n) { have[0].before(n); });
        var first = $('.live-row', card);
        if (first) first.classList.add('live-row-enter');
      }
      // Trim rows pushed beyond the visible cap.
      $$('.live-row', card).slice(6).forEach(function (el) { el.remove(); });
      lastLiveCount = reqs.length;
      return;
    }

    // Empty feed or non-prepend change: rebuild all rows in place.
    have.forEach(function (el) { el.remove(); });
    var all = '';
    want.forEach(function (r, i) { all += liveRow(r, i); });
    if (all) {
      tpl.innerHTML = all;
      var fragNodes = [].slice.call(tpl.content.childNodes);
      if (marker) fragNodes.forEach(function (n) { marker.after(n); marker = n; });
      else fragNodes.forEach(function (n) { card.appendChild(n); });
    }
    lastLiveCount = reqs.length;
  }

  // ------------------------------------------------------------------
  // Dashboard "Today" strip + timers. The strip reads GET /api/stats?hours=24
  // at most every 15 s while the dashboard is visible; a 5 s tick keeps the
  // relative times ("12 s ago", "resets in 2h 10m") current in place.
  // ------------------------------------------------------------------
  var dashToday = { data: null, at: 0, inflight: null, fp: '' };
  var dashTimer = null;
  var DASH_STATS_EVERY = 15000;

  // todayStripInner renders the five 24 h tiles; each links to Statistics.
  function todayStripInner(s) {
    var v = s || null;
    var tile = function (label, value, cls) {
      return '<a class="today-tile' + (cls ? ' ' + cls : '') + '" href="#/statistics" title="Open Statistics">' +
        '<span class="today-label">' + escapeHtml(label) + '</span>' +
        '<span class="today-val">' + escapeHtml(value) + '</span></a>';
    };
    // The Failed tile opens the failed requests of the last 24 h (with Clear
    // errors) instead of Statistics.
    var failedTile = function (label, value, bad) {
      return '<button type="button" class="today-tile today-btn' + (bad ? ' today-bad' : '') + '" data-dash-failed ' +
        'title="See the failed requests of the last 24 h and clear them">' +
        '<span class="today-label">' + escapeHtml(label) + '</span>' +
        '<span class="today-val">' + escapeHtml(value) + '</span></button>';
    };
    if (!v) {
      return tile('Requests', '…') + tile('Tokens', '…') + failedTile('Failed', '…', false) +
        tile('Speed', '…') + tile('Est. cost', '…');
    }
    var speed = FMT.speed(v.speedSamples > 0 ? v.speedTps : 0);
    return tile('Requests (24 h)', FMT.compact(v.totalRequests || 0)) +
      tile('Tokens', FMT.compact(v.totalTokens || 0)) +
      failedTile('Failed' + clearedSince(24), FMT.compact(v.errorRequests || 0), (v.errorRequests || 0) > 0) +
      tile('Speed', speed) +
      tile('Est. cost', FMT.money(v.estimatedCost || 0));
  }

  // patchTodayStrip rewrites the strip only when its markup changed.
  function patchTodayStrip() {
    var el = $('#dash-today', viewEl);
    if (!el) return;
    var h = todayStripInner(dashToday.data);
    if (el._fp !== h) { el._fp = h; el.innerHTML = h; }
  }

  // fetchToday loads the 24 h aggregate (shared while in flight).
  function fetchToday() {
    if (dashToday.inflight) return dashToday.inflight;
    dashToday.at = Date.now();
    var p = api.get('/api/stats', { query: { hours: 24 }, quiet: true }).then(function (r) {
      dashToday.data = (r && r.stats) || dashToday.data;
      noteErrorsCleared(r);
      if (CURRENT_VIEW === 'dashboard') patchTodayStrip();
    }).catch(function () { /* keep the last values */ }).then(function () {
      dashToday.inflight = null;
    });
    dashToday.inflight = p;
    return p;
  }

  // dashTick refreshes relative times in place and fetches the 24 h stats at
  // most every 15 s.
  // Now panel: every open request, loaded from GET /api/requests/active and
  // kept live by request.active SSE events and a 2 s poll while visible.
  var dashActive = { list: [], at: 0, inflight: null };
  function activePhaseLine(a) {
    var t = a.until ? ' until ' + new Date(a.until).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '';
    switch (a.phase) {
      case 'paused_peak': return 'paused for peak hours' + t;
      case 'quota_wait': return a.detail || ('waiting for quota' + t);
      case 'uploading': return 'uploading ' + FMT.compact(a.inputTokens || 0) + ' tokens';
      case 'waiting_first_token': return 'waiting for first token' + (a.expectedFirstTokenMs ? ' (\u2248' + Math.round(a.expectedFirstTokenMs / 1000) + ' s expected)' : '');
      case 'streaming':
        return 'streaming' + (a.speedTps ? ' ' + FMT.speed(a.speedTps) : '') +
          (a.firstTokenMs ? ' \u00b7 first token ' + FMT.firstToken(a) : '');
      default: return a.phase || 'preparing';
    }
  }
  function activePanelInner(list) {
    list = list || [];
    if (!list.length) return '';
    var rows = list.map(function (a) {
      var txt = activePhaseLine(a);
      var who = a.sessionId ? 'session ' + a.sessionId.slice(0, 8) : (a.userName || '');
      var age = a.time ? Math.max(0, Math.round((Date.now() - new Date(a.time).getTime()) / 1000)) + ' s' : '';
      var btns = '';
      if (a.canResume) btns += '<button class="btn btn-secondary btn-sm" data-active-action="resume" data-active-id="' + escapeHtml(a.id) + '">Resume now</button>';
      if (a.canCancel) btns += '<button class="btn btn-ghost btn-sm" data-active-action="cancel" data-active-id="' + escapeHtml(a.id) + '">Cancel</button>';
      return '<div class="active-row"><div class="active-main"><strong>' + escapeHtml(a.model || '?') + '</strong>' +
        '<span class="muted">' + escapeHtml([a.accountId ? 'on ' + accountName(a) : '', txt, who, age].filter(Boolean).join(' \u00b7 ')) + '</span></div>' +
        '<div class="active-btns">' + btns + '</div></div>';
    }).join('');
    return '<div class="card active-card"><div class="active-head">Now \u00b7 ' + list.length + ' open request' + (list.length === 1 ? '' : 's') + '</div>' + rows + '</div>';
  }
  function patchActivePanel() {
    var el = $('#dash-active', viewEl);
    if (!el) return;
    var h = activePanelInner(dashActive.list);
    if (el._fp !== h) { el._fp = h; el.innerHTML = h; }
  }
  function updateActiveFromEvent(active) {
    if (!active) return;
    var list = dashActive.list.filter(function (a) { return a.id !== active.id; });
    if (active.phase !== 'done') list.unshift(active);
    dashActive.list = list;
    if (CURRENT_VIEW === 'dashboard') patchActivePanel();
  }
  state.onActive = function (ev) {
    updateActiveFromEvent(ev && ev.active);
    machineWorkChanged(ev && ev.active);
  };
  function fetchActiveRequests(force) {
    if (CURRENT_VIEW !== 'dashboard') return Promise.resolve();
    if (!force && Date.now() - dashActive.at < 2000) return Promise.resolve();
    if (dashActive.inflight) return dashActive.inflight;
    dashActive.at = Date.now();
    dashActive.inflight = api.get('/api/requests/active', { quiet: true }).then(function (r) {
      dashActive.list = (r && r.requests) || [];
      if (CURRENT_VIEW === 'dashboard') patchActivePanel();
    }).catch(function () {}).then(function () { dashActive.inflight = null; });
    return dashActive.inflight;
  }

  function dashTick() {
    if (document.hidden || CURRENT_VIEW !== 'dashboard') return;
    $$('.live-ago', viewEl).forEach(function (el) {
      el.textContent = agoText(el.getAttribute('data-ago'));
    });
    $$('.win-reset', viewEl).forEach(function (el) {
      el.textContent = FMT.countdown(el.getAttribute('data-reset-at'));
    });
    if (Date.now() - dashToday.at >= DASH_STATS_EVERY) fetchToday();
    fetchActiveRequests(false);
  }

  function startDashTimer() {
    stopDashTimer();
    dashTimer = setInterval(dashTick, 2000);
    if (Date.now() - dashToday.at >= DASH_STATS_EVERY) fetchToday();
    fetchActiveRequests(true);
  }

  function stopDashTimer() {
    if (dashTimer) { clearInterval(dashTimer); dashTimer = null; }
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
    stampDashboardCards(d); // fingerprints for the live patcher
    startDashTimer();
  });

  // ------------------------------------------------------------------
  // Remote PCs (#machines and #machines/<id>): Linux and macOS computers
  // GoProxy reaches over SSH. The API is core/internal/admin/machines.go.
  // ------------------------------------------------------------------
  // mach.lastRead is when the open view last read its PCs again; the periodic
  // read (settings.machineCheckSec) counts from it. mach.stale marks a PC page
  // with changes that wait to be drawn until the owner stops typing.
  var mach = { list: null, publicKey: '', timer: null, inflight: false, lastRead: 0, stale: false,
    page: null, job: null, jobTimer: null, revealed: null, usage: null, models: null };

  function machineIdFromHash() {
    var m = /^#\/?machines\/([^?\/]+)/.exec(location.hash);
    return m ? decodeURIComponent(m[1]) : '';
  }

  function machinePath(id, rest) {
    return '/api/machines/' + encodeURIComponent(id) + (rest || '');
  }

  function machineAddress(v) { return v.user + '@' + v.host + ':' + v.port; }

  // A PC needs attention while its host key is unconfirmed or has changed.
  function machineNeedsKey(v) {
    return !v.confirmed || !!(v.pendingKey && v.pendingKey.changed);
  }

  function machineFingerprint(v) {
    if (v.pendingKey && v.pendingKey.fingerprint) return v.pendingKey.fingerprint;
    return v.fingerprint || '';
  }

  function machineBadgeHTML(v) {
    if (machineNeedsKey(v)) return '<span class="badge badge-amber">Not confirmed</span>';
    var st = v.status || {};
    if (!st.checked) return '<span class="badge badge-grey">Not checked yet</span>';
    return st.online ? '<span class="badge badge-green">Online</span>' : '<span class="badge badge-red">Offline</span>';
  }

  function machineOSText(st) {
    if (!st.os) return '—';
    return [st.os, st.arch, st.osVersion].filter(Boolean).join(' ');
  }

  function machineOpencodeHTML(v) {
    var st = v.status || {};
    if (!st.online) return '<span class="muted">—</span>';
    if (!st.opencodeVersion) return '<span class="muted">not installed</span>';
    var h = '<span class="mono">' + escapeHtml(st.opencodeVersion) + '</span>';
    if (st.opencodeTooOld) h += ' <span class="badge badge-amber">too old</span>';
    else if (st.opencodeUntested) h += ' <span class="badge badge-amber">untested version</span>';
    return h + newVersionHTML(v.opencodeUpdate);
  }

  function machineDSHHTML(v) {
    var st = v.status || {};
    if (!st.online) return '<span class="muted">—</span>';
    if (!st.dshVersion) return '<span class="muted">not installed</span>';
    return '<span class="mono">' + escapeHtml(st.dshVersion) + '</span>' + newVersionHTML(v.dshUpdate);
  }

  // newVersionHTML says that a newer version exists ('' = none known).
  function newVersionHTML(version) {
    return version ? ' <span class="badge badge-blueGrey">' + escapeHtml(version) + ' available</span>' : '';
  }

  function machineCheckedText(st) {
    return st.checked ? agoText(st.checked) : 'never';
  }

  // machineErrText turns a failed call into the text the owner reads. A device
  // token gets 403 "web login required" on writes; that text is shown as is.
  function machineErrText(e, fallback) {
    if (e && e.status === 403) return "web login required: sign in with the web login to change Remote PCs.";
    return (e && e.data && e.data.error) || fallback || 'Something went wrong. Try again.';
  }

  function machineField(id, label, type, value, placeholder) {
    return '<div class="field"><label class="field-label" for="' + id + '">' + escapeHtml(label) + '</label>' +
      '<input class="field-input" id="' + id + '" type="' + type + '" value="' + escapeHtml(value) + '"' +
      (placeholder ? ' placeholder="' + escapeHtml(placeholder) + '"' : '') + '></div>';
  }

  function machineFact(label, valueHTML) {
    return '<div class="machine-fact"><span class="machine-label">' + escapeHtml(label) + '</span><span>' + valueHTML + '</span></div>';
  }

  function errShow(id, root, msg) {
    var el = $('#' + id, root);
    if (!el) return;
    el.textContent = msg;
    el.hidden = !msg;
  }

  // ---- list ----

  var MACHINE_HEAD = '<div class="machine-head" aria-hidden="true"><span>PC</span><span>Status</span>' +
    '<span>System</span><span>opencode, DSH</span><span>Last checked</span><span></span></div>';

  // machineChecksHTML shows the two setup facts under the status badge, once
  // the PC has been checked.
  function machineChecksHTML(st) {
    if (!st.online) return '';
    return '<div class="machine-checks">' +
      machineCheck(!!st.connected, 'Connected to GoProxy', 'Not connected to GoProxy') +
      machineCheck(!!st.webUIOn, 'Web UI on', 'Web UI off') + '</div>';
  }

  function machineCheck(on, yes, no) {
    return '<span class="machine-check-item ' + (on ? 'is-on' : 'is-off') + '">' +
      icon(on ? 'check' : 'x', 12) + ' ' + escapeHtml(on ? yes : no) + '</span>';
  }

  // machWebReason says why the web UI cannot be opened from the network right
  // now, or returns '' when it can.
  function machWebReason(v) {
    var st = v.status || {};
    if (machineNeedsKey(v)) return 'Confirm this PC first';
    if (!st.checked) return 'Not checked yet: use Check now first';
    if (!st.online) return 'The PC is offline';
    if (st.webUIHost !== '0.0.0.0') return "Turn the web UI on in this PC's settings";
    if (!st.webUIOn) return 'The web UI is not reachable from the network';
    return '';
  }

  // machOpenWebHTML is the "Open web UI" button: a link to the PC's web UI
  // (new tab), or a disabled button that says why it is off.
  function machOpenWebHTML(v, cls) {
    var st = v.status || {};
    var why = machWebReason(v);
    if (why) {
      return '<span class="' + cls + ' machine-webui is-disabled" aria-disabled="true" title="' +
        escapeHtml(why) + '">Open web UI</span>';
    }
    var port = st.webUIPort || MACHINE_WEBUI_PORT;
    return '<a class="' + cls + ' machine-webui" href="http://' + escapeHtml(machineHostPart(v)) + ':' + port +
      '" target="_blank" rel="noopener" title="Open this PC\'s web UI in a new tab">Open web UI</a>';
  }

  function machineRowHTML(v) {
    var st = v.status || {};
    var needs = machineNeedsKey(v);
    var err = !needs && !st.online && st.error ?
      '<div class="machine-err">' + escapeHtml(st.error) + '</div>' : '';
    return '<div class="machine-row" role="button" tabindex="0" data-machine="' + escapeHtml(v.id) + '">' +
      '<div class="machine-cell machine-name"><span class="machine-title">' + escapeHtml(v.name) + '</span>' +
        '<span class="machine-addr">' + escapeHtml(machineAddress(v)) + '</span></div>' +
      '<div class="machine-cell machine-status">' + machineBadgeHTML(v) + machineChecksHTML(st) + err + '</div>' +
      '<div class="machine-cell machine-os"><span class="machine-label">System</span>' + escapeHtml(machineOSText(st)) + '</div>' +
      '<div class="machine-cell machine-oc"><div><span class="machine-prog">opencode</span> ' + machineOpencodeHTML(v) + '</div>' +
        '<div><span class="machine-prog">DSH</span> ' + machineDSHHTML(v) + '</div></div>' +
      '<div class="machine-cell machine-checked"><span class="machine-label">Last checked</span>' + escapeHtml(machineCheckedText(st)) + '</div>' +
      '<div class="machine-cell machine-actions">' + termButtonsHTML(v, 'data-term="' + escapeHtml(v.id) + '"', false) +
        machOpenDSHHTML(v, 'btn btn-sm') +
        machOpenWebHTML(v, 'btn btn-primary btn-sm') +
        '<button class="btn btn-secondary btn-sm" data-check="' + escapeHtml(v.id) + '"' +
        (needs ? ' disabled title="Confirm this PC first"' : '') + '>Check now</button></div>' +
      '</div>';
  }

  function machinesListHTML(list) {
    if (!list.length) {
      return '<div class="empty-state"><div class="empty-icon">' + icon('network', 28) + '</div>' +
        '<h3>No Remote PCs yet</h3>' +
        '<p>Add a Linux or macOS PC on your local network. GoProxy connects to it over SSH and can set up opencode there.</p></div>';
    }
    return '<div class="machine-table">' + MACHINE_HEAD + list.map(machineRowHTML).join('') + '</div>';
  }

  function wireMachinesList() {
    $$('.machine-row[data-machine]', viewEl).forEach(function (row) {
      row.addEventListener('click', function () {
        location.hash = '#/machines/' + encodeURIComponent(row.getAttribute('data-machine'));
      });
    });
    $$('[data-term]', viewEl).forEach(function (btn) {
      btn.addEventListener('click', function (e) {
        e.stopPropagation();
        var v = (mach.list || []).filter(function (x) { return x.id === btn.getAttribute('data-term'); })[0];
        if (v) termOpen(v, (termLast(v) || {}).id);
      });
    });
    $$('[data-check]', viewEl).forEach(function (btn) {
      btn.addEventListener('click', function (e) {
        e.stopPropagation();
        checkNow(btn.getAttribute('data-check'), btn);
      });
    });
    $$('[data-dsh-open]', viewEl).forEach(function (btn) {
      btn.addEventListener('click', function (e) {
        e.stopPropagation();
        var v = (mach.list || []).filter(function (x) { return x.id === btn.getAttribute('data-dsh-open'); })[0];
        if (v) openDSH(v);
      });
    });
    // The web UI button never opens the PC page (the row click does that).
    $$('.machine-webui', viewEl).forEach(function (a) {
      a.addEventListener('click', function (e) { e.stopPropagation(); });
    });
  }

  function paintMachinesList() {
    var el = $('#mach-body', viewEl);
    if (!el || CURRENT_VIEW !== 'machines' || machineIdFromHash()) return;
    el.innerHTML = machinesListHTML(mach.list || []);
    $('#mach-update-all', viewEl).hidden = !(mach.list || []).some(function (v) { return v.confirmed; });
    wireMachinesList();
  }

  // ---- Update everything ----

  // updatePlan says what Update everything does on one PC: a text for each
  // program, and whether anything is newer (null: the newest is not known).
  function updatePlan(v) {
    var st = v.status || {}, newest = mach.newest || {}, lines = [], news = false;
    if (!st.online) return { lines: ['Offline: left out'], news: false };
    [['opencode', st.opencodeVersion, v.opencodeUpdate, newest.opencode], ['DSH', st.dshVersion, v.dshUpdate, newest.dsh]].forEach(function (x) {
      if (!x[1]) return;
      if (x[0] === 'DSH' && x[2] && x[2] === v.dshSkipVersion) lines.push('DSH stays at ' + x[1] + ': you went back from ' + x[2]);
      else if (x[2]) { lines.push(x[0] + ' ' + x[1] + ' \u2192 ' + x[2]); news = true; }
      else if (x[3]) lines.push(x[0] + ' ' + x[1] + ' is the newest');
      else { lines.push(x[0] + ' ' + x[1] + ' (the newest version is not known yet)'); news = true; }
    });
    if (!lines.length) lines.push('Neither opencode nor DSH is installed: left out');
    return { lines: lines, news: news };
  }

  // openUpdateAll updates opencode and DSH on every PC that is online, and
  // shows each PC's progress. Closing the dialog stops nothing.
  function openUpdateAll() {
    loadMachines().then(function (list) {
      list = list.filter(function (v) { return v.confirmed; });
      var plans = list.map(updatePlan);
      var any = plans.some(function (p) { return p.news; });
      var busy = list.some(function (v) { return v.work; });
      var wrap = document.createElement('div');
      var timer = null;
      var dlg = openModal('Update everything', wrap, { onClose: function () { clearInterval(timer); readMachineView(); } });
      wrap.innerHTML = '<ul class="upd-list">' + list.map(function (v, i) {
        return '<li><strong>' + escapeHtml(v.name) + '</strong>' + plans[i].lines.map(function (l) { return '<div>' + escapeHtml(l) + '</div>'; }).join('') +
          (v.work && (v.status || {}).online ? '<div class="upd-busy">Working now: ' + escapeHtml(machineWorkText(v)) + '</div>' : '') + '</li>';
      }).join('') + '</ul>' +
        '<p class="setting-note">' + (any ? 'An updated program restarts, and a running answer stops.' + (busy ? ' When idle lets each PC finish first: it starts after 5 minutes without a request.' : '') :
          'Every PC that is online has the newest versions.') + '</p>' +
        '<div class="modal-footer"><button class="btn" data-upd="close">' + (any ? 'Cancel' : 'Close') + '</button>' +
        (any ? '<button class="btn ' + (busy ? 'btn-danger' : 'btn-primary') + '" data-upd="now">' + (busy ? 'Update now' : 'Update') + '</button>' : '') +
        (any && busy ? '<button class="btn btn-primary" data-upd="idle">When idle</button>' : '') + '</div>';
      wrap.addEventListener('click', function (e) {
        var b = e.target.closest('[data-upd]');
        if (!b) return;
        var what = b.getAttribute('data-upd');
        if (what === 'close') { dlg.close(); return; }
        $$('[data-upd]', wrap).forEach(function (x) { x.disabled = true; });
        api.post('/api/machines/update-all', { whenIdle: what === 'idle' }).then(function (res) {
          timer = showUpdateProgress(wrap, res.machines || []);
        }).catch(function (e) {
          dlg.close();
          toast(machineErrText(e, 'Could not start the updates.'), 'error');
        });
      });
    }).catch(function (e) { toast(machineErrText(e, 'Could not load Remote PCs.'), 'error'); });
  }

  // showUpdateProgress draws one row per PC and reads its job every 2 s until
  // all have ended. It returns the timer.
  function showUpdateProgress(wrap, rows) {
    wrap.innerHTML = '<ul class="upd-list">' + rows.map(function (r) {
      return '<li><strong>' + escapeHtml(r.name) + '</strong><div class="upd-state" role="status"></div></li>';
    }).join('') + '</ul><p class="setting-note">You can close this window; the updates go on. Each PC\u2019s page shows its log.</p>' +
      '<div class="modal-footer"><button class="btn btn-primary" data-upd="close">Close</button></div>';
    var cells = $$('.upd-state', wrap);
    function draw(i, html) { if (cells[i].innerHTML !== html) cells[i].innerHTML = html; }
    function read() {
      rows.forEach(function (r, i) {
        if (!r.jobId || r.done) return;
        api.get(machinePath(r.id, '/jobs/' + encodeURIComponent(r.jobId)), { quiet: true }).then(function (res) {
          var j = res.job, last = (j.lines || [])[(j.lines || []).length - 1] || 'Starting';
          r.done = j.done;
          if (j.done) draw(i, j.ok ? '<span class="badge badge-green">Done</span> ' + escapeHtml(last) : '<span class="badge badge-red">Failed</span> ' + escapeHtml(j.error || last));
          else if (j.waiting) draw(i, '<span class="badge badge-amber">Waits for an idle PC</span> <button class="btn btn-secondary btn-sm" data-wait="now">Do it now</button> <button class="btn btn-secondary btn-sm" data-wait="cancel">Cancel</button>');
          else draw(i, '<span class="machine-spin" aria-hidden="true"></span> ' + escapeHtml(last));
        }).catch(function () {});
      });
    }
    cells.forEach(function (c, i) {
      var r = rows[i];
      if (!r.jobId) draw(i, '<span class="badge badge-grey">Left out</span> ' + escapeHtml(r.skipped || ''));
      c.addEventListener('click', function (e) {
        var b = e.target.closest('[data-wait]');
        if (!b) return;
        b.disabled = true;
        api.post(machinePath(r.id, '/jobs/' + encodeURIComponent(r.jobId)), { 'do': b.getAttribute('data-wait') }, { quiet: true })
          .catch(function (e) { jobStartError(e, 'Could not do that.'); }).then(read);
      });
    });
    read();
    var timer = setInterval(function () {
      if (rows.every(function (r) { return !r.jobId || r.done; })) { clearInterval(timer); return; }
      read();
    }, 2000);
    return timer;
  }

  function loadMachines() {
    return api.get('/api/machines').then(function (res) {
      mach.list = (res && res.machines) || [];
      mach.publicKey = (res && res.publicKey) || '';
      mach.newest = (res && res.newest) || {};
      return mach.list;
    });
  }

  function loadMachinePage(id) {
    return api.get(machinePath(id)).then(function (res) {
      mach.page = { id: id, machine: res.machine, activity: res.activity || [] };
      return mach.page;
    });
  }

  // reloadMachineView re-reads whatever Remote PCs page is open.
  function reloadMachineView() {
    if (CURRENT_VIEW !== 'machines') return Promise.resolve();
    var id = machineIdFromHash();
    if (id) return loadMachinePage(id).then(paintMachinePage).catch(function () {});
    return loadMachines().then(paintMachinesList).catch(function () {});
  }

  // refreshMachinePage reads the open PC again. redraw says that more than its
  // status may have changed. While the owner types, only the status parts are
  // drawn; the rest follows with the next read.
  function refreshMachinePage(id, redraw) {
    return api.get(machinePath(id), { quiet: true }).then(function (res) {
      if (CURRENT_VIEW !== 'machines' || machineIdFromHash() !== id || !mach.page || mach.page.id !== id) return;
      var m = mach.page.machine, now = res.machine;
      var moved = jobKey(m) !== jobKey(now);
      mach.stale = mach.stale || redraw || moved;
      if (mach.stale && !machineTyping()) {
        mach.page = { id: id, machine: now, activity: res.activity || [] };
        paintMachinePage();
        return;
      }
      // The buttons on the page hold this machine object: update it in place.
      m.status = now.status;
      m.work = now.work;
      m.terminals = now.terminals;
      m.apps = now.apps;
      m.job = now.job;
      m.waitingJob = now.waitingJob;
      paintMachineStatus();
      if (moved) { adoptJob(m); paintJobPanel(); }
    }).catch(function () {});
  }

  // machineTyping is true while a text field or list of the PC page has the focus.
  function machineTyping() {
    var ae = document.activeElement;
    return !!(ae && ae.closest('#mach-page') && (ae.tagName === 'SELECT' || ae.tagName === 'TEXTAREA' ||
      (ae.tagName === 'INPUT' && ae.type !== 'checkbox' && ae.type !== 'radio')));
  }

  // keepEdits remembers the unsaved fields below root and returns a function
  // that puts them back after a redraw. Models and the wait for the first
  // answer keep their own nodes.
  function keepEdits(root) {
    function each(fn) {
      $$('input, textarea', root).forEach(function (f) {
        if (f.closest('#mach-models, .mach-wait-node')) return;
        var tick = f.type === 'checkbox' || f.type === 'radio';
        fn(f, f.id || f.className + '|' + (tick ? f.value : f.name), tick);
      });
    }
    var edits = {}, any = false;
    each(function (f, key, tick) {
      if (tick ? f.checked !== f.defaultChecked : f.value !== f.defaultValue) {
        edits[key] = tick ? f.checked : f.value;
        any = true;
      }
    });
    return function () {
      if (!any) return;
      each(function (f, key, tick) {
        if (!(key in edits) || (tick ? f.checked : f.value) === edits[key]) return;
        if (tick) f.checked = edits[key]; else f.value = edits[key];
        f.dispatchEvent(new Event('change', { bubbles: true })); // what depends on it follows
      });
    };
  }

  // checkMachine runs one status check. auto marks a check nobody asked for,
  // which the API stores without an activity entry; a manual check does add one.
  function checkMachine(id, auto) {
    return api.post(machinePath(id, '/check'), auto ? { auto: true } : {}).then(function (res) {
      return (res && res.status) || {};
    });
  }

  function checkNow(id, btn) {
    if (btn) btn.disabled = true;
    return checkMachine(id).then(function (st) {
      toast(st.online ? 'Checked: online' : 'Checked: offline' + (st.error ? ' — ' + st.error : ''),
        st.online ? 'success' : 'error');
      return reloadMachineView();
    }).catch(function (e) {
      toast(machineErrText(e, 'Check failed'), 'error');
    }).then(function () {
      if (btn && btn.isConnected) btn.disabled = false;
    });
  }

  // checkStaleMachines checks, one at a time, the PCs the daemon has no recent
  // status of (just added, or GoProxy just started). It checks the others
  // itself, also with no browser open.
  function checkStaleMachines(list) {
    var sec = machineCheckSec();
    if (mach.inflight || sec <= 0) return;
    var ids = list.filter(function (v) {
      var at = Date.parse((v.status || {}).checked || '');
      return !machineNeedsKey(v) && !(Date.now() - at < 2 * sec * 1000);
    }).map(function (v) { return v.id; });
    if (!ids.length) return;
    mach.inflight = true;
    ids.reduce(function (p, id) {
      return p.then(function () { return checkMachine(id, true).catch(function () {}); });
    }, Promise.resolve()).then(function () {
      mach.inflight = false;
      return readMachineView();
    });
  }

  // machineCheckSec is the Settings value in seconds: 0 means never (only
  // Check now). A missing value means the default, 60.
  function machineCheckSec() {
    var st = state.data && state.data.settings;
    var v = st && st.machineCheckSec;
    return (typeof v === 'number' && isFinite(v) && v >= 0) ? v : 60;
  }

  // readMachineView reads the open list or PC again, without checking a PC.
  function readMachineView() {
    if (CURRENT_VIEW !== 'machines') return Promise.resolve();
    mach.lastRead = Date.now();
    var id = machineIdFromHash();
    if (id) return refreshMachinePage(id, false);
    return loadMachines().then(paintMachinesList).catch(function () {});
  }

  function stopMachinesTimer() {
    if (mach.timer) { clearInterval(mach.timer); mach.timer = null; }
  }

  // One 1 s ticker runs while a Remote PCs view is open (the list or a PC
  // page). It reads the PCs again when the settings interval has passed, and
  // never while the tab is hidden, so a changed interval applies without a
  // reload. Leaving the view stops it (renderView).
  function startMachinesTimer() {
    if (mach.timer) return;
    mach.timer = setInterval(machineAutoTick, 1000);
  }

  function machineAutoTick() {
    if (CURRENT_VIEW !== 'machines' || document.hidden) return;
    var sec = machineCheckSec();
    if (sec <= 0 || Date.now() - mach.lastRead < sec * 1000) return;
    readMachineView();
  }

  document.addEventListener('visibilitychange', function () {
    if (document.hidden || CURRENT_VIEW !== 'machines') return;
    machineAutoTick(); // only when the interval has passed since the last read
  });

  function renderMachinesView() {
    var id = machineIdFromHash();
    if (id) { renderMachinePage(id); return; }
    viewEl.innerHTML = '<div class="view-header"><div><h2>Remote PCs</h2>' +
      '<p class="view-sub">Linux and macOS computers on your local network. GoProxy reaches them over SSH.</p></div>' +
      '<div class="view-actions"><button class="btn btn-secondary" id="mach-update-all" hidden>Update everything</button>' +
      '<button class="btn btn-primary" id="mach-add">' + icon('plus', 16) + ' Add PC</button></div></div>' +
      '<div id="mach-body">' + (mach.list ? machinesListHTML(mach.list) : '<div class="setting-sub">Loading…</div>') + '</div>';
    wireMachinesList();
    $('#mach-add', viewEl).addEventListener('click', openAddMachine);
    $('#mach-update-all', viewEl).addEventListener('click', openUpdateAll);
    var firstLoad = !mach.timer;
    startMachinesTimer();
    mach.lastRead = Date.now();
    loadMachines().then(function () {
      paintMachinesList();
      if (firstLoad) checkStaleMachines(mach.list);
    }).catch(function () {
      var el = $('#mach-body', viewEl);
      if (el && !mach.list) el.innerHTML = '<div class="error-state"><p>Could not load Remote PCs. Check the connection and try again.</p></div>';
    });
  }

  // ---- PC page ----

  function renderMachinePage(id) {
    var firstLoad = !mach.timer;
    startMachinesTimer();
    mach.revealed = null;
    mach.usage = null;
    viewEl.innerHTML = '<div class="machine-back"><a href="#/machines" class="btn btn-ghost btn-sm">&larr; Remote PCs</a></div>' +
      '<div id="mach-page"><div class="setting-sub">Loading…</div></div>';
    mach.lastRead = Date.now();
    mach.found = null;
    loadMachinePage(id).then(function (p) {
      paintMachinePage();
      if (firstLoad) checkStaleMachines([p.machine]);
    }).catch(function (e) {
      var el = $('#mach-page', viewEl);
      if (el) el.innerHTML = '<div class="error-state"><p>' + escapeHtml(machineErrText(e, 'Could not load this PC.')) + '</p></div>';
    });
    if (mach.job && !mach.job.done) { startJobPoll(); followJob(); }
  }

  function paintMachinePage() {
    var el = $('#mach-page', viewEl);
    if (!el || CURRENT_VIEW !== 'machines' || !mach.page || mach.page.id !== machineIdFromHash()) return;
    var v = mach.page.machine;
    var st = v.status || {};
    var needs = machineNeedsKey(v);
    adoptJob(v);
    var acts = mach.page.activity.slice().sort(function (a, b) {
      return Date.parse(b.time) - Date.parse(a.time);
    });
    var html = '<div class="view-header"><div><h2>' + escapeHtml(v.name) + '</h2>' +
      '<p class="view-sub">' + escapeHtml(machineAddress(v)) + '</p></div></div>';

    if (v.pendingKey && v.pendingKey.changed) {
      html += '<div class="machine-alert"><strong>' + "This PC's identity changed. Confirm only if you reinstalled it." + '</strong>' +
        '<div>New fingerprint: <span class="mono">' + escapeHtml(v.pendingKey.fingerprint) + '</span></div>' +
        '<div class="machine-alert-actions"><button class="btn btn-danger btn-sm" id="mach-confirm-key">Confirm new key</button></div></div>';
    } else if (!v.confirmed) {
      html += '<div class="machine-alert machine-alert-info"><strong>' + "Confirm this is the PC's key" + '</strong>' +
        '<div>Fingerprint: <span class="mono">' + escapeHtml(machineFingerprint(v)) + '</span></div>' +
        '<div class="machine-alert-actions"><button class="btn btn-primary btn-sm" id="mach-confirm-key">Confirm key</button></div></div>';
    }

    html += '<section class="card machine-section"><div class="card-header"><h3>Overview</h3>' +
      '<div class="view-actions"><span id="mach-term-slot">' + termButtonsHTML(v, 'id="mach-term-open"', true) + '</span>' +
      machOpenDSHHTML(v, 'btn btn-sm') +
      '<span id="mach-webui-slot">' + machOpenWebHTML(v, 'btn btn-primary btn-sm') + '</span>' +
      '<button class="btn btn-secondary btn-sm" id="mach-check"' + (needs ? ' disabled' : '') + '>Check now</button>' +
      '<button class="btn btn-secondary btn-sm" id="mach-rename">Rename</button></div></div>' +
      '<div class="machine-facts" id="mach-facts">' + machFactsHTML(v) + '</div>' +
      '<div id="mach-status-note">' + machStatusNoteHTML(v) + '</div>' +
      '</section>';

    html += '<div id="mach-job-holder">' + machJobHTML() + '</div>';
    html += machOCSectionHTML(v);
    html += '<div id="mach-models-slot"></div>';
    html += machWebSectionHTML(v);
    html += machDSHSectionHTML(v);
    html += machAppsSectionHTML(v);
    html += machUsageSectionHTML(v);

    html += '<section class="card machine-section"><div class="card-header"><h3>Activity</h3></div>' +
      '<div id="mach-mcp-access"></div>';
    if (!acts.length) {
      html += '<p class="muted">Nothing yet.</p>';
    } else {
      html += '<ol class="machine-activity">' + acts.map(function (a) {
        // MCP calls: the command, path or SSH grant, in a block that opens on click.
        var mcpCall = /^(Command by |SSH access by |Job started by |Job stopped by |File read by |File written by )/.test(a.action || '');
        var detail = !a.detail ? '' : mcpCall
          ? '<pre class="mcp-detail" role="button" tabindex="0" aria-expanded="false">' + escapeHtml(a.detail) + '</pre>'
          : '<div class="muted">' + escapeHtml(a.detail) + '</div>';
        return '<li><span class="machine-act-time">' + escapeHtml(new Date(a.time).toLocaleString()) + '</span> ' +
          '<strong>' + escapeHtml(a.action) + '</strong> ' +
          '<span class="badge ' + (a.result === 'ok' || /^exit 0 /.test(a.result || '') ? 'badge-green' : 'badge-red') + '">' + escapeHtml(a.result) + '</span>' +
          detail + '</li>';
      }).join('') + '</ol>';
    }
    html += '</section>';

    html += '<section class="card machine-section machine-danger"><div class="card-header"><h3>Remove</h3></div>' +
      '<p class="muted">Forgets this PC in GoProxy. You can also remove GoProxy\'s key from the PC.</p>' +
      '<button class="btn btn-danger btn-sm" id="mach-remove">Remove PC</button></section>';

    // Replacing the page takes the focus away; remember it for the Models
    // section, whose node is put back below.
    var focused = mach.models && mach.models.node.contains(document.activeElement) ? document.activeElement :
      (mach.wait && mach.wait.node.contains(document.activeElement) ? document.activeElement : null);
    var putBack = keepEdits(el);
    el.innerHTML = html;
    mach.stale = false;
    var actList = $('.machine-activity', el);
    if (actList) actList.addEventListener('click', function (e) {
      var pre = e.target.closest && e.target.closest('.mcp-detail');
      if (!pre) return;
      var open = pre.classList.toggle('open');
      pre.setAttribute('aria-expanded', open ? 'true' : 'false');
    });
    loadMachineMcpAccess(v.id);
    attachMachModels(v, focused);
    attachMachWait(v, focused);
    // One handler on the holder: the panel inside is redrawn while a job runs.
    $('#mach-job-holder', el).addEventListener('click', function (e) {
      if (e.target.closest('[data-job-close]')) closeJobPanel();
      var w = e.target.closest('[data-wait]');
      if (w) endJobWait(v.id, v.waitingJob, w);
    });
    var c = $('#mach-check', el);
    if (c) c.addEventListener('click', function () { checkNow(v.id, c); });
    $('#mach-rename', el).addEventListener('click', function () { openRenameMachine(v); });
    $('#mach-remove', el).addEventListener('click', function () { openRemoveMachine(v); });
    var ck = $('#mach-confirm-key', el);
    if (ck) ck.addEventListener('click', function () { confirmMachineKey(v, ck); });
    // On the holders: the buttons inside are drawn again with the status.
    $('#mach-term-slot', el).addEventListener('click', function (e) {
      if (e.target.closest('[data-term-new]')) termOpen(v);
      else if (e.target.closest('#mach-term-open')) termOpen(v, (termLast(v) || {}).id);
    });
    $('#mach-facts', el).addEventListener('click', function (e) {
      var go = e.target.closest('[data-term-go]'), end = e.target.closest('[data-term-end]');
      if (go) termOpen(v, go.getAttribute('data-term-go'));
      else if (end) termConfirmEnd(v, end.getAttribute('data-term-end'));
    });
    discloseSections(el, 'pc', {});
    wireMachineSections(v, el);
    wireApps(v, el);
    putBack();
    if (!mach.usage || mach.usage.machineId !== v.id) loadMachineUsage(v);
  }

  // machFactsHTML and machStatusNoteHTML are the status parts of the Overview
  // (repainted by paintMachineStatus).
  function machFactsHTML(v) {
    var st = v.status || {};
    return machineFact('Status', machineBadgeHTML(v)) +
      machineFact('System', escapeHtml(machineOSText(st))) +
      machineFact('opencode', machineOpencodeHTML(v)) +
      machineFact('DSH', machineDSHHTML(v)) +
      (st.online ? machineFact('Working now', escapeHtml(machineWorkText(v))) : '') +
      ((v.terminals || []).length ? machineFact('Terminals', termKeptHTML(v)) : '') +
      machineFact('Last checked', escapeHtml(machineCheckedText(st))) +
      machineFact('Host key', '<span class="mono">' + escapeHtml(machineFingerprint(v)) + '</span>');
  }

  function machStatusNoteHTML(v) {
    var st = v.status || {};
    return (!machineNeedsKey(v) && !st.online && st.error) ? '<p class="setting-note">' + escapeHtml(st.error) + '</p>' : '';
  }

  // paintMachineStatus repaints only the status parts of the open PC page
  // after a periodic read: the facts, the note, the web UI link and state,
  // and the Web UI controls' enabled state. Typed text, the job log, Models
  // and the terminal are not touched.
  function paintMachineStatus() {
    var el = $('#mach-page', viewEl);
    if (!el || !mach.page || mach.page.id !== machineIdFromHash()) return;
    var v = mach.page.machine;
    var st = v.status || {};
    var facts = $('#mach-facts', el);
    if (facts) facts.innerHTML = machFactsHTML(v);
    var note = $('#mach-status-note', el);
    if (note) note.innerHTML = machStatusNoteHTML(v);
    var slot = $('#mach-webui-slot', el);
    if (slot) slot.innerHTML = machOpenWebHTML(v, 'btn btn-primary btn-sm');
    var terms = $('#mach-term-slot', el);
    if (terms) terms.innerHTML = termButtonsHTML(v, 'id="mach-term-open"', true);
    var line = $('#mach-web .machine-state', el);
    if (line) line.textContent = machWebState(v);
    var off = !(!!st.online && !machineNeedsKey(v) && !machineBusy(v)) || !!st.opencodeTooOld;
    ['#mach-web-lan', '#mach-web-apply', '#mach-web-new'].forEach(function (sel) {
      var c = $(sel, el);
      if (c) c.disabled = off;
    });
  }

  function confirmMachineKey(v, btn) {
    if (btn) btn.disabled = true;
    return api.post(machinePath(v.id, '/hostkey'), { fingerprint: machineFingerprint(v) }).then(function () {
      toast('Key confirmed', 'success');
      return reloadMachineView();
    }).catch(function (e) {
      toast(machineErrText(e, 'Could not confirm the key'), 'error');
      if (btn) btn.disabled = false;
    });
  }

  function openRenameMachine(v) {
    var body = document.createElement('div');
    body.innerHTML = machineField('mach-rename-name', 'Name', 'text', v.name, '') +
      '<div class="machine-dlg-err" id="mach-rename-err" hidden></div>';
    var dlg = openModal('Rename PC', body, {
      actions: [
        { label: 'Cancel' },
        {
          label: 'Save',
          variant: 'btn-primary',
          onClick: function () {
            var name = $('#mach-rename-name', body).value.trim();
            if (!name) { errShow('mach-rename-err', body, 'Give the PC a name.'); return false; }
            api.patch(machinePath(v.id), { name: name }).then(function () {
              dlg.close();
              toast('Renamed', 'success');
              return reloadMachineView();
            }).catch(function (e) { errShow('mach-rename-err', body, machineErrText(e, 'Rename failed.')); });
            return false;
          }
        }
      ]
    });
  }

  function openRemoveMachine(v) {
    var body = document.createElement('div');
    body.innerHTML = '<p class="confirm-text">' + escapeHtml('Remove ' + v.name + ' from GoProxy?') + '</p>' +
      '<label class="machine-check"><input type="checkbox" id="mach-rm-key"> <span>' + "Also remove GoProxy's key from the PC" + '</span></label>' +
      '<p class="setting-note">If the key cannot be removed, the PC stays in GoProxy so you can try again.</p>' +
      '<div class="machine-dlg-err" id="mach-rm-err" hidden></div>';
    var dlg = openModal('Remove PC', body, {
      actions: [
        { label: 'Cancel' },
        {
          label: 'Remove PC',
          variant: 'btn-danger',
          onClick: function () {
            var tick = $('#mach-rm-key', body).checked;
            api.del(machinePath(v.id), { query: tick ? { removeKey: '1' } : undefined }).then(function () {
              dlg.close();
              mach.page = null;
              mach.list = (mach.list || []).filter(function (x) { return x.id !== v.id; });
              toast('PC removed', 'success');
              location.hash = '#/machines';
            }).catch(function (e) { errShow('mach-rm-err', body, machineErrText(e, 'Remove failed.')); });
            return false;
          }
        }
      ]
    });
  }

  // ---- PC setup: opencode, Web UI and Usage (Task 4) ----
  // Actions run as jobs on the API (core/internal/admin/machines.go). mach.job
  // is the job the page follows; its lines come from GET .../jobs/<id>, and the
  // machine.job event says when to fetch again. mach.revealed holds a web UI
  // password the owner asked to see on this page only.
  var MACHINE_WEBUI_PORT = 49374;
  var JOB_POLL_MS = 3000;

  // machineUserName is the GoProxy user the connect action creates for a PC.
  function machineUserName(v) { return 'opencode on ' + v.name; }

  // machineUserFor finds the PC's GoProxy user by the id Connect stored
  // (consoleUserID); the name match is only a fallback for PCs connected
  // before that id existed, since renaming the PC would break it.
  function machineUserFor(v) {
    var users = (state.data && state.data.users) || [];
    var i;
    if (v.consoleUserID) {
      for (i = 0; i < users.length; i++) {
        if (users[i].id === v.consoleUserID) return users[i];
      }
    }
    for (i = 0; i < users.length; i++) {
      if (users[i].name === machineUserName(v)) return users[i];
    }
    return null;
  }

  // machineBusy is true while a job runs on this PC. One that waits for the PC
  // to be idle does not keep other actions from running.
  function machineBusy(v) {
    var j = mach.job;
    if (j && j.machineId === v.id && !j.done) return true;
    return !!v.job && !(j && j.jobId === v.job.id);
  }

  // machineHostPart is the PC's address as a URL host (IPv6 in brackets).
  function machineHostPart(v) {
    return v.host.indexOf(':') >= 0 ? '[' + v.host + ']' : v.host;
  }

  // ---- jobs ----

  var MODELS_JOB = 'Save models';
  var WAIT_JOB = 'Save wait for the first answer';

  // PC_JOBS names the actions of core/internal/machines, for a job that was
  // started somewhere else, and says which programs each one restarts.
  var PC_JOBS = {
    install: ['Install opencode'],
    update: ['Update opencode', 'opencode'],
    connect: ['Connect to GoProxy'],
    disconnect: ['Disconnect from GoProxy', 'opencode'],
    webui: ['Apply web UI settings', 'opencode'],
    setup: ['Setup OpenCode', 'opencode'],
    models: [MODELS_JOB, 'opencode'],
    headertimeout: [WAIT_JOB, 'opencode'],
    'dsh-setup': ['Set up DSH', 'dsh'],
    'dsh-update': ['Update DSH', 'dsh'],
    'dsh-restart': ['Restart the DSH web UI', 'dsh'],
    'dsh-rollback': ['Change the DSH version', 'dsh'],
    'dsh-disconnect': ['Disconnect DSH', 'dsh'],
    'dsh-linger': ['Keep DSH running after logout'],
    'dsh-refresh': ['Bring DSH up to date with GoProxy'],
    'update-all': ['Update everything', 'opencode', 'dsh']
  };
  var SAVED_FOR_LATER = 'Saved in GoProxy. It goes live when opencode on this PC is idle.';
  var PC_PROGRAMS = { opencode: 'opencode', dsh: 'DSH' };

  function jobName(action) { return (PC_JOBS[action] || [action])[0]; }

  // jobStops lists the programs an action restarts.
  function jobStops(action) { return (PC_JOBS[action] || []).slice(1); }

  function workText(w) {
    if (!w.open) return 'last request ' + agoText(w.ended);
    return w.open + (w.open === 1 ? ' open request' : ' open requests') + ', the oldest started ' + agoText(w.since);
  }

  // machineWorkText says which programs work with GoProxy right now.
  function machineWorkText(v) {
    var work = v.work || {};
    return Object.keys(PC_PROGRAMS).filter(function (k) { return work[k]; }).map(function (k) {
      return PC_PROGRAMS[k] + ': ' + workText(work[k]);
    }).join(' · ') || 'nothing';
  }

  // askWhenBusy reads what the PC is doing and, when the action would stop it,
  // asks the owner first. It answers what the call needs in its body ({} or
  // {whenIdle: true}), or null for Cancel. canWait is false for the actions
  // GoProxy only runs at once.
  function askWhenBusy(v, action, canWait) {
    return api.get(machinePath(v.id), { quiet: true }).then(function (res) {
      var work = (res.machine || {}).work || {};
      var busy = jobStops(action).filter(function (k) { return work[k]; });
      if (!busy.length) return {};
      return new Promise(function (resolve) {
        var box = document.createElement('div');
        box.innerHTML = busy.map(function (k) {
          return '<p class="confirm-text"><strong>' + PC_PROGRAMS[k] + ' on ' + escapeHtml(v.name) + ' is working</strong> (' +
            escapeHtml(workText(work[k])) + ').</p>';
        }).join('') + '<p class="setting-note">This action restarts it: a running answer stops.' +
          (canWait ? ' When idle starts it by itself after 5 minutes without a request.' : '') + '</p>';
        var actions = [
          { label: 'Cancel', onClick: function () { resolve(null); } },
          { label: 'Do it now', variant: 'btn-danger', onClick: function () { resolve({}); } }
        ];
        if (canWait) actions.push({ label: 'When idle', variant: 'btn-primary', onClick: function () { resolve({ whenIdle: true }); } });
        openModal(jobName(action), box, { actions: actions, onClose: function () { resolve(null); } });
      });
    });
  }

  // startMachineJob asks the API to run one action and follows the job it
  // answers with. A second action on the same PC is refused (409).
  function startMachineJob(v, path, body, label) {
    if (machineBusy(v)) { toast('Another action is running on this PC.', 'error'); return Promise.resolve(); }
    var action = path.replace(/^\/(actions\/)?/, '');
    return askWhenBusy(v, action, action !== 'dsh-disconnect').then(function (wait) {
      if (!wait) return;
      return api.post(machinePath(v.id, path), Object.assign({}, body, wait)).then(function (res) {
        if (wait.whenIdle) jobWaits(v, label);
        else followNewJob(v, res, label);
      });
    }).catch(function (e) { jobStartError(e, 'Could not start this action.'); });
  }

  function jobStartError(e, fallback) {
    toast(e && e.status === 409 && e.data && e.data.error ? capitalize(e.data.error) + '.' : machineErrText(e, fallback), 'error');
  }

  function capitalize(s) { return s.charAt(0).toUpperCase() + s.slice(1); }

  // jobWaits shows an action that starts by itself later.
  function jobWaits(v, label) {
    toast(label + ' starts when the PC is idle.', 'success');
    return refreshMachinePage(v.id, true).then(function () { showJobCard(label); });
  }

  // showJobCard scrolls to the job the owner just started. The two Save
  // buttons show their result beside themselves.
  function showJobCard(label) {
    var card = $('#mach-job-holder', viewEl);
    if (!card || label === MODELS_JOB || label === WAIT_JOB) return;
    var top = card.getBoundingClientRect().top;
    if (top < 60 || top > window.innerHeight - 120) card.scrollIntoView({ block: 'start' });
  }

  // machineWorkChanged reads the open PC again when a request of one of its
  // programs starts, moves on or ends, at most once in half a second.
  function machineWorkChanged(a) {
    var v = CURRENT_VIEW === 'machines' && mach.page && mach.page.machine;
    if (!v || !a || !a.userId || (a.userId !== v.consoleUserID && a.userId !== v.dshUserID) || mach.workTimer) return;
    mach.workTimer = setTimeout(function () {
      mach.workTimer = null;
      if (CURRENT_VIEW === 'machines' && machineIdFromHash() === v.id) refreshMachinePage(v.id, false);
    }, 500);
  }

  function endJobWait(id, job, btn) {
    if (!job) return Promise.resolve();
    btn.disabled = true;
    return api.post(machinePath(id, '/jobs/' + encodeURIComponent(job.id)), { 'do': btn.getAttribute('data-wait') }, { quiet: true })
      .catch(function (e) { jobStartError(e, 'Could not do that.'); })
      .then(function () { return refreshMachinePage(id, true); });
  }

  // jobKey changes when another job runs or waits on the PC.
  function jobKey(v) { return [(v.job || {}).id, (v.waitingJob || {}).id].join(); }

  // adoptJob follows the job that runs on the open PC when this page did not
  // start it: after a reload, from another browser, or by GoProxy itself.
  function adoptJob(v) {
    var j = v.job;
    if (!j || (mach.job && mach.job.machineId === v.id && (mach.job.jobId === j.id || !mach.job.done))) return;
    mach.job = newJob(v.id, j.id, jobName(j.action));
    startJobPoll();
    followJob();
  }

  function newJob(machineId, jobId, label) {
    return { machineId: machineId, jobId: jobId, label: label, lines: [], done: false, ok: false, error: '' };
  }

  function followNewJob(v, res, label) {
    mach.job = newJob(v.id, res.jobId, label);
    paintMachinePage();
    showJobCard(label);
    startJobPoll();
    followJob();
  }

  // startSetupJob starts Setup OpenCode. With mcpMachines it makes an MCP key,
  // so the server may want the admin password again (a web login older than
  // 10 minutes): then it asks and repeats the call with adminPassword (the
  // body's password is the web UI password).
  function startSetupJob(v, body) {
    if (machineBusy(v)) { toast('Another action is running on this PC.', 'error'); return; }
    var go = function (b) {
      return api.post(machinePath(v.id, '/actions/setup'), b, { quiet: true }).then(function (res) {
        followNewJob(v, res, 'Setup OpenCode');
      });
    };
    askWhenBusy(v, 'setup', false).then(function (ok) { return ok && go(body); }).catch(function (e) {
      if (e && e.status === 401 && e.data && e.data.error === 'password required') {
        machineAskAdminPassword(v, 'Setup OpenCode', function (pw) {
          return go(Object.assign({}, body, { adminPassword: pw }));
        });
        return;
      }
      jobStartError(e, 'Could not start this action.');
    });
  }

  // followJob reads the current job. Its lines only change the log panel; the
  // end of the job runs jobFinished once.
  function followJob() {
    var j = mach.job;
    if (!j || j.done) return;
    api.get(machinePath(j.machineId, '/jobs/' + encodeURIComponent(j.jobId)), { quiet: true }).then(function (res) {
      if (mach.job !== j || !res || !res.job) return;
      var wasDone = j.done;
      j.lines = res.job.lines || [];
      j.done = !!res.job.done;
      j.ok = !!res.job.ok;
      j.error = res.job.error || '';
      if (j.done && !wasDone) { jobFinished(j); return; }
      paintJobPanel();
    }).catch(function () {});
  }

  // jobFinished tells the owner the result, then re-reads the PC: the action
  // changed its status (installed, connected, web UI on or off).
  function jobFinished(j) {
    stopJobPoll();
    toast(j.ok ? j.label + ' finished.' : j.label + ' failed' + (j.error ? ': ' + j.error : '.'), j.ok ? 'success' : 'error');
    mach.usage = null;
    if (j.label === MODELS_JOB) {
      // The last line says what is live; it belongs beside the Save button.
      if (mach.models && mach.models.machineId === j.machineId) {
        mach.models.result = { ok: j.ok, text: j.ok ? (j.lines[j.lines.length - 1] || 'Saved.') : 'Saved in GoProxy, but not live: ' + (j.error || 'unknown error') };
      }
    } else if (j.label === WAIT_JOB) {
      if (mach.wait && mach.wait.machineId === j.machineId) {
        mach.wait.result = { ok: j.ok, text: j.ok ? (j.lines[j.lines.length - 1] || 'Saved.') : 'Saved in GoProxy, but not live: ' + (j.error || 'unknown error') };
      }
    } else if (mach.models && !mach.models.dirty) {
      mach.models = null; // a setup can change the list
    }
    paintMachinePage();
    var refreshed = (state.refresh ? state.refresh('live') : Promise.resolve());
    Promise.resolve(refreshed).catch(function () {}).then(function () {
      return checkMachine(j.machineId).catch(function () {});
    }).then(function () {
      return reloadMachineView();
    });
  }

  // The poll is a safety net for a missed machine.job event; it runs only
  // while the owner has that PC open.
  function stopJobPoll() {
    if (mach.jobTimer) { clearInterval(mach.jobTimer); mach.jobTimer = null; }
  }

  function startJobPoll() {
    stopJobPoll();
    mach.jobTimer = setInterval(function () {
      if (!mach.job || mach.job.done) { stopJobPoll(); return; }
      if (CURRENT_VIEW !== 'machines' || machineIdFromHash() !== mach.job.machineId) return;
      followJob();
    }, JOB_POLL_MS);
  }

  // machWaitingHTML is the card of an action that waits for the PC to be idle.
  function machWaitingHTML() {
    var j = mach.page && mach.page.machine.waitingJob;
    if (!j) return '';
    var who = jobStops(j.action).map(function (k) { return PC_PROGRAMS[k]; }).join(' and ');
    return '<section class="card machine-section" id="mach-waiting"><div class="card-header machine-job-head"><h3>' + escapeHtml(jobName(j.action)) + '</h3>' +
      '<span class="badge badge-amber">Waits for an idle PC</span></div>' +
      '<p class="machine-state">Starts after 5 minutes without a request from ' + escapeHtml(who) + ' on this PC, within 24 hours. You can close this page. If GoProxy restarts before that, start the action again.</p>' +
      '<div class="machine-btns"><button class="btn btn-secondary btn-sm" data-wait="now">Do it now</button>' +
      '<button class="btn btn-secondary btn-sm" data-wait="cancel">Cancel</button></div></section>';
  }

  function machJobHTML() { return machWaitingHTML() + machRunningHTML(); }

  function machRunningHTML() {
    var j = mach.job;
    if (!j || !mach.page || j.machineId !== mach.page.id) return '';
    var status = j.done ?
      (j.ok ? '<span class="badge badge-green">Done</span>' : '<span class="badge badge-red">Failed</span>') :
      '<span class="machine-spin" aria-hidden="true"></span><span class="muted">Running…</span>';
    var text = j.lines.join('\n') || (j.done ? '' : 'Waiting for output…');
    var err = j.done && !j.ok && j.error ? '<p class="machine-dlg-err">' + escapeHtml(j.error) + '</p>' : '';
    return '<section class="card machine-section" id="mach-job" aria-live="polite">' +
      '<div class="card-header machine-job-head"><h3>' + escapeHtml(j.label) + '</h3><span class="machine-job-state">' + status +
      (j.done ? '<button class="btn btn-secondary btn-sm" data-job-close>Close</button>' : '') + '</span></div>' +
      '<pre class="machine-job-log" aria-label="Job output">' + escapeHtml(text) + '</pre>' + err + '</section>';
  }

  // The log of a finished job stays until the owner closes it.
  function closeJobPanel() {
    if (!mach.job || !mach.job.done) return;
    mach.job = null;
    paintJobPanel();
  }

  // paintJobPanel redraws only the log panel, so typing in the page survives.
  function paintJobPanel() {
    var h = $('#mach-job-holder', viewEl);
    if (!h) return;
    h.innerHTML = machJobHTML();
    if (mach.models) updateMachModelsBar(mach.models);
    if (mach.wait) updateWaitBar(mach.wait);
    var log = $('.machine-job-log', h);
    if (log) log.scrollTop = log.scrollHeight;
  }

  // ---- opencode ----

  function machOpencodeLine(v) {
    var st = v.status || {};
    if (!st.online) return st.checked ? 'The PC is offline, so its opencode state is unknown.' : 'Not checked yet.';
    if (!st.opencodePath) return 'Not installed';
    if (st.opencodeTooOld) return 'Installed ' + st.opencodeVersion + '. That is OpenCode 1, which cannot work with GoProxy; Setup OpenCode updates it.';
    if (st.connected) return 'Connected to GoProxy · ' + (st.lastUsed ? 'last used ' + agoText(st.lastUsed) : 'not used yet');
    return st.opencodeVersion ? 'Installed ' + st.opencodeVersion : 'Installed';
  }

  function machOCSectionHTML(v) {
    var st = v.status || {};
    var installed = !!st.opencodePath;
    var conn = !!st.connected;
    var up = !!st.online && !machineNeedsKey(v) && !machineBusy(v);
    var why = machineNeedsKey(v) ? 'Confirm this PC first' : (machineBusy(v) ? 'Wait for the running job' : '');
    function btn(id, label, on, variant) {
      return '<button class="btn ' + (variant || 'btn-secondary') + ' btn-sm" id="' + id + '"' +
        (on ? '' : ' disabled' + (why ? ' title="' + escapeHtml(why) + '"' : '')) + '>' + escapeHtml(label) + '</button>';
    }
    var btns = btn('mach-oc-install', 'Install', up && !installed) +
      btn('mach-oc-update', st.opencodeTooOld ? 'Update to OpenCode 2' : 'Update', up && installed) +
      btn('mach-oc-connect', 'Connect to GoProxy', up && installed && !conn && !st.opencodeTooOld) +
      btn('mach-oc-disconnect', 'Disconnect', up && conn);
    // Everything in one go; the single steps stay available below.
    var ready = conn && st.webUIOn && !st.opencodeTooOld;
    var setup = btn('mach-oc-setup', 'Setup OpenCode', up, ready ? '' : 'btn-primary');
    return '<section class="card machine-section" id="mach-oc"><div class="card-header"><h3>opencode</h3></div>' +
      '<p class="machine-state">' + escapeHtml(machOpencodeLine(v)) +
      (st.opencodeUntested && !st.opencodeTooOld ? ' <span class="badge badge-amber">untested version</span>' : '') + newVersionHTML(v.opencodeUpdate) + '</p>' +
      '<p class="setting-note">Setup OpenCode installs or updates opencode, connects it to GoProxy, sets its default model and turns on its web UI with your password.</p>' +
      '<div class="machine-btns">' + setup + '</div>' +
      '<details class="machine-more"' + (mach.moreOpen ? ' open' : '') + '><summary>Single steps</summary><div class="machine-btns">' + btns + '</div></details>' +
      '<div id="mach-wait-slot"></div></section>';
  }

  // confirmConnect asks first: connecting changes which account opencode uses
  // on that PC and edits its config file.
  function confirmConnect(v) {
    confirmDialog('This signs opencode on ' + v.name + ' in to GoProxy. If that opencode is signed in to an OpenCode account, GoProxy becomes the active one. The goproxy block in its config file is removed after a backup.', {
      title: 'Connect to GoProxy',
      confirmLabel: 'Connect'
    }).then(function (ok) {
      if (ok) startMachineJob(v, '/actions/connect', {}, 'Connect to GoProxy');
    });
  }

  // confirmUpdate asks before the step from OpenCode 1 to 2; a normal update
  // runs at once.
  function confirmUpdate(v) {
    var st = v.status || {};
    if (!st.opencodeTooOld) {
      startMachineJob(v, '/actions/update', {}, 'Update opencode');
      return;
    }
    confirmDialog('This replaces opencode ' + st.opencodeVersion + ' on ' + v.name + ' with OpenCode 2, a new major version. Close opencode on that PC first. The old program is kept as opencode-' + st.opencodeVersion + '.bak in ~/.opencode/bin; OpenCode 2 reads your existing settings and imports your session history the first time it starts.', {
      title: 'Update to OpenCode 2',
      confirmLabel: 'Update'
    }).then(function (ok) {
      if (ok) startMachineJob(v, '/actions/update', {}, 'Update to OpenCode 2');
    });
  }

  function confirmDisconnect(v) {
    confirmDialog('This signs opencode on ' + v.name + ' out of GoProxy. Its GoProxy sign-in stops working at once.', {
      title: 'Disconnect from GoProxy',
      confirmLabel: 'Disconnect',
      danger: true
    }).then(function (ok) {
      if (ok) startMachineJob(v, '/actions/disconnect', {}, 'Disconnect from GoProxy');
    });
  }

  // ---- DeepSeek Harness (dsh) ----
  // Server: core/internal/machines/dsh.go. GoProxy installs its own copy with
  // its own Node, connects it with a key of its own and runs its web UI as a
  // user service. Its login link carries a token that changes at every start.
  var DSH_PORT = 3080;

  function machDSHReason(v) {
    var st = v.status || {};
    if (machineNeedsKey(v)) return 'Confirm this PC first';
    if (!st.online) return 'The PC is offline';
    if (st.dshService !== 'active') return st.dshConnected ? 'The DSH web UI is not running: use Set up DSH' : 'DSH is not connected to GoProxy yet: use Connect to GoProxy';
    return '';
  }

  // machOpenDSHHTML is the "Open DSH" button, shown once dsh is installed.
  function machOpenDSHHTML(v, cls) {
    var st = v.status || {};
    if (!st.dshVersion) return '';
    var why = machDSHReason(v);
    return '<button class="' + cls + ' btn-dsh" data-dsh-open="' + escapeHtml(v.id) + '"' +
      (why ? ' disabled title="' + escapeHtml(why) + '"' : ' title="Open DeepSeek Harness on this PC, signed in"') + '>Open DSH</button>';
  }

  // openDSH opens the PC's DSH web UI through GoProxy (/pc/{id}/dsh/, over
  // GoProxy's SSH connection), signed in: GoProxy gives a one-time link (the
  // admin password again after 10 minutes) and signs in to DSH itself, so the
  // browser never sees DSH's token. Server: core/internal/admin/dshproxy.go.
  function openDSH(v) {
    var st = v.status || {};
    if (st.dshVersion && !st.dshConnected) {
      confirmDialog('DSH on ' + v.name + ' is not connected to GoProxy: it has no GoProxy models, no GoProxy key and no GoProxy quota. Connect it now? This takes a few seconds; then press Open DSH again.', {
        title: 'Connect DSH to GoProxy',
        confirmLabel: 'Connect to GoProxy'
      }).then(function (ok) {
        if (ok) startDSHSetupJob(v, ($('#mach-dsh-port', viewEl) && dshParams(v)) || {});
      });
      return;
    }
    machineRecheck(v, '/dsh/open', 'Open DSH on ' + v.name, function (res) {
      if (!res || !res.url) return;
      var w = window.open(res.url, '_blank');
      if (!w) {
        toast('Your browser blocked the new tab. Allow pop-ups for GoProxy, then click Open DSH again.', 'error');
        return;
      }
      try { w.opener = null; } catch (e) { /* closed already */ }
    });
  }

  // copyDSHLink copies the login link, for a browser on another device: one
  // typed or pasted into the address bar signs in at once.
  function copyDSHLink(v) {
    machineRecheck(v, '/dsh/login', 'Copy the DSH login link', function (res) {
      if (!res || !res.url) return;
      copyText(res.url).then(function () {
        toast('Login link copied. Paste it into the address bar of a browser on your network; it works until the DSH web UI restarts.', 'success');
      }).catch(function () { toast('Copy failed', 'error'); });
    });
  }

  function machDSHLine(v) {
    var st = v.status || {};
    if (!st.online) return st.checked ? 'The PC is offline, so its DSH state is unknown.' : 'Not checked yet.';
    if (!st.dshVersion) return 'Not installed';
    var parts = ['Installed ' + st.dshVersion + (st.dshNode ? ' (Node ' + st.dshNode + ')' : '')];
    parts.push(st.dshConnected ? 'connected to GoProxy, ' + (st.dshLastUsed ? 'last used ' + agoText(st.dshLastUsed) : 'not used yet') : 'not connected to GoProxy');
    if (st.dshService === 'active') parts.push('web UI running on ' + (st.dshListen || 'port ' + (v.dshPort || DSH_PORT)));
    else if (st.dshService === 'failed') parts.push('the web UI failed to start');
    else if (st.dshService) parts.push('web UI stopped');
    else parts.push('no web UI yet');
    return parts.join(' \u00b7 ');
  }

  function machDSHSectionHTML(v) {
    var st = v.status || {};
    var installed = !!st.dshVersion;
    var up = !!st.online && !machineNeedsKey(v) && !machineBusy(v);
    var why = machineNeedsKey(v) ? 'Confirm this PC first' : (machineBusy(v) ? 'Wait for the running job' : '');
    function btn(id, label, on, variant) {
      return '<button class="btn ' + (variant || 'btn-secondary') + ' btn-sm" id="' + id + '"' +
        (on ? '' : ' disabled' + (why ? ' title="' + escapeHtml(why) + '"' : '')) + '>' + escapeHtml(label) + '</button>';
    }
    var ready = installed && st.dshConnected && st.dshService === 'active';
    var dis = up ? '' : ' disabled';
    // Installed but not connected (for example after Disconnect, or a
    // Restart without setup): the main button says what it does.
    var needsConnect = installed && !st.dshConnected && !!st.online;
    var mainLabel = needsConnect ? 'Connect to GoProxy' : 'Set up DSH';
    var warn = needsConnect ? '<div class="machine-alert"><strong>DSH is not connected to GoProxy.</strong>' +
      '<div>It has no GoProxy models, key or quota. Connect to GoProxy gives it all three and restarts its web UI.</div></div>' : '';
    // DSH's own web settings replace GoProxy's provider: DSH then cannot use
    // GoProxy at all, though GoProxy's part is in place.
    if (installed && st.dshOverridden) {
      warn += '<div class="machine-alert"><strong>DSH\'s own web settings replace GoProxy\'s provider.</strong>' +
        '<div>~/.dsh/profiles/web/cordis.patch.yml on ' + escapeHtml(v.name) + ' defines a provider named goproxy, so DSH cannot use GoProxy. ' +
        'Rename or remove that provider there (GoProxy does not change that file), then use Restart web UI.</div></div>';
    }
    if (st.dshStopsAtLogout) {
      warn += '<div class="machine-alert machine-alert-info"><strong>The DSH web UI stops when ' + escapeHtml(v.user) + ' logs out of this PC.</strong>' +
        '<div>Keep it running lets the services of this user run without a login (systemd lingering).</div>' +
        '<div class="machine-alert-actions">' + btn('mach-dsh-linger', 'Keep it running', up) + '</div></div>';
    }
    var prev = st.dshPrevious || '';
    var wentBack = !!v.dshSkipVersion && v.dshSkipVersion === prev;
    var newer = v.dshUpdate && v.dshUpdate === v.dshSkipVersion ?
      ' <span class="badge badge-blueGrey">' + escapeHtml(v.dshUpdate) + ' available, you went back from it</span>' : newVersionHTML(v.dshUpdate);
    return '<section class="card machine-section" id="mach-dsh"><div class="card-header"><h3>DeepSeek Harness (DSH) ' +
      '<span class="badge badge-amber" title="DeepSeek says its settings may change between versions">preview</span></h3></div>' +
      '<p class="machine-state">' + escapeHtml(machDSHLine(v)) + newer + '</p>' + warn +
      '<p class="setting-note">Set up DSH installs DeepSeek Harness with its own Node in your user folder on the PC (about 1.1 GB; no sudo, other programs stay as they are), connects it to GoProxy with its own key, makes a GoProxy model its default (the Models list above applies to it too), adds GoProxy\'s quota to DSH\'s composer bar and runs its web UI, also after a reboot.</p>' +
      '<label class="sess-switch machine-switch"><span class="switch"><input type="checkbox" id="mach-dsh-lan"' +
      (v.dshLocalOnly === false ? ' checked' : '') + dis + ' aria-label="Web UI reachable from the local network"><span class="track"></span></span>' +
      '<span>Web UI reachable from the local network (not recommended)</span></label>' +
      '<div class="machine-alert" id="mach-dsh-lan-warn"' + (v.dshLocalOnly === false ? '' : ' hidden') + '>' +
      '<strong>LAN access is plain HTTP.</strong> Anyone on your network who has the login link can run commands as that user on ' + escapeHtml(v.name) + '. ' +
      'With this off, Open DSH still works (GoProxy reaches the web UI over SSH), but the phone app cannot open DSH directly.</div>' +
      machineField('mach-dsh-port', 'Web UI port', 'number', String(v.dshPort || DSH_PORT), '') +
      dshMCPHTML(v) +
      '<div class="machine-dlg-err" id="mach-dsh-err" hidden></div>' +
      '<div class="machine-btns">' + btn('mach-dsh-setup', mainLabel, up, ready ? '' : 'btn-primary') +
      machOpenDSHHTML(v, 'btn btn-sm') + '</div>' +
      '<details class="machine-more"' + (mach.dshMoreOpen ? ' open' : '') + '><summary>Single steps</summary><div class="machine-btns">' +
      btn('mach-dsh-copy', 'Copy login link', !!st.online && !machineNeedsKey(v) && st.dshService === 'active') +
      btn('mach-dsh-restart', 'Restart web UI', up && installed) +
      btn('mach-dsh-update', 'Update DSH', up && installed) +
      (prev ? btn('mach-dsh-rollback', (wentBack ? 'Use ' + prev + ' again' : 'Go back to ' + prev), up) : '') +
      btn('mach-dsh-disconnect', 'Disconnect', up && installed && (st.dshConnected || !!st.dshService)) +
      '</div></details>' +
      '<p class="setting-note">Open DSH shows its web UI through GoProxy, signed in, so it also works with the web UI on that PC only.' +
      (v.dshGatewayPort ? ' This PC uses GoProxy\'s port ' + escapeHtml(String(v.dshGatewayPort)) + ' for it.' : '') + ' Copy login link is for a browser on your network without GoProxy: anyone with that link can run commands on ' + escapeHtml(v.name) + ', and it changes each time the web UI starts.</p></section>';
  }

  // dshMCPHTML is the "AI access to Remote PCs" list of the DSH section: the
  // PCs DSH on this PC may use through GoProxy's MCP server, with its own key.
  function dshMCPHTML(v) {
    var on = v.dshMCPMachines || [];
    var all = !!v.dshMCPAllMachines;
    var pcs = (mach.list || []).filter(function (x) { return x.confirmed; });
    if (!pcs.length) return '';
    return '<div class="field mcp-all-scope"><div class="field-label">AI access to Remote PCs (MCP)</div>' +
      mcpAllHTML('dsh-mcp-all', 'machine-check', all) + mcpListOpen(all) +
      pcs.map(function (x) {
        return '<label class="machine-check"><input type="checkbox" class="dsh-mcp-pc" value="' + escapeHtml(x.id) + '"' +
          (on.indexOf(x.id) >= 0 ? ' checked' : '') + '> <span>' + escapeHtml(x.name) + '</span></label>';
      }).join('') + '</div>' +
      '<p class="setting-note">DSH on ' + escapeHtml(v.name) + ' can list the chosen PCs, run commands on them and get short SSH logins, ' +
      'with its own key; it shows in DSH under its MCP servers as goproxy-pcs. All PCs also covers PCs you add later, once their host key is confirmed. ' +
      'Needs Settings → AI access to Remote PCs on. Untick everything and set up again to take the access away.</p></div>';
  }

  // startDSHSetupJob starts Set up DSH; with mcpMachines it makes an MCP key,
  // so the admin password may be asked for again (as Setup OpenCode).
  function startDSHSetupJob(v, body) {
    if (machineBusy(v)) { toast('Another action is running on this PC.', 'error'); return; }
    var go = function (b) {
      return api.post(machinePath(v.id, '/actions/dsh-setup'), b, { quiet: true }).then(function (res) {
        followNewJob(v, res, 'Set up DSH');
      });
    };
    askWhenBusy(v, 'dsh-setup', false).then(function (ok) { return ok && go(body); }).catch(function (e) {
      if (e && e.status === 401 && e.data && e.data.error === 'password required') {
        machineAskAdminPassword(v, 'Set up DSH', function (pw) {
          return go(Object.assign({}, body, { adminPassword: pw }));
        });
        return;
      }
      jobStartError(e, 'Could not start this action.');
    });
  }

  document.addEventListener('change', function (e) {
    if (!e.target || e.target.id !== 'mach-dsh-lan') return;
    var warn = $('#mach-dsh-lan-warn', viewEl);
    if (warn) warn.hidden = !e.target.checked;
  });

  // dshParams reads the web UI switch and port of the DSH section.
  function dshParams(v) {
    var portEl = $('#mach-dsh-port', viewEl);
    var port = parseInt(portEl ? portEl.value : '', 10);
    if (!(port >= 1 && port <= 65535)) {
      errShow('mach-dsh-err', viewEl, 'The port must be a number from 1 to 65535.');
      return null;
    }
    var lan = $('#mach-dsh-lan', viewEl);
    return { port: port, localOnly: !!(lan && !lan.checked) };
  }

  function confirmDSHRollback(v) {
    var st = v.status || {}, prev = st.dshPrevious;
    var again = v.dshSkipVersion === prev;
    confirmDialog('DSH on ' + v.name + ' changes from ' + st.dshVersion + ' to ' + prev + ' and its web UI restarts. ' +
      (again ? '' : 'Update everything then leaves ' + st.dshVersion + ' out. ') + 'Sessions and settings stay.', {
      title: again ? 'Use DSH ' + prev + ' again' : 'Go back to DSH ' + prev,
      confirmLabel: again ? 'Use ' + prev : 'Go back'
    }).then(function (ok) {
      if (ok) startMachineJob(v, '/actions/dsh-rollback', {}, jobName('dsh-rollback'));
    });
  }

  function confirmDSHDisconnect(v) {
    confirmDialog('This stops the DSH web UI on ' + v.name + ', removes GoProxy from its models and its GoProxy key, and the old key stops working at once. DeepSeek Harness, its sessions and your own settings stay.', {
      title: 'Disconnect DSH',
      confirmLabel: 'Disconnect',
      danger: true
    }).then(function (ok) {
      if (ok) startMachineJob(v, '/actions/dsh-disconnect', {}, 'Disconnect DSH');
    });
  }

  // ---- Models ----

  // attachMachModels puts the Models section back after a repaint. It is its
  // own node, so a live update never throws away unsaved choices or the
  // search text.
  function attachMachModels(v, focused) {
    var slot = $('#mach-models-slot', viewEl);
    if (!slot) return;
    var mm = mach.models;
    if (!mm || mm.machineId !== v.id) {
      mm = mach.models = { machineId: v.id, v: v, node: document.createElement('section'), rows: null, on: {}, def: '', q: '', dirty: false };
      mm.node.className = 'card machine-section';
      mm.node.id = 'mach-models';
      mm.node.innerHTML = '<div class="card-header"><h3>Models</h3></div><p class="machine-state">Loading…</p>';
      loadMachModels(mm);
    }
    mm.v = v;
    slot.appendChild(mm.node);
    if (focused && mm.node.contains(focused)) focused.focus({ preventScroll: true });
    updateMachModelsBar(mm);
  }

  function loadMachModels(mm) {
    return api.get(machinePath(mm.machineId, '/models'), { quiet: true }).then(function (res) {
      mm.rows = (res.models || []).slice();
      mm.set = !!res.set;
      mm.suggested = res.suggested || '';
      mm.on = {};
      mm.rows.forEach(function (r) { if (r.on) mm.on[r.id] = true; });
      mm.def = res['default'] || (mm.rows.some(function (r) { return r.id === res.suggested; }) ? res.suggested : '');
      mm.dirty = false;
      // What is on comes first; the order then stays put while choosing.
      mm.rows.sort(function (a, b) { return (b.on ? 1 : 0) - (a.on ? 1 : 0) || a.name.localeCompare(b.name); });
      paintMachModels(mm);
    }).catch(function (e) {
      mm.node.innerHTML = '<div class="card-header"><h3>Models</h3></div><p class="machine-state">' + escapeHtml(machineErrText(e, 'Could not load the models.')) + '</p>';
      discloseSections(mm.node, 'pc', {});
    });
  }

  function paintMachModels(mm) {
    mm.node.innerHTML = '<div class="card-header"><h3>Models</h3></div>' +
      '<p class="setting-note">Only these models show up in opencode on this PC. Each is listed once: GoProxy picks the provider and changes it when one runs out. The default is the model opencode starts with. Saving restarts opencode on this PC, so the change is live right away. If opencode is working, GoProxy asks first.</p>' +
      '<input class="field-input" id="mm-q" type="search" placeholder="Search models" aria-label="Search models" value="' + escapeHtml(mm.q) + '">' +
      '<div class="mm-list" id="mm-list"></div>' +
      '<div class="machine-dlg-err" id="mm-err" hidden></div>' +
      '<div class="machine-btns"><button class="btn btn-primary btn-sm" id="mm-save">Save</button>' +
      '<button class="btn btn-secondary btn-sm" id="mm-none">Turn all off</button><span class="mm-count" id="mm-count"></span></div>' +
      '<div class="mm-result" id="mm-result" role="status" hidden></div>';
    $('#mm-q', mm.node).addEventListener('input', function () { mm.q = this.value; paintMachModelRows(mm); });
    $('#mm-save', mm.node).addEventListener('click', function () { saveMachModels(mm); });
    $('#mm-none', mm.node).addEventListener('click', function () {
      mm.on = {};
      if (mm.def) mm.on[mm.def] = true; // the default always stays on
      mm.dirty = true;
      paintMachModelRows(mm);
    });
    var list = $('#mm-list', mm.node);
    list.addEventListener('change', function (e) {
      var t = e.target, id = t.getAttribute('data-id');
      errShow('mm-err', mm.node, '');
      if (t.type === 'radio') {
        mm.def = id;
        mm.on[id] = true;
      } else if (t.checked) {
        mm.on[id] = true;
      } else if (id === mm.def) {
        errShow('mm-err', mm.node, 'This is the default model. Choose another default first, then turn it off.');
      } else {
        delete mm.on[id];
      }
      mm.dirty = true;
      paintMachModelRows(mm);
      // The rows were redrawn: keep the keyboard where it was.
      var again = [].filter.call(list.querySelectorAll('input[type=' + t.type + ']'), function (x) { return x.getAttribute('data-id') === id; })[0];
      if (again) again.focus();
    });
    paintMachModelRows(mm);
    discloseSections(mm.node, 'pc', {});
  }

  function paintMachModelRows(mm) {
    var list = $('#mm-list', mm.node);
    if (!list) return;
    var top = list.scrollTop;
    var q = mm.q.trim().toLowerCase();
    var rows = mm.rows.filter(function (r) { return !q || (r.name + ' ' + r.id).toLowerCase().indexOf(q) >= 0; });
    list.innerHTML = rows.map(function (r) {
      var id = escapeHtml(r.id);
      var sub = [r.id !== r.name ? r.id : '', (r.providers || []).join(', '), (r.efforts || []).length ? 'thinking: ' + r.efforts.join(', ') : '']
        .filter(Boolean).join(' · ');
      return '<div class="mm-row' + (mm.on[r.id] ? ' mm-on' : '') + '">' +
        '<label class="mm-main"><input type="checkbox" data-id="' + id + '"' + (mm.on[r.id] ? ' checked' : '') + '>' +
        '<span><span class="mm-name">' + escapeHtml(r.name) + '</span><span class="mm-sub">' + escapeHtml(sub) + '</span></span></label>' +
        '<label class="mm-def"><input type="radio" name="mm-def" data-id="' + id + '"' + (mm.def === r.id ? ' checked' : '') + '> Default</label></div>';
    }).join('') || '<p class="setting-note">No model matches.</p>';
    list.scrollTop = top;
    updateMachModelsBar(mm);
  }

  function updateMachModelsBar(mm) {
    var save = $('#mm-save', mm.node), count = $('#mm-count', mm.node);
    if (!save || !mm.rows) return;
    var v = mm.v, n = Object.keys(mm.on).length;
    var up = !!(v.status || {}).online && !machineNeedsKey(v) && !machineBusy(v);
    save.disabled = !mm.def || !up; // saving again applies and checks again
    var box = $('#mm-result', mm.node), j = mach.job;
    var running = !!(j && !j.done && j.label === MODELS_JOB && j.machineId === v.id);
    var res = mm.dirty ? null : mm.result;
    box.hidden = !running && !res;
    box.className = 'mm-result' + (running || !res ? '' : res.ok ? ' mm-ok' : ' mm-bad');
    box.innerHTML = running ? '<span class="machine-spin" aria-hidden="true"></span> ' + escapeHtml(j.lines[j.lines.length - 1] || 'Saving') + '…' :
      res ? escapeHtml(res.text) : '';
    count.textContent = n + ' of ' + mm.rows.length + ' on' + (mm.dirty ? (!mm.def ? ' · choose a default' : up ? ' · not saved yet' : ' · not saved yet; the PC must be online and free') : '');
  }

  function saveMachModels(mm) {
    var ids = mm.rows.filter(function (r) { return mm.on[r.id]; }).map(function (r) { return r.id; });
    askWhenBusy(mm.v, 'models', true).then(function (wait) {
      if (!wait) return;
      return api.put(machinePath(mm.machineId, '/models'), Object.assign({ models: ids, 'default': mm.def }, wait)).then(function (res) {
        mm.dirty = false;
        mm.set = true;
        mm.result = wait.whenIdle ? { ok: true, text: SAVED_FOR_LATER } : null;
        if (wait.whenIdle) jobWaits(mm.v, MODELS_JOB);
        else followNewJob(mm.v, res, MODELS_JOB);
      });
    }).catch(function (e) { errShow('mm-err', mm.node, machineErrText(e, 'Could not save the models.')); });
  }

  // ---- Wait for the first answer ----

  // The wait opencode gives the first answer, per PC: the same choices as the
  // Settings card, with "Same as Settings" first. It is its own node, so a
  // live repaint keeps a value the owner picked but has not saved.
  var WAIT_DEFAULT_SEC = 600;
  var WAIT_CHOICES_SEC = [300, 600, 900, 1200, 1800];

  // waitLabel says a wait in words: "10 minutes", "1 minute", "90 seconds".
  function waitLabel(sec) {
    if (sec % 60 === 0) return (sec / 60) + (sec === 60 ? ' minute' : ' minutes');
    return sec + ' seconds';
  }

  // waitOptionsHTML lists the choices; a stored value that is not one of them
  // is listed too. withSame adds "Same as Settings" first, as value 0.
  function waitOptionsHTML(current, withSame, general) {
    var secs = WAIT_CHOICES_SEC.slice();
    if (current && secs.indexOf(current) < 0) secs.push(current);
    secs.sort(function (a, b) { return a - b; });
    var out = [];
    if (withSame) out.push('<option value="0"' + (!current ? ' selected' : '') + '>Same as Settings (' + waitLabel(general) + ')</option>');
    secs.forEach(function (sec) {
      var label = waitLabel(sec) + (sec === WAIT_DEFAULT_SEC && !withSame ? ' (default)' : '');
      out.push('<option value="' + sec + '"' + (current === sec ? ' selected' : '') + '>' + escapeHtml(label) + '</option>');
    });
    return out.join('');
  }

  function waitBlockHTML(mw) {
    return '<div class="mach-wait" id="mach-wait">' +
      '<div class="setting-label">Wait for the first answer<span class="setting-sub">How long opencode on this PC waits for a reply to start. opencode reads it when it starts.</span></div>' +
      '<div class="machine-dlg-err" id="mw-err" hidden></div>' +
      '<select class="field-select wait-select" id="mw-sel" aria-label="Wait for the first answer">' +
      waitOptionsHTML(mw.picked, true, mw.general) + '</select>' +
      '<div class="machine-btns"><button class="btn btn-primary btn-sm" id="mw-save" disabled>Save</button>' +
      '<span class="mw-note">Saving restarts opencode on this PC; a prompt that is running there stops.</span></div>' +
      '<div class="mm-result" id="mw-result" role="status" hidden></div></div>';
  }

  // attachWaitNode puts the wait control into the opencode section after a
  // repaint, and fills in the stored value unless the owner has changed it.
  function attachMachWait(v, focused) {
    var slot = $('#mach-wait-slot', viewEl);
    if (!slot) return;
    var general = waitGeneralSec();
    var mw = mach.wait;
    if (!mw || mw.machineId !== v.id) {
      mw = mach.wait = { machineId: v.id, v: v, general: general, stored: 0, picked: 0, dirty: false, result: null, node: document.createElement('div') };
      mw.node.className = 'mach-wait-node';
      mw.node.innerHTML = waitBlockHTML(mw);
      wireWaitNode(mw);
    }
    mw.v = v;
    mw.general = general;
    mw.stored = v.headerTimeoutSec || 0;
    if (!mw.dirty) mw.picked = mw.stored;
    mw.dirty = mw.picked !== mw.stored;
    // The node stays (its focus too); only its choices are redrawn when they change.
    var sel = $('#mw-sel', mw.node), key = mw.general + '|' + mw.picked;
    if (mw.optKey !== key) { sel.innerHTML = waitOptionsHTML(mw.picked, true, mw.general); mw.optKey = key; }
    sel.value = String(mw.picked);
    slot.appendChild(mw.node);
    if (focused && mw.node.contains(focused)) focused.focus({ preventScroll: true });
    updateWaitBar(mw);
  }

  // waitGeneralSec is the general wait from Settings (the default when unset).
  function waitGeneralSec() {
    return (state.opencode && state.opencode.headerTimeoutSec) || WAIT_DEFAULT_SEC;
  }

  function wireWaitNode(mw) {
    var sel = $('#mw-sel', mw.node);
    sel.addEventListener('change', function () {
      mw.picked = parseInt(this.value, 10);
      mw.dirty = mw.picked !== mw.stored;
      errShow('mw-err', mw.node, '');
      updateWaitBar(mw);
    });
    $('#mw-save', mw.node).addEventListener('click', function () { saveMachWait(mw); });
  }

  function updateWaitBar(mw) {
    var node = mw.node;
    var save = $('#mw-save', node), box = $('#mw-result', node);
    if (!save || !box) return;
    var j = mach.job;
    var running = !!(j && !j.done && j.label === WAIT_JOB && j.machineId === mw.machineId);
    save.disabled = !mw.dirty || machineBusy(mw.v);
    var res = mw.dirty ? null : mw.result;
    box.hidden = !running && !res;
    box.className = 'mm-result' + (running || !res ? '' : res.ok ? ' mm-ok' : ' mm-bad');
    box.innerHTML = running ? '<span class="machine-spin" aria-hidden="true"></span> ' + escapeHtml(j.lines[j.lines.length - 1] || 'Saving') + '…' :
      res ? escapeHtml(res.text) : '';
  }

  function saveMachWait(mw) {
    askWhenBusy(mw.v, 'headertimeout', true).then(function (wait) {
      if (!wait) return;
      return api.put(machinePath(mw.machineId, '/header-timeout'), Object.assign({ headerTimeoutSec: mw.picked }, wait)).then(function (res) {
        mw.stored = mw.picked;
        mw.dirty = false;
        mw.result = wait.whenIdle ? { ok: true, text: SAVED_FOR_LATER } : null;
        if (wait.whenIdle) jobWaits(mw.v, WAIT_JOB);
        else followNewJob(mw.v, res, WAIT_JOB);
      });
    }).catch(function (e) { errShow('mw-err', mw.node, machineErrText(e, 'Could not save the wait.')); });
  }

  // ---- Web UI ----

  // machWebState is the web UI line: Off, On at the URL, or configured but not
  // reachable from GoProxy.
  function machWebState(v) {
    var st = v.status || {};
    var port = st.webUIPort || MACHINE_WEBUI_PORT;
    if (st.webUIHost !== '0.0.0.0') return 'Off';
    if (st.webUIOn) return 'On at http://' + machineHostPart(v) + ':' + port;
    return 'Configured but not reachable';
  }

  function machWebSectionHTML(v) {
    var st = v.status || {};
    var lan = st.webUIHost === '0.0.0.0';
    var port = st.webUIPort || MACHINE_WEBUI_PORT;
    var up = !!st.online && !machineNeedsKey(v) && !machineBusy(v);
    var dis = up && !(v.status || {}).opencodeTooOld ? '' : ' disabled'; // OpenCode 1 has no such web UI service
    return '<section class="card machine-section" id="mach-web"><div class="card-header"><h3>Web UI</h3></div>' +
      '<p class="machine-state">' + escapeHtml(machWebState(v)) + '</p>' +
      '<label class="sess-switch machine-switch"><span class="switch"><input type="checkbox" id="mach-web-lan"' +
      (lan ? ' checked' : '') + dis + ' aria-label="Reachable from the local network"><span class="track"></span></span>' +
      '<span>Reachable from the local network</span></label>' +
      machineField('mach-web-port', 'Port', 'number', String(port), '') +
      '<div class="machine-dlg-err" id="mach-web-err" hidden></div>' +
      '<div class="machine-btns">' +
      '<button class="btn btn-primary btn-sm" id="mach-web-apply"' + dis + '>Apply</button>' +
      '<button class="btn btn-secondary btn-sm" id="mach-web-show">Show password</button>' +
      '<button class="btn btn-secondary btn-sm" id="mach-web-new"' + dis + '>New password</button></div>' +
      '<div id="mach-pw-box">' + machRevealedHTML(v) + '</div>' +
      '<p class="setting-note">Anyone with this password can run commands on ' + escapeHtml(v.name) + '.</p></section>';
  }

  function machRevealedHTML(v) {
    if (!mach.revealed || mach.revealed.machineId !== v.id) return '';
    return '<div class="machine-pw"><span class="machine-label">Password</span>' +
      '<code class="machine-pw-text">' + escapeHtml(mach.revealed.password) + '</code>' +
      '<button class="btn btn-ghost btn-sm" id="mach-pw-hide">Hide</button></div>';
  }

  function paintRevealed() {
    var v = mach.page && mach.page.machine;
    var box = $('#mach-pw-box', viewEl);
    if (!v || !box) return;
    box.innerHTML = machRevealedHTML(v);
    var hide = $('#mach-pw-hide', box);
    if (hide) hide.addEventListener('click', function () { mach.revealed = null; paintRevealed(); });
  }

  // applyWebUI starts the web UI job from the form's values and keeps the
  // password.
  function applyWebUI(v) {
    var port = parseInt($('#mach-web-port', viewEl).value, 10);
    if (!(port >= 1 && port <= 65535)) {
      errShow('mach-web-err', viewEl, 'Port must be between 1 and 65535.');
      return;
    }
    errShow('mach-web-err', viewEl, '');
    var lan = !!$('#mach-web-lan', viewEl).checked;
    startMachineJob(v, '/webui', { lan: lan, port: port }, 'Apply web UI settings');
  }

  var WEBUI_PW_MIN = 8;

  // webPasswordFields is the password input of the setup and password dialogs.
  function webPasswordFields(keep) {
    return machineField('wp-pw', 'Web UI password', 'password', '', keep ? 'Leave empty to keep the current one' : 'At least ' + WEBUI_PW_MIN + ' characters') +
      '<label class="wp-show"><input type="checkbox" id="wp-show"> Show it while typing</label>' +
      '<p class="setting-note">In the web UI you sign in as <strong>opencode</strong> with this password. Anyone who has it can run commands on that PC.</p>';
  }

  // readWebPassword checks the typed password the way GoProxy does and
  // returns null (with a message shown) when it cannot be used.
  function readWebPassword(wrap, keep) {
    var pw = $('#wp-pw', wrap).value;
    if (!pw && keep) return '';
    if (pw.length < WEBUI_PW_MIN || pw.length > 128) {
      errShow('wp-err', wrap, 'Use 8 to 128 characters.');
      return null;
    }
    if (!/^[ -~]+$/.test(pw)) {
      errShow('wp-err', wrap, 'Use plain letters, digits, spaces and common symbols only.');
      return null;
    }
    return pw;
  }

  function webPasswordDialog(title, introHTML, keep, okLabel, extraHTML, onOK) {
    var wrap = document.createElement('div');
    var dlg = openModal(title, wrap, {});
    wrap.innerHTML = '<form id="wp-form" autocomplete="off">' + introHTML + webPasswordFields(keep) + (extraHTML || '') +
      '<div class="machine-dlg-err" id="wp-err" hidden></div>' +
      '<div class="modal-footer"><button type="button" class="btn" id="wp-cancel">Cancel</button>' +
      '<button type="submit" class="btn btn-primary" id="wp-ok">' + escapeHtml(okLabel) + '</button></div></form>';
    $('#wp-cancel', wrap).addEventListener('click', dlg.close);
    $('#wp-show', wrap).addEventListener('change', function () { $('#wp-pw', wrap).type = this.checked ? 'text' : 'password'; });
    $('#wp-form', wrap).addEventListener('submit', function (e) {
      e.preventDefault();
      var pw = readWebPassword(wrap, keep);
      if (pw === null || onOK(pw, wrap) === false) return;
      $('#wp-pw', wrap).value = '';
      dlg.close();
    });
    $('#wp-pw', wrap).focus();
  }

  // setupOpencode is the one-button path: it says what will happen on this PC,
  // asks for the web UI password, and starts the whole job.
  function setupOpencode(v) {
    var st = v.status || {};
    var keep = !!v.webUIPort || !!v.webUILAN; // GoProxy already set a password on this PC
    var first = !st.opencodePath ? 'Install OpenCode 2' :
      st.opencodeTooOld ? 'Update opencode ' + st.opencodeVersion + ' to OpenCode 2. Close opencode on that PC first; the old program is kept' :
        'opencode ' + (st.opencodeVersion || '') + ' is already installed';
    var intro = '<ol class="setup-steps"><li>' + escapeHtml(first) + '</li>' +
      '<li>' + (st.connected ? 'Already connected to GoProxy' : 'Connect it to GoProxy; it becomes the active account of that opencode') + '</li>' +
      '<li>Set its default model</li>' +
      '<li>Turn on its web UI on your network and check that it opens</li></ol>';
    // AI access to Remote PCs: the PCs opencode on this PC may use (MCP).
    var mcpOn = v.mcpMachines || [];
    var mcpAll = !!v.mcpAllMachines;
    var mcpPCs = (mach.list || []).filter(function (x) { return x.confirmed; });
    var mcpHTML = mcpPCs.length ? '<div class="field mcp-all-scope" id="wp-mcp"><div class="field-label">AI access to Remote PCs (MCP)</div>' +
      mcpAllHTML('wp-mcp-all', 'machine-check', mcpAll) + mcpListOpen(mcpAll) +
      mcpPCs.map(function (x) {
        return '<label class="machine-check"><input type="checkbox" class="wp-mcp-pc" value="' + escapeHtml(x.id) + '"' +
          (mcpOn.indexOf(x.id) >= 0 ? ' checked' : '') + '> <span>' + escapeHtml(x.name) + '</span></label>';
      }).join('') + '</div>' +
      '<p class="setting-note">opencode on ' + escapeHtml(v.name) + ' can list the chosen PCs, run commands on them and get short SSH logins, ' +
      'with its own key. All PCs also covers PCs you add later, once their host key is confirmed. ' +
      'Needs Settings → AI access to Remote PCs on. Untick everything to take the access away.</p></div>' : '';
    var extra = '<div class="field"><label class="field-label" for="wp-model">Default model</label><div class="select-wrap"><select class="field-select" id="wp-model" disabled><option>Loading…</option></select></div>' +
      '<p class="setting-note" id="wp-model-note"></p></div>' +
      machineField('wp-port', 'Web UI port', 'number', String(v.webUIPort || st.webUIPort || MACHINE_WEBUI_PORT), '') + mcpHTML;
    webPasswordDialog('Setup OpenCode on ' + v.name, intro, keep, 'Set up', extra, function (pw, wrap) {
      var n = parseInt($('#wp-port', wrap).value, 10);
      if (!(n >= 1 && n <= 65535)) { errShow('wp-err', wrap, 'Port must be between 1 and 65535.'); return false; }
      var sel = $('#wp-model', wrap);
      var body = { password: pw, port: n, defaultModel: sel.disabled ? '' : sel.value };
      if (mcpAllOn(wrap, 'wp-mcp-all')) {
        body.mcpAllMachines = true;
      } else {
        var ticked = Array.prototype.map.call(wrap.querySelectorAll('.wp-mcp-pc:checked'), function (c) { return c.value; });
        // A list only when there is something to give or to take away.
        if (ticked.length || mcpOn.length || mcpAll) body.mcpMachines = ticked;
      }
      startSetupJob(v, body);
    });
    api.get(machinePath(v.id, '/models'), { quiet: true }).then(function (res) {
      var sel = $('#wp-model');
      if (!sel) return;
      var rows = (res.models || []).slice().sort(function (a, b) { return a.name.localeCompare(b.name); });
      var has = function (id) { return rows.some(function (r) { return r.id === id; }); };
      var pick = has(res['default']) ? res['default'] : (has(res.suggested) ? res.suggested : (rows[0] || {}).id);
      sel.innerHTML = rows.map(function (r) {
        return '<option value="' + escapeHtml(r.id) + '"' + (r.id === pick ? ' selected' : '') + '>' + escapeHtml(r.name) + '</option>';
      }).join('');
      sel.disabled = !rows.length;
      $('#wp-model-note').textContent = res.set ? 'The models you chose for this PC stay on.' :
        'Only this model is on at first. Turn on more in the Models section of this page.';
    }).catch(function () {});
  }

  function confirmNewPassword(v) {
    var port = parseInt($('#mach-web-port', viewEl).value, 10) || MACHINE_WEBUI_PORT;
    var lan = !!$('#mach-web-lan', viewEl).checked;
    webPasswordDialog('New web UI password', '<p>The web UI restarts and the old password stops working.</p>', false, 'Set new password', '', function (pw) {
      startMachineJob(v, '/webui', { lan: lan, port: port, password: pw }, 'New web UI password');
    });
  }

  // machineRecheck posts to path. When the server wants the admin password
  // (a web login older than 10 minutes), the same dialog as the terminal asks
  // for it, then the call is repeated with it.
  function machineRecheck(v, path, title, onOK) {
    return api.post(machinePath(v.id, path), {}, { quiet: true }).then(onOK, function (e) {
      if (e && e.status === 401 && e.data && e.data.error === 'password required') {
        machineAskAdminPassword(v, title, function (pw) {
          return api.post(machinePath(v.id, path), { password: pw }, { quiet: true }).then(onOK);
        });
        return;
      }
      toast(termErrText(e, 'Could not do that.'), 'error');
    });
  }

  function machineAskAdminPassword(v, title, submit) {
    var body = document.createElement('div');
    body.innerHTML = '<p class="term-pw-hint">Enter the admin password to continue on ' + escapeHtml(v.name) +
      '. It is asked again after 10 minutes.</p>' +
      machineField('mach-pw-in', 'Admin password', 'password', '', '') +
      '<div class="machine-dlg-err" id="mach-pw-err" hidden></div>';
    var dlg = openModal(title, body, {
      actions: [
        { label: 'Cancel' },
        {
          label: 'Continue',
          variant: 'btn-primary',
          onClick: function () {
            var pw = $('#mach-pw-in', body).value;
            if (!pw) { errShow('mach-pw-err', body, 'Enter the admin password.'); return false; }
            submit(pw).then(function () {
              dlg.close();
            }).catch(function (e) {
              errShow('mach-pw-err', body, termErrText(e, 'Could not check the password.'));
            });
            return false;
          }
        }
      ]
    });
    var pwIn = $('#mach-pw-in', body);
    pwIn.addEventListener('keydown', function (e) {
      if (e.key !== 'Enter') return;
      e.preventDefault();
      dlg.overlay.querySelector('.modal-footer .btn-primary').click();
    });
    pwIn.focus();
  }

  // ---- Usage ----

  // loadMachineUsage reads the PC's GoProxy user: today's requests and tokens,
  // and the last 7 days' cost. It uses the existing per-user statistics.
  function loadMachineUsage(v) {
    var id = v.id;
    var u = machineUserFor(v);
    if (!u) { mach.usage = { machineId: id, user: null }; return; }
    mach.usage = { machineId: id, user: u, loading: true };
    var now = new Date();
    var midnight = new Date(now.getFullYear(), now.getMonth(), now.getDate());
    var todayHours = Math.max(1, Math.ceil((now - midnight) / 3600000));
    Promise.all([
      api.get('/api/stats', { query: { hours: todayHours, userId: u.id }, quiet: true }),
      api.get('/api/stats', { query: { hours: 168, userId: u.id }, quiet: true })
    ]).then(function (r) {
      if (!mach.usage || mach.usage.machineId !== id) return;
      mach.usage = { machineId: id, user: u, today: (r[0] && r[0].stats) || {}, week: (r[1] && r[1].stats) || {} };
      paintMachinePage();
    }).catch(function () {
      if (!mach.usage || mach.usage.machineId !== id) return;
      mach.usage = { machineId: id, user: u, error: true };
      paintMachinePage();
    });
  }

  function machUsageSectionHTML(v) {
    var st = v.status || {};
    var u = machineUserFor(v);
    var use = mach.usage && mach.usage.machineId === v.id ? mach.usage : null;
    var body;
    if (!u) {
      body = '<p class="muted">No GoProxy user yet. Connect this PC to GoProxy to create one.</p>';
    } else {
      var today = use && use.today, week = use && use.week;
      var todayText = !use || use.loading ? 'Loading…' : use.error ? 'Could not load' :
        (today.totalRequests || 0).toLocaleString() + ' requests · ' + (today.totalTokens || 0).toLocaleString() + ' tokens';
      var weekText = !use || use.loading ? 'Loading…' : use.error ? 'Could not load' :
        usd(week.estimatedCost || 0);
      body = '<div class="machine-facts">' +
        machineFact('GoProxy user', escapeHtml(u.name)) +
        machineFact('opencode sign-ins', String(u.consoleSignins || 0)) +
        machineFact('Today', escapeHtml(todayText)) +
        machineFact('Last 7 days', escapeHtml(weekText)) + '</div>';
    }
    var up = !!st.online && !machineNeedsKey(v) && !machineBusy(v) && !!st.opencodePath;
    var revoke = '<button class="btn btn-danger btn-sm" id="mach-usage-revoke"' +
      (u && u.consoleSignins > 0 ? '' : ' disabled') + '>Revoke sign-in</button>';
    var reconnect = '<button class="btn btn-secondary btn-sm" id="mach-usage-reconnect"' +
      (up ? '' : ' disabled') + '>Reconnect</button>';
    return '<section class="card machine-section" id="mach-usage"><div class="card-header"><h3>Usage</h3></div>' +
      body + '<div class="machine-btns">' + revoke + reconnect + '</div></section>';
  }

  function revokeMachineSignin(v) {
    var u = machineUserFor(v);
    if (!u) return;
    confirmDialog('Every opencode PC signed in as ' + u.name + ' stops working at once. They can sign in again with a new approval.', {
      title: 'Revoke sign-in',
      confirmLabel: 'Revoke',
      danger: true
    }).then(function (ok) {
      if (!ok) return;
      return api.post('/api/users/' + encodeURIComponent(u.id) + '/console-revoke').then(function () {
        toast('opencode sign-ins revoked', 'success');
        mach.usage = null;
        return Promise.resolve(state.refresh ? state.refresh('live') : null).catch(function () {})
          .then(function () { return checkMachine(v.id).catch(function () {}); })
          .then(function () { return reloadMachineView(); });
      }).catch(function () {
        toast('Revoke failed', 'error');
      });
    });
  }

  // wireMachineSections attaches the handlers of the opencode, Web UI and
  // Usage buttons after the page has been painted.
  function wireMachineSections(v, el) {
    function on(id, fn) {
      var b = $('#' + id, el);
      if (b) b.addEventListener('click', fn);
    }
    on('mach-oc-setup', function () { setupOpencode(v); });
    var more = $('#mach-oc .machine-more', viewEl);
    if (more) more.addEventListener('toggle', function () { mach.moreOpen = more.open; });
    on('mach-oc-install', function () { startMachineJob(v, '/actions/install', {}, 'Install opencode'); });
    on('mach-oc-update', function () { confirmUpdate(v); });
    on('mach-oc-connect', function () { confirmConnect(v); });
    on('mach-oc-disconnect', function () { confirmDisconnect(v); });
    on('mach-web-apply', function () { applyWebUI(v); });
    on('mach-web-new', function () { confirmNewPassword(v); });
    on('mach-web-show', function () {
      machineRecheck(v, '/webui/password', 'Show the web UI password', function (res) {
        if (!res || !res.password) return;
        mach.revealed = { machineId: v.id, password: res.password };
        paintRevealed();
      });
    });
    on('mach-dsh-setup', function () {
      var p = dshParams(v);
      if (!p) return;
      if (mcpAllOn(el, 'dsh-mcp-all')) {
        p.mcpAllMachines = true;
      } else {
        var ticked = Array.prototype.map.call(el.querySelectorAll('.dsh-mcp-pc:checked'), function (c) { return c.value; });
        // A list only when there is something to give or to take away.
        if (ticked.length || (v.dshMCPMachines || []).length || v.dshMCPAllMachines) p.mcpMachines = ticked;
      }
      startDSHSetupJob(v, p);
    });
    on('mach-dsh-restart', function () {
      var p = dshParams(v);
      if (p) startMachineJob(v, '/actions/dsh-restart', p, 'Restart the DSH web UI');
    });
    on('mach-dsh-update', function () { startMachineJob(v, '/actions/dsh-update', {}, 'Update DSH'); });
    on('mach-dsh-rollback', function () { confirmDSHRollback(v); });
    on('mach-dsh-linger', function () { startMachineJob(v, '/actions/dsh-linger', {}, jobName('dsh-linger')); });
    on('mach-dsh-copy', function () { copyDSHLink(v); });
    on('mach-dsh-disconnect', function () { confirmDSHDisconnect(v); });
    var dshMore = $('#mach-dsh .machine-more', el);
    if (dshMore) dshMore.addEventListener('toggle', function () { mach.dshMoreOpen = dshMore.open; });
    $$('[data-dsh-open]', el).forEach(function (b) {
      b.addEventListener('click', function () { openDSH(v); });
    });
    on('mach-usage-revoke', function () { revokeMachineSignin(v); });
    on('mach-usage-reconnect', function () { confirmConnect(v); });
    var hide = $('#mach-pw-hide', el);
    if (hide) hide.addEventListener('click', function () { mach.revealed = null; paintRevealed(); });
  }


  // ---- Apps on a PC: web apps on its localhost, opened through GoProxy ----
  // Server: core/internal/admin/pcapps.go. mach.found holds the programs found
  // on the PC; they are looked for once per visit of the page, and on demand.

  function machAppsSectionHTML(v) {
    var apps = v.apps || [];
    var port = apps.map(function (a) { return a.gatewayPort; }).filter(Boolean)[0];
    return '<section class="card machine-section" id="mach-apps"><div class="card-header"><h3>Apps on this PC</h3></div>' +
      '<p class="machine-state">Web apps that run on ' + escapeHtml(v.name) + ', such as a dev server. GoProxy opens them in this browser, also when they answer only on the PC itself (localhost).</p>' +
      (apps.length ? '<ul class="app-list">' + apps.map(function (a) {
        return '<li><span class="app-name">' + escapeHtml(a.name) + '</span><span class="muted">localhost:' + a.port + '</span>' +
          '<span class="machine-btns"><button class="btn btn-primary btn-sm" data-app-open="' + escapeHtml(a.id) + '" aria-label="Open ' + escapeHtml(a.name) + '">Open</button>' +
          '<button class="btn btn-ghost btn-sm" data-app-remove="' + escapeHtml(a.id) + '" aria-label="Remove ' + escapeHtml(a.name) + ' from the list">Remove</button></span></li>';
      }).join('') + '</ul>' : '') +
      '<div id="mach-apps-found">' + machFoundHTML(v) + '</div>' +
      '<div class="app-add">' + machineField('mach-app-port', 'Port', 'number', '', '5173') +
      machineField('mach-app-name', 'Name (optional)', 'text', '', 'Shop') +
      '<button class="btn btn-secondary btn-sm" id="mach-app-add">Add and open</button></div>' +
      '<div class="machine-dlg-err" id="mach-app-err" hidden></div>' +
      (port ? '<p class="setting-note">Each app opens on a port of GoProxy, for example ' + port + '. If a page does not load on another device, allow its port in the firewall of the computer GoProxy runs on.</p>' : '') +
      '</section>';
  }

  function machFoundHTML(v) {
    var f = mach.found && mach.found.id === v.id ? mach.found : null;
    if (!f) return '';
    if (f.loading) return '<p class="muted">Looking for running apps…</p>';
    var saved = (v.apps || []).map(function (a) { return a.port; });
    var list = f.list.filter(function (x) { return saved.indexOf(x.port) < 0; });
    var again = ' <button class="btn btn-ghost btn-sm" id="mach-app-look">Look again</button>';
    if (f.error) return '<p class="muted">Could not look for running apps: ' + escapeHtml(f.error) + again + '</p>';
    if (!list.length) return '<p class="muted">No other running app found.' + again + '</p>';
    return '<p class="muted">Running on the PC. Click one to add and open it.' + again + '</p>' +
      '<div class="app-found">' + list.map(function (x) {
        return '<button class="chip" data-app-found="' + x.port + '" data-app-name="' + escapeHtml(x.process || '') + '">' +
          (x.process ? escapeHtml(x.process) + ' · ' : 'Port ') + x.port + '</button>';
      }).join('') + '</div>';
  }

  function paintFound() {
    var box = $('#mach-apps-found', viewEl);
    if (box && mach.page) box.innerHTML = machFoundHTML(mach.page.machine);
  }

  function lookForApps(v) {
    var f = mach.found = { id: v.id, loading: true, list: [] };
    paintFound();
    api.get(machinePath(v.id, '/apps'), { quiet: true }).then(function (res) {
      f.list = res.found || [];
      f.error = res.findError || '';
    }).catch(function (e) {
      f.error = termErrText(e, 'the PC did not answer');
    }).then(function () {
      f.loading = false;
      if (mach.found === f) paintFound();
    });
  }

  function openApp(v, app) {
    machineRecheck(v, '/apps/' + encodeURIComponent(app.id) + '/open', 'Open ' + app.name + ' on ' + v.name, function (res) {
      if (!res || !res.url) return;
      var w = window.open(res.url, '_blank');
      if (!w) {
        toast('Your browser blocked the new tab. Allow pop-ups for GoProxy, then click Open again.', 'error');
        return;
      }
      try { w.opener = null; } catch (e) { /* closed already */ }
    });
  }

  function wireApps(v, el) {
    var box = $('#mach-apps', el);
    function add(port, name) {
      errShow('mach-app-err', box, '');
      if (!(port >= 1 && port <= 65535)) { errShow('mach-app-err', box, 'Enter the port of the app, 1 to 65535.'); return; }
      api.post(machinePath(v.id, '/apps'), { port: port, name: name }, { quiet: true }).then(function (app) {
        $('#mach-app-port', viewEl).value = $('#mach-app-name', viewEl).value = '';
        openApp(v, app);
        return refreshMachinePage(v.id, true);
      }).catch(function (e) { errShow('mach-app-err', viewEl, termErrText(e, 'Could not add the app.')); });
    }
    function addTyped() { add(parseInt($('#mach-app-port', box).value, 10), $('#mach-app-name', box).value.trim()); }
    box.addEventListener('click', function (e) {
      var b = e.target.closest('button');
      if (!b) return;
      function app(attr) { return (v.apps || []).filter(function (a) { return a.id === b.getAttribute(attr); })[0]; }
      if (b.id === 'mach-app-add') addTyped();
      else if (b.id === 'mach-app-look') lookForApps(v);
      else if (b.hasAttribute('data-app-found')) add(+b.getAttribute('data-app-found'), b.getAttribute('data-app-name'));
      else if (b.hasAttribute('data-app-open')) openApp(v, app('data-app-open'));
      else if (b.hasAttribute('data-app-remove')) removeApp(v, app('data-app-remove'));
    });
    $$('input', box).forEach(function (f) {
      f.addEventListener('keydown', function (e) { if (e.key === 'Enter') { e.preventDefault(); addTyped(); } });
    });
    if ((v.status || {}).online && !machineNeedsKey(v) && (!mach.found || mach.found.id !== v.id)) lookForApps(v);
  }

  function removeApp(v, app) {
    confirmDialog('Remove ' + app.name + ' from the list? The app itself goes on; pages that are open through GoProxy stop.', {
      title: 'Remove app', confirmLabel: 'Remove'
    }).then(function (ok) {
      if (!ok) return;
      return api.del(machinePath(v.id, '/apps/' + encodeURIComponent(app.id)), { quiet: true }).then(function () {
        return refreshMachinePage(v.id, true);
      });
    }).catch(function (e) { toast(termErrText(e, 'Could not remove the app.'), 'error'); });
  }

  // ---- PC terminal: xterm.js over the admin websocket ----
  // The ticket route re-checks the admin password when the web login is older
  // than 10 minutes. The socket then carries raw terminal bytes both ways; text
  // frames are JSON messages: resize from the browser, and which terminal this
  // is from GoProxy. GoProxy keeps the shell when the page goes away (a phone
  // that sleeps); the next page goes on with it and first gets its last output.
  // Server: core/internal/admin/terminal.go, core/internal/terminal.
  var TERM_CLOSE_TEXT = {
    1000: 'Shell exited',
    4001: 'Closed after 30 minutes idle',
    1001: 'The GoProxy login ended',
    4002: "Too many terminals open. End one on its PC's page first",
    4003: "This PC's identity changed",
    4004: "Couldn't connect",
    4005: 'Opened in another window or on another device',
    4006: 'This terminal has ended'
  };
  // After these the shell still runs, and so it does when the connection is lost.
  var TERM_STILL_RUNS = { 4001: true, 4005: true };
  var TERM_RETRY_MS = [500, 1000, 2000, 4000, 8000, 15000];
  var TERM_KEYS = { esc: '\x1b', tab: '\t', up: '\x1b[A', down: '\x1b[B', right: '\x1b[C', left: '\x1b[D', ctrlc: '\x03' };
  // Cursor keys switch to SS3 sequences when the shell asks for application mode.
  var TERM_KEYS_APP = { up: '\x1bOA', down: '\x1bOB', right: '\x1bOC', left: '\x1bOD' };
  // Every colour reads well on the dark background. The usual palette does not:
  // its grey, blue and purple all but vanish on it.
  var TERM_THEME = {
    background: '#0F172A', foreground: '#F1F5F9', cursor: '#F1F5F9', cursorAccent: '#0F172A', selectionBackground: '#475569',
    black: '#1E293B', red: '#F87171', green: '#4ADE80', yellow: '#FACC15', blue: '#60A5FA', magenta: '#E879F9', cyan: '#22D3EE', white: '#E2E8F0',
    brightBlack: '#A3B1C6', brightRed: '#FCA5A5', brightGreen: '#86EFAC', brightYellow: '#FDE047', brightBlue: '#93C5FD', brightMagenta: '#F0ABFC', brightCyan: '#67E8F9', brightWhite: '#FFFFFF'
  };
  var term = null;         // the open terminal, or null
  var termPending = false; // a ticket request (or its password dialog) is in flight

  function termAddr(v) { return v.user + '@' + v.host; }

  // termGuessSize is the first size asked for in the ticket; the panel's fit
  // sends the real size as soon as it is on screen.
  function termGuessSize() {
    var cols = Math.floor((window.innerWidth - 40) / 8);
    var rows = Math.floor((window.innerHeight - 260) / 17);
    return { cols: Math.min(500, Math.max(20, cols)), rows: Math.min(200, Math.max(5, rows)) };
  }

  // termTicket: req is {id, addr, cols, rows, terminal}; terminal is a kept one
  // to go on with.
  function termTicket(req, password) {
    var body = { cols: req.cols, rows: req.rows, keep: true };
    if (req.terminal) body.terminal = req.terminal;
    if (password) body.password = password;
    return api.post(machinePath(req.id, '/terminal-ticket'), body, { quiet: true });
  }

  // termErrText shows the API's own message when it sent one.
  function termErrText(e, fallback) {
    if (e && e.data && typeof e.data.error === 'string' && e.data.error) return e.data.error;
    return machineErrText(e, fallback);
  }

  // termGetTicket gets a one-time ticket. When the server wants the admin
  // password, the dialog asks for it first. Callbacks run only while the
  // page it was asked on is still open.
  function termGetTicket(req, onTicket, onFail) {
    if (termPending) return;
    termPending = true;
    var hash = location.hash;
    function stillHere() { return location.hash === hash; }
    termTicket(req).then(function (res) {
      termPending = false;
      if (stillHere()) onTicket(res.ticket);
    }).catch(function (e) {
      termPending = false;
      if (e && e.status === 401 && e.data && e.data.error === 'password required') {
        if (stillHere()) termAskPassword(req, onTicket);
        return;
      }
      if (onFail) onFail(e);
      else toast(termErrText(e, 'Could not open the terminal.'), 'error');
    });
  }

  function termAskPassword(req, onTicket) {
    var hash = location.hash;
    var body = document.createElement('div');
    body.innerHTML = '<p class="term-pw-hint">Enter the admin password to ' + (req.terminal ? 'go back to the' : 'open a') +
      ' terminal on ' + escapeHtml(req.addr) + '. It is asked again after 10 minutes.</p>' +
      machineField('term-pw', 'Admin password', 'password', '', '') +
      '<div class="machine-dlg-err" id="term-pw-err" hidden></div>';
    var dlg = openModal('Open terminal', body, {
      actions: [
        { label: 'Cancel' },
        {
          label: 'Continue',
          variant: 'btn-primary',
          onClick: function () {
            var pw = $('#term-pw', body).value;
            if (!pw) { errShow('term-pw-err', body, 'Enter the admin password.'); return false; }
            termTicket(req, pw).then(function (res) {
              dlg.close();
              if (location.hash === hash) onTicket(res.ticket);
            }).catch(function (e) {
              errShow('term-pw-err', body, termErrText(e, 'Could not check the password.'));
            });
            return false;
          }
        }
      ]
    });
    var pwIn = $('#term-pw', body);
    pwIn.addEventListener('keydown', function (e) {
      if (e.key !== 'Enter') return;
      e.preventDefault();
      dlg.overlay.querySelector('.modal-footer .btn-primary').click();
    });
    pwIn.focus();
  }

  // termLast is the PC's kept terminal that was used last, or null.
  function termLast(v) {
    function used(k) { return k.open ? Infinity : Date.parse(k.left || k.started); }
    return (v.terminals || []).reduce(function (a, k) { return !a || used(k) >= used(a) ? k : a; }, null);
  }

  // termButtonsHTML: with a kept terminal the button goes back to it, and the
  // PC's page also offers a new one.
  function termButtonsHTML(v, attrs, more) {
    var off = machineNeedsKey(v) ? ' disabled title="Confirm this PC first"' : '';
    var last = termLast(v);
    return '<button class="btn btn-term btn-sm" ' + attrs + off + '>' + (last ? 'Back to terminal' : 'Open terminal') + '</button>' +
      (last && more ? '<button class="btn btn-secondary btn-sm" data-term-new' + off + '>New terminal</button>' : '');
  }

  // termKeptHTML lists the PC's kept terminals in its Overview.
  function termKeptHTML(v) {
    return (v.terminals || []).map(function (k) {
      return '<span class="term-kept"><span>' + (k.open ? 'Open now' : 'Left ' + agoText(k.left || k.started)) +
        ', started ' + escapeHtml(new Date(k.started).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })) + '</span> ' +
        '<button class="btn btn-ghost btn-sm" data-term-go="' + escapeHtml(k.id) + '">Open</button>' +
        '<button class="btn btn-ghost btn-sm" data-term-end="' + escapeHtml(k.id) + '">End</button></span>';
    }).join('');
  }

  function termConfirmEnd(v, id) {
    return confirmDialog('End this terminal on ' + v.name + '? What runs in it stops.', {
      title: 'End terminal', confirmLabel: 'End terminal', danger: true
    }).then(function (ok) {
      if (!ok) return false;
      return api.del(machinePath(v.id, '/terminals/' + encodeURIComponent(id)), { quiet: true }).catch(function (e) {
        if (!e || e.status !== 404) throw e; // it has ended by itself
      }).then(function () { return true; });
    }).catch(function (e) {
      toast(termErrText(e, 'Could not end the terminal.'), 'error');
      return false;
    });
  }

  // termOpen shows a terminal: the kept one with this id, or a new one. Ticket
  // first (dialog if needed), then the panel.
  function termOpen(v, id) {
    if (term && term.ws && term.machineId === v.id) { term.xt.focus(); return; }
    termDispose(); // an ended terminal, or one for another PC
    var size = termGuessSize();
    termGetTicket({ id: v.id, addr: termAddr(v), cols: size.cols, rows: size.rows, terminal: id }, function (ticket) {
      if (term) return;
      var t = termMount(v);
      if (!t) return;
      t.id = id || '';
      termConnect(t, ticket);
    });
  }

  // termDocument is the document xterm creates its elements with. The page's
  // security policy (style-src 'self') blocks <style> text and style attributes
  // written by scripts, and xterm uses both for its font, colours and cursor:
  // without this the text is unreadable. Style sheet objects and element.style
  // are allowed, so the same rules go in through those.
  function termDocument(sheets) {
    function createElement(name) {
      var isStyle = String(name).toLowerCase() === 'style';
      // A placeholder for <style>: even an empty one counts as blocked.
      var el = document.createElement(isStyle ? 'template' : name);
      if (isStyle) {
        var sheet = new CSSStyleSheet();
        sheets.push(sheet);
        document.adoptedStyleSheets = document.adoptedStyleSheets.concat([sheet]);
        Object.defineProperty(el, 'textContent', {
          get: function () { return ''; },
          set: function (css) { sheet.replaceSync(css); }
        });
        return el;
      }
      el.setAttribute = function (attr, value) {
        if (attr === 'style') el.style.cssText = value;
        else Element.prototype.setAttribute.call(el, attr, value);
      };
      return el;
    }
    return new Proxy(document, {
      get: function (doc, key) {
        if (key === 'createElement') return createElement;
        var v = doc[key];
        return typeof v === 'function' ? v.bind(doc) : v;
      }
    });
  }

  // termMount builds the terminal window. It lies over the page, outside the
  // view, so redraws, scrolling and the view's animation never touch it.
  function termMount(v) {
    var addr = termAddr(v);
    var overlay = document.createElement('div');
    overlay.className = 'term-overlay';
    var panel = document.createElement('section');
    panel.className = 'term-panel';
    panel.setAttribute('role', 'dialog');
    panel.setAttribute('aria-modal', 'true');
    panel.setAttribute('aria-label', 'Terminal on ' + addr);
    panel.innerHTML = '<div class="term-bar"><span class="term-status" id="term-status"></span>' +
      '<div class="term-actions">' +
      '<button class="btn btn-secondary btn-sm" id="term-reconnect" disabled>Reconnect</button>' +
      '<button class="btn btn-secondary btn-sm" id="term-full">Full screen</button>' +
      '<button class="btn btn-secondary btn-sm" id="term-end" disabled title="End the shell and what runs in it">End</button>' +
      '<button class="btn btn-ghost btn-sm" id="term-close" title="Close this window. The shell goes on for 24 hours.">Close</button></div></div>' +
      '<div class="term-screen" id="term-screen"></div>' +
      '<div class="term-keys" id="term-keys">' +
      '<button class="btn btn-secondary btn-sm" data-key="esc">Esc</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="tab">Tab</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="ctrl" aria-pressed="false">Ctrl</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="left" aria-label="Left arrow">&larr;</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="up" aria-label="Up arrow">&uarr;</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="down" aria-label="Down arrow">&darr;</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="right" aria-label="Right arrow">&rarr;</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="ctrlc">Ctrl+C</button>' +
      '<button class="btn btn-secondary btn-sm" data-key="paste">Paste</button></div>';
    overlay.appendChild(panel);
    document.body.appendChild(overlay);

    // id names the shell GoProxy keeps ('' = none yet); typed: something was
    // sent to it; lost: the connection broke off and the shell goes on.
    var t = {
      machineId: v.id, addr: addr, hash: location.hash, overlay: overlay, panel: panel, ws: null, ctrl: false, resizeTimer: null, disposed: false,
      id: '', typed: false, mute: 0, lost: false, tries: 0, retryTimer: null
    };
    t.sheets = [];
    t.xt = new window.Terminal({
      documentOverride: termDocument(t.sheets),
      cursorBlink: true,
      scrollback: 2000,
      fontSize: 13,
      lineHeight: 1.25,
      fontFamily: 'ui-monospace, SFMono-Regular, Menlo, Consolas, monospace',
      theme: TERM_THEME,
      // Programs also pick their own colours; nothing may come out unreadable.
      minimumContrastRatio: 4.5
    });
    t.fit = new window.FitAddon.FitAddon();
    t.xt.loadAddon(t.fit);
    t.xt.open($('#term-screen', panel));
    t.xt.onData(function (s) { termInput(t, s); });
    t.sizeWatch = new ResizeObserver(function () { termFit(t); });
    t.sizeWatch.observe($('#term-screen', panel));
    // A click beside the text (the bar, the dimmed page) keeps the keyboard here.
    overlay.addEventListener('click', function (e) {
      if (!e.target.closest('button')) t.xt.focus();
    });

    $('#term-reconnect', panel).addEventListener('click', function () { termReconnect(t); });
    var full = $('#term-full', panel);
    full.addEventListener('click', function () {
      panel.classList.toggle('term-full');
      full.textContent = panel.classList.contains('term-full') ? 'Exit full screen' : 'Full screen';
      termFit(t);
      t.xt.focus();
    });
    $('#term-end', panel).addEventListener('click', function () {
      termConfirmEnd(v, t.id).then(function (ended) {
        if (term !== t) return;
        if (ended) termDispose(); else t.xt.focus();
      });
    });
    $('#term-close', panel).addEventListener('click', function () {
      if (termDispose()) toast('The terminal goes on. Back to terminal opens it again within 24 hours.', 'info');
    });
    var keys = $('#term-keys', panel);
    // Keep focus in the terminal so the phone keyboard stays up.
    keys.addEventListener('mousedown', function (e) { e.preventDefault(); });
    keys.addEventListener('click', function (e) {
      var b = e.target.closest ? e.target.closest('[data-key]') : null;
      if (b) termKey(t, b);
    });

    term = t;
    termStatus(t, 'Connecting to ' + addr + '…', false);
    termFit(t);
    return t;
  }

  function termConnect(t, ticket) {
    var proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    var url = proto + '//' + location.host + machinePath(t.machineId, '/terminal') + '?ticket=' + encodeURIComponent(ticket);
    var ws = new WebSocket(url);
    ws.binaryType = 'arraybuffer';
    t.ws = ws;
    termBtns(t);
    termStatus(t, 'Connecting to ' + t.addr + '…', false);
    ws.onopen = function () {
      if (t.ws !== ws) return;
      termStatus(t, 'Connected to ' + t.addr, false);
      termBtns(t);
      termScheduleResize(t);
      t.xt.focus();
    };
    var replay = false; // the next bytes are the shell's last output
    ws.onmessage = function (e) {
      if (t.ws !== ws) return;
      if (typeof e.data === 'string') {
        var m = JSON.parse(e.data);
        if (m.type !== 'terminal') return;
        t.id = m.id;
        t.lost = false;
        t.tries = 0;
        if (m.replay) { replay = true; t.typed = true; }
        t.xt.reset(); // what an old connection left on the screen
        termBtns(t);
        return;
      }
      if (!replay) { t.xt.write(new Uint8Array(e.data)); return; }
      // Old output may hold questions to the terminal (its colours, the cursor's
      // place). They were answered then: an answer now would be typed input.
      replay = false;
      t.mute++;
      t.xt.write(new Uint8Array(e.data), function () { t.mute--; });
    };
    ws.onclose = function (e) {
      if (t.ws !== ws) return;
      t.ws = null;
      if (t.id && !TERM_CLOSE_TEXT[e.code]) { t.lost = true; termRetry(t); return; }
      if (!TERM_STILL_RUNS[e.code]) { t.id = ''; t.typed = false; }
      termClosed(t, TERM_CLOSE_TEXT[e.code] || 'Connection lost');
    };
  }

  function termClosed(t, text) {
    termStatus(t, 'Closed: ' + text, true);
    t.xt.write('\r\n\x1b[0m\x1b[31m' + text + '.\x1b[0m Press Enter ' + (t.id ? 'to go on' : 'for a new terminal') + '.\r\n');
    termBtns(t);
  }

  // termRetry goes back to a shell after a lost connection: a few times by
  // itself, and again when the page comes back to the front.
  function termRetry(t) {
    clearTimeout(t.retryTimer);
    if (t.tries >= TERM_RETRY_MS.length) { termClosed(t, 'Connection lost'); return; }
    termStatus(t, 'Connection lost. Connecting again…', true);
    termBtns(t);
    if (document.hidden) return;
    t.retryTimer = setTimeout(function () {
      if (term === t && !t.ws && !document.hidden) termReconnect(t);
    }, TERM_RETRY_MS[t.tries++]);
  }

  document.addEventListener('visibilitychange', function () {
    var t = term;
    if (document.hidden || !t) return;
    if (t.ws) { termScheduleResize(t); return; } // a dead connection shows itself when something is sent
    if (!t.lost) return;
    t.tries = 0;
    termRetry(t);
  });

  function termStatus(t, text, closed) {
    var el = $('#term-status', t.panel);
    el.textContent = text;
    el.classList.toggle('term-status-closed', !!closed);
  }

  function termBtns(t) {
    $('#term-reconnect', t.panel).disabled = !!t.ws;
    $('#term-end', t.panel).disabled = !t.id;
  }

  function termReconnect(t) {
    if (t.ws || termPending || term !== t) return;
    termGetTicket({ id: t.machineId, addr: t.addr, cols: t.xt.cols, rows: t.xt.rows, terminal: t.id }, function (ticket) {
      if (term !== t || t.ws) return;
      if (!t.id) t.xt.reset(); // the old session may have left colours or a full-screen program behind
      termConnect(t, ticket);
    }, function (e) {
      if (term !== t) return;
      if (t.lost && !(e && e.status)) { termRetry(t); return; } // GoProxy did not answer
      toast(termErrText(e, 'Could not open the terminal.'), 'error');
      termBtns(t);
    });
  }

  // termInput sends keystrokes as binary frames. A sticky Ctrl turns the next
  // single key into its control character.
  function termInput(t, s) {
    if (t.mute) return;
    if (!t.ws) {
      if (s === '\r') { t.tries = 0; termReconnect(t); }
      return;
    }
    if (t.ctrl) {
      termSetCtrl(t, false);
      if (s.length === 1) {
        var c = s.charCodeAt(0);
        if (c >= 0x40 && c <= 0x7f) s = String.fromCharCode(c & 0x1f);
      }
    }
    termSend(t, s);
  }

  function termKey(t, b) {
    var k = b.getAttribute('data-key');
    if (k === 'ctrl') {
      termSetCtrl(t, !t.ctrl);
    } else if (k === 'paste') {
      termPaste(t);
    } else {
      var app = !!(t.xt.modes && t.xt.modes.applicationCursorKeysMode);
      var seq = (app && TERM_KEYS_APP[k]) || TERM_KEYS[k];
      if (seq) termSend(t, seq);
      termSetCtrl(t, false);
    }
    t.xt.focus();
  }

  // termPaste pastes the clipboard text. Where the browser does not allow reading
  // the clipboard (or refuses), a small dialog takes the text instead. xterm's
  // paste marks the text as pasted, so a shell does not run its lines one by one.
  function termPaste(t) {
    if (!navigator.clipboard || !navigator.clipboard.readText) { termPasteDialog(t); return; }
    navigator.clipboard.readText().then(function (text) {
      if (term === t && text) t.xt.paste(text);
    }).catch(function () { termPasteDialog(t); });
  }

  function termPasteDialog(t) {
    var wrap = document.createElement('div');
    wrap.innerHTML = '<p class="term-pw-hint">Paste the text here, then Send.</p>' +
      '<textarea class="field-textarea" id="term-paste-in" rows="4" autocapitalize="none" autocorrect="off" spellcheck="false" aria-label="Text to paste"></textarea>';
    openModal('Paste into terminal', wrap, {
      actions: [
        { label: 'Cancel' },
        {
          label: 'Send',
          variant: 'btn-primary',
          onClick: function () {
            var text = $('#term-paste-in', wrap).value;
            if (text && term === t) { t.xt.paste(text); t.xt.focus(); }
          }
        }
      ]
    });
    $('#term-paste-in', wrap).focus();
  }

  function termSetCtrl(t, on) {
    t.ctrl = on;
    var b = $('[data-key="ctrl"]', t.panel);
    if (b) b.setAttribute('aria-pressed', on ? 'true' : 'false');
  }

  // The server reads at most 64 KiB per websocket message and closes the
  // terminal on more, so input goes out in frames of at most 16 KiB. A cut
  // never lands inside a UTF-8 sequence: continuation bytes (10xxxxxx) are
  // skipped back to their lead byte.
  var TERM_CHUNK_BYTES = 16 * 1024;

  function termSend(t, s) {
    if (!t.ws || t.ws.readyState !== WebSocket.OPEN) return;
    t.typed = true;
    var bytes = new TextEncoder().encode(s);
    var start = 0;
    while (start < bytes.length) {
      var end = Math.min(start + TERM_CHUNK_BYTES, bytes.length);
      if (end < bytes.length) {
        while (end > start + 1 && (bytes[end] & 0xc0) === 0x80) end--;
      }
      t.ws.send(bytes.slice(start, end));
      start = end;
    }
  }

  function termFit(t) {
    if (!t || t.disposed) return;
    try { t.fit.fit(); } catch (e) { /* not laid out yet */ }
    termScheduleResize(t);
  }

  // The resize message goes out 150 ms after the last fit.
  function termScheduleResize(t) {
    clearTimeout(t.resizeTimer);
    t.resizeTimer = setTimeout(function () {
      t.resizeTimer = null;
      if (!t.ws || t.ws.readyState !== WebSocket.OPEN) return;
      t.ws.send(JSON.stringify({ type: 'resize', cols: t.xt.cols, rows: t.xt.rows }));
    }, 150);
  }

  // termDispose closes the terminal window. GoProxy keeps the shell, except one
  // nobody typed into. It returns true when a shell goes on.
  function termDispose() {
    var t = term;
    if (!t) return false;
    term = null;
    t.disposed = true;
    clearTimeout(t.resizeTimer);
    clearTimeout(t.retryTimer);
    t.sizeWatch.disconnect();
    var ws = t.ws;
    t.ws = null;
    if (ws) {
      try {
        if (!t.typed && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'end' }));
        ws.close(1000);
      } catch (e) { /* already closing */ }
    }
    try { t.xt.dispose(); } catch (e) { /* already disposed */ }
    document.adoptedStyleSheets = document.adoptedStyleSheets.filter(function (x) { return t.sheets.indexOf(x) < 0; });
    t.overlay.remove();
    return !!t.id && t.typed;
  }

  // ---- add dialog: details, fingerprint, access, done ----

  function openAddMachine() {
    var wrap = document.createElement('div');
    var dlg = openModal('Add PC', wrap, {});
    var draft = { id: '', fp: '' };

    function stepDetails() {
      wrap.innerHTML = '<form id="ap-form" autocomplete="off">' +
        '<p class="setting-note">Use a Linux or macOS PC on your local network. Windows is not supported yet.</p>' +
        machineField('ap-name', 'Name', 'text', '', 'Office Mac') +
        machineField('ap-host', 'Address', 'text', '', '192.168.1.20') +
        machineField('ap-port', 'SSH port', 'number', '22', '') +
        machineField('ap-user', 'User', 'text', '', 'login name on the PC') +
        '<div class="machine-dlg-err" id="ap-err" hidden></div>' +
        '<div class="modal-footer"><button type="button" class="btn" id="ap-cancel">Cancel</button>' +
        '<button type="submit" class="btn btn-primary" id="ap-next">Next</button></div></form>';
      $('#ap-cancel', wrap).addEventListener('click', dlg.close);
      $('#ap-form', wrap).addEventListener('submit', function (e) {
        e.preventDefault();
        var name = $('#ap-name', wrap).value.trim();
        var host = $('#ap-host', wrap).value.trim();
        var user = $('#ap-user', wrap).value.trim();
        var port = parseInt($('#ap-port', wrap).value, 10) || 22;
        if (!name) return errShow('ap-err', wrap, 'Give the PC a name.');
        if (!host) return errShow('ap-err', wrap, 'Enter its address.');
        if (!user) return errShow('ap-err', wrap, 'Enter the user to log in as.');
        if (port < 1 || port > 65535) return errShow('ap-err', wrap, 'Port must be 1 to 65535.');
        var next = $('#ap-next', wrap);
        next.disabled = true;
        api.post('/api/machines', { name: name, host: host, port: port, user: user }).then(function (res) {
          draft.id = res.machine.id;
          draft.fp = machineFingerprint(res.machine);
          reloadMachineView();
          stepFingerprint();
        }).catch(function (err) {
          next.disabled = false;
          errShow('ap-err', wrap, machineErrText(err, 'Could not add this PC.'));
        });
      });
    }

    function stepFingerprint() {
      wrap.innerHTML = '<p>' + "Confirm this is the PC's key: " + '<span class="mono">' + escapeHtml(draft.fp) + '</span></p>' +
        '<p class="setting-note">Compare it with the fingerprint on the PC, for example with ' +
        '<code>ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code>. Cancel keeps the PC saved as Not confirmed.</p>' +
        '<div class="machine-dlg-err" id="ap-err" hidden></div>' +
        '<div class="modal-footer"><button type="button" class="btn" id="ap-cancel">Cancel</button>' +
        '<button type="button" class="btn btn-primary" id="ap-confirm">Confirm</button></div>';
      $('#ap-cancel', wrap).addEventListener('click', function () {
        toast('Saved as Not confirmed. Confirm it from the PC page.', 'info');
        reloadMachineView();
        dlg.close();
      });
      $('#ap-confirm', wrap).addEventListener('click', function () {
        var b = this;
        b.disabled = true;
        api.post(machinePath(draft.id, '/hostkey'), { fingerprint: draft.fp }).then(stepAccess).catch(function (err) {
          b.disabled = false;
          errShow('ap-err', wrap, machineErrText(err, 'Could not confirm the key.'));
        });
      });
    }

    function stepAccess() {
      wrap.innerHTML = '<p>How should GoProxy get its key onto the PC?</p>' +
        '<div class="machine-choice">' +
        '<div class="radio-card selected" data-how="password"><strong>' + "Use my SSH password once" + '</strong>' +
        '<div class="muted">GoProxy logs in one time to add its key. The password is not stored.</div></div>' +
        '<div class="radio-card" data-how="manual"><strong>' + "I'll add GoProxy's key myself" + '</strong>' +
        '<div class="muted">Run one command on the PC.</div></div></div>' +
        '<div id="ap-how-body"></div>' +
        '<div class="machine-dlg-err" id="ap-err" hidden></div>' +
        '<div class="modal-footer"><button type="button" class="btn" id="ap-cancel">Cancel</button></div>';
      $('#ap-cancel', wrap).addEventListener('click', function () {
        toast('Saved as Not confirmed. Add the key later from the PC page.', 'info');
        reloadMachineView();
        dlg.close();
      });
      $$('.radio-card[data-how]', wrap).forEach(function (card) {
        card.addEventListener('click', function () {
          $$('.radio-card[data-how]', wrap).forEach(function (c) { c.classList.toggle('selected', c === card); });
          showHow(card.getAttribute('data-how'));
        });
      });
      showHow('password');
    }

    function showHow(how) {
      errShow('ap-err', wrap, '');
      var body = $('#ap-how-body', wrap);
      if (how === 'manual') { showManual(body); return; }
      body.innerHTML = '<form id="ap-pw-form" autocomplete="off">' +
        machineField('ap-pw', 'SSH password', 'password', '', '') +
        '<p class="setting-note">Used once for this install. The field is cleared as soon as it is sent.</p>' +
        '<div class="modal-footer"><button type="submit" class="btn btn-primary" id="ap-install">Install</button></div></form>';
      $('#ap-pw-form', wrap).addEventListener('submit', function (e) {
        e.preventDefault();
        var pwEl = $('#ap-pw', wrap);
        var pw = pwEl.value;
        pwEl.value = '';
        if (!pw) return errShow('ap-err', wrap, 'Enter the SSH password.');
        var btn = $('#ap-install', wrap);
        btn.disabled = true;
        api.post(machinePath(draft.id, '/install-key'), { password: pw }).then(function () {
          pw = '';
          return checkMachine(draft.id).catch(function () { return null; });
        }).then(stepDone, function (err) {
          pw = '';
          btn.disabled = false;
          errShow('ap-err', wrap, machineErrText(err, 'Install failed.'));
        });
      });
    }

    function showManual(body) {
      body.innerHTML = '<p class="setting-note">Run this on the PC, in a terminal, as the user you entered:</p>' +
        '<div class="code-block-wrap"><pre class="code-block" id="ap-cmd">Loading…</pre>' +
        '<button class="btn btn-secondary btn-sm dl-copy-btn" id="ap-copy">Copy</button></div>' +
        '<div class="modal-footer"><button type="button" class="btn btn-primary" id="ap-check">Check now</button></div>';
      api.get('/api/machines/ssh-key').then(function (res) {
        var cmd = (res && res.command) || '';
        var pre = $('#ap-cmd', wrap);
        if (pre) pre.textContent = cmd;
        var copy = $('#ap-copy', wrap);
        if (copy) copy.addEventListener('click', function () {
          copyText(cmd).then(function () { toast('Copied', 'success'); }).catch(function () { toast('Copy failed', 'error'); });
        });
      }).catch(function (err) {
        var pre = $('#ap-cmd', wrap);
        if (pre) pre.textContent = machineErrText(err, 'Could not load the command.');
      });
      $('#ap-check', wrap).addEventListener('click', function () {
        var b = this;
        b.disabled = true;
        checkMachine(draft.id).then(function (st) {
          if (st.online) return stepDone(st);
          b.disabled = false;
          errShow('ap-err', wrap, 'Not reachable yet' + (st.error ? ': ' + st.error : '') + '. Run the command on the PC, then check again.');
        }).catch(function (err) {
          b.disabled = false;
          errShow('ap-err', wrap, machineErrText(err, 'Check failed.'));
        });
      });
    }

    function stepDone(st) {
      st = st || {};
      var ok = !!st.online;
      wrap.innerHTML = '<div class="machine-done"><div class="machine-done-icon">' + icon(ok ? 'check' : 'alert', 28) + '</div>' +
        '<h3>' + (ok ? 'Connected' : 'Saved, not connected yet') + '</h3>' +
        '<p>' + (ok ? 'GoProxy reached this PC. Set up opencode on it from its page.' :
          escapeHtml(st.error || 'GoProxy could not reach this PC yet. Check it later from its page.')) + '</p>' +
        '<div class="modal-footer"><button type="button" class="btn" id="ap-open">Open PC</button>' +
        '<button type="button" class="btn btn-primary" id="ap-done">Done</button></div></div>';
      $('#ap-open', wrap).addEventListener('click', function () {
        dlg.close();
        location.hash = '#/machines/' + encodeURIComponent(draft.id);
      });
      $('#ap-done', wrap).addEventListener('click', dlg.close);
      reloadMachineView();
    }

    stepDetails();
  }

  // The event names the PC: a PC page follows only its own.
  state.onMachine = function (ev) {
    if (CURRENT_VIEW !== 'machines') return;
    var id = machineIdFromHash();
    if (!id) reloadMachineView();
    else if (!ev || !ev.machineId || ev.machineId === id) refreshMachinePage(id, true);
  };
  state.onMachineJob = function (ev) {
    if (!ev) return;
    if (mach.job && ev.jobId === mach.job.jobId) { followJob(); return; }
    // Started somewhere else, or its wait ended: the open page picks it up.
    if (CURRENT_VIEW === 'machines' && ev.machineId === machineIdFromHash()) refreshMachinePage(ev.machineId, false);
  };

  registerView('machines', renderMachinesView);

  registerView('statistics', renderStatisticsView);
  registerView('sessions', renderSessionsView);
  registerView('accounts', renderAccountsView);
  registerView('routing', renderRoutingView);
  registerView('settings', renderSettingsView);
  registerView('models', renderModelsView);
  registerView('opencode-approve', renderApproveView);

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
    if (accountsPane === 'providers') {
      wireProvidersPane();
      stampAccountRows(d); // fingerprints for the live patcher
    } else wireUsersPane();
  }

  // stampAccountRows records each rendered row's HTML fingerprint so the live
  // patcher only replaces rows whose content actually changed.
  function stampAccountRows(d) {
    var list = $('[data-role="account-list"]', viewEl);
    if (!list) return;
    var accs = (d && d.accounts) || [];
    var preferred = (d && d.routing && d.routing.preferred) || '';
    $$('.account-row', list).forEach(function (row, i) {
      if (accs[i]) row._fp = accountRow(accs[i], i, preferred);
    });
  }

  // patchAccounts updates the providers pane in place: rows whose content
  // (status chips, key mask, labels) is unchanged are left alone; changed
  // rows are swapped and their drag handlers re-bound (click actions are
  // delegated on the list container). Membership/order changes fall back to
  // a full render. Returns true when patched.
  function patchAccounts(d) {
    if (accountsPane !== 'providers') return false; // users pane has no live data
    var list = $('[data-role="account-list"]', viewEl);
    if (!list) return false;
    var accs = (d && d.accounts) || [];
    var preferred = (d && d.routing && d.routing.preferred) || '';
    var rows = $$('.account-row', list);
    var domIds = rows.map(function (r) { return r.getAttribute('data-id'); });
    var wantIds = accs.map(function (a) { return a.id; });
    if (domIds.join('\u0000') !== wantIds.join('\u0000')) {
      renderView(false); // structural change → full re-render
      return true;
    }
    accs.forEach(function (a, i) {
      var html = accountRow(a, i, preferred);
      var el = rows[i];
      if (el._fp === html) return; // unchanged → keep the node as-is
      if (el.querySelector('.kebab-menu:not([hidden])')) return; // its menu is open: next time
      el._fp = html;
      var tpl = document.createElement('template');
      tpl.innerHTML = html.trim();
      var fresh = tpl.content.firstChild;
      if (!fresh) return;
      fresh._fp = html;
      el.replaceWith(fresh);
      bindRowDrag(fresh, list);
    });
    syncMoveButtons(list);
    return true;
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
  // ungroupedAccounts filters out accounts that belong to a provider group —
  // they are managed (and displayed) inside their group, not as individual
  // providers. The dashboard grid applies the same rule.
  function ungroupedAccounts(d) {
    var accounts = (d && d.accounts) || [];
    var groupedIds = {};
    ((d && d.groups) || []).forEach(function (g) {
      (g.accounts || []).forEach(function (id) { groupedIds[id] = true; });
    });
    return accounts.filter(function (a) { return !groupedIds[a.id]; });
  }

  // groupModelChoices merges the model choices offered in group allow-lists:
  // the OpenCode catalog (d.models) plus Command Code GOAT slugs
  // (d.commandCatalog, stored as commandcode/<slug>). Entries are deduped by
  // normalized id — the same bare model on both providers is one choice,
  // matching how the router matches allow-lists.
  function groupModelChoices(d) {
    var out = [];
    var seen = {};
    ((d && d.models) || []).forEach(function (m) {
      var k = normalizeModel(m);
      if (seen[k]) return;
      seen[k] = true;
      out.push(m);
    });
    ((d && d.commandCatalog) || []).forEach(function (e) {
      if (!e || !e.slug) return;
      var slug = 'commandcode/' + e.slug;
      var k = normalizeModel(slug);
      if (seen[k]) return;
      seen[k] = true;
      out.push(slug);
    });
    return out;
  }

  // hasModel / removeModel: normalized membership tests for group model
  // allow-lists. The router matches allow-list entries by normalized id, so
  // the UI must too — exact-string checks render vendor-prefixed entries
  // unchecked and silently drop them on save.
  function hasModel(list, m) {
    var n = normalizeModel(m);
    return (list || []).some(function (x) { return normalizeModel(x) === n; });
  }

  function removeModel(list, m) {
    var n = normalizeModel(m);
    return (list || []).filter(function (x) { return normalizeModel(x) !== n; });
  }

  function providersPane(d) {
    var accounts = (d && d.accounts) || [];
    var groups = (d && d.groups) || [];
    var preferred = (d && d.routing && d.routing.preferred) || '';
    var html = '<div class="view-header">' +
      '<div><h2>Priority order</h2><p class="view-sub">(drag to reorder)</p></div>' +
      '<div class="view-actions">' +
      '<button class="btn btn-primary" id="acct-add"><span>' + icon('plus', 15) + '</span> Add account</button>' +
      '</div></div>';

    // Provider groups section.
    html += '<div class="groups-section">' +
      '<div class="groups-header">' +
      '<div class="groups-title">' +
      '<span class="groups-title-icon">' + icon('layers', 18) + '</span>' +
      '<div>' +
      '<h3>Provider groups</h3>' +
      '<p class="groups-sub">Group accounts into one provider \u2014 when one account nears its limit, the next serves automatically.<span class="groups-more"> A group serves only its allowed models.</span></p>' +
      '</div>' +
      '</div>' +
      '<button class="btn btn-secondary" id="grp-add"><span>' + icon('plus', 15) + '</span> New group</button>' +
      '</div>';
    if (!groups.length) {
      html += '<div class="groups-empty">' +
        '<div class="groups-empty-icon">' + icon('layers', 22) + '</div>' +
        '<div><strong>No provider groups yet</strong>' +
        '<p>Create a group to pool accounts \u2014 e.g. all your Command Code keys for DeepSeek \u2014 and pick it once for a model type instead of managing each account.</p></div>' +
        '</div>';
    } else {
      html += '<div class="group-list">';
      groups.forEach(function (g) {
        html += groupRow(g, d);
      });
      html += '</div>';
    }
    html += '</div>';

    if (!accounts.length && !groups.length) {
      return html + '<div class="empty-state"><div class="empty-icon">' + icon('users', 28) + '</div>' +
        '<h3>No providers yet</h3>' +
        '<p>Add your first OpenCode Go or Command Code key, or a provider group. Accounts are probed and validated before they can serve traffic.</p>' +
        '<div class="empty-actions">' + RESTORE_BUTTON + '</div></div>';
    }
    if (groups.length) {
      html += '<div class="section-divider"><h3>Provider accounts</h3>' +
        '<p class="groups-sub">Individual subscriptions \u2014 not part of a group</p></div>';
    }
    html += '<div class="account-list" data-role="account-list">';
    var individuals = ungroupedAccounts(d);
    individuals.forEach(function (a, i) {
      html += accountRow(a, i, preferred);
    });
    html += '</div>';
    return html;
  }

  // groupRow renders one provider group row: name, member count, model
  // allow-list, status chips and explicit labeled actions (edit / toggle /
  // delete) so the group is clearly manageable.
  function groupRow(g, d) {
    var chips = '';
    if (!g.enabled) chips += '<span class="chip chip-grey">disabled</span>';
    else if (g.paused) chips += '<span class="chip chip-amber">paused</span>';
    var memberNames = (g.accounts || []).map(function (id) {
      var a = state.accountById(id);
      return a ? a.name : id;
    });
    var modelLabel = (g.models && g.models.length)
      ? g.models.map(function (m) { return bareModel(m); }).join(', ')
      : 'all models';
    var statusCls = !g.enabled ? 'group-state off' : g.paused ? 'group-state paused' : 'group-state on';
    return '<div class="group-row" data-id="' + escapeHtml(g.id) + '">' +
      '<span class="group-icon">' + icon('layers', 18) + '</span>' +
      '<div class="ar-main">' +
      '<div class="ar-title">' + escapeHtml(g.name) + ' ' + chips +
      ' <span class="chip chip-teal">' + escapeHtml(String((g.accounts || []).length)) + ' acct' + ((g.accounts || []).length === 1 ? '' : 's') + '</span></div>' +
      '<div class="ar-sub"><span class="muted">members:</span> ' + escapeHtml(memberNames.join(', ') || '\u2014') + '</div>' +
      '<div class="ar-sub muted">' + (g.models && g.models.length
        ? '<span class="muted">models:</span> ' + escapeHtml(modelLabel)
        : '<span class="muted">models:</span> all models (unrestricted)') + '</div>' +
      '</div>' +
      '<div class="ar-actions">' +
      '<span class="' + statusCls + '">' + (g.enabled ? (g.paused ? 'paused' : 'active') : 'disabled') + '</span>' +
      '<button class="btn btn-ghost btn-sm" data-action="grp-edit" data-id="' + escapeHtml(g.id) + '" title="Edit group">' + icon('edit', 14) + ' Edit</button>' +
      '<button class="btn btn-ghost btn-sm" data-action="grp-toggle" data-id="' + escapeHtml(g.id) + '" title="' + (g.enabled ? 'Disable group' : 'Enable group') + '">' + icon(g.enabled ? 'pause' : 'play', 14) + ' ' + (g.enabled ? 'Disable' : 'Enable') + '</button>' +
      '<button class="btn btn-ghost btn-sm danger" data-action="grp-delete" data-id="' + escapeHtml(g.id) + '" title="Delete group">' + icon('trash', 14) + ' Delete</button>' +
      '</div></div>';
  }

  // openGroupDialog creates or edits a provider group. The dialog shows a
  // live summary ("this group will act as one provider for X") so the
  // purpose is explicit, plus member/model pickers with clear labels.
  //
  // It always re-fetches /api/state on open so a freshly created account is
  // immediately selectable (the account wizard's refreshQuiet is
  // fire-and-forget and can land after the dialog opened with stale data).
  function openGroupDialog(grp, d) {
    var editing = !!grp;
    var st = {
      name: grp ? grp.name : '',
      accounts: (grp && grp.accounts) ? grp.accounts.slice() : [],
      models: (grp && grp.models) ? grp.models.slice() : [],
      enabled: grp ? !!grp.enabled : true,
      // Preserve the per-group pause across edits — the PUT replaces the
      // whole group, so an omitted field would silently un-pause it.
      paused: grp ? !!grp.paused : false
    };

    var holder = document.createElement('div');
    holder.className = 'rule-dialog grp-dialog';
    holder.innerHTML = '<div class="dlg-empty">' + icon('bolt', 16) + ' Loading accounts\u2026</div>';
    var dlg = openModal(editing ? 'Edit provider group' : 'New provider group', holder, { width: '640px' });

    // Fetch the freshest state (accounts may have just been added).
    state.refresh().then(function (fresh) {
      var d2 = fresh || state.data;
      var accs = (d2 && d2.accounts) || [];
      if (editing) {
        // Keep member accounts that may no longer be in state (defensive).
        st.accounts.forEach(function (id) {
          if (!accs.some(function (a) { return a.id === id; })) {
            accs = accs.concat([{ id: id, name: id, provider: '' }]);
          }
        });
      }
      buildDialog(accs, groupModelChoices(d2));
    }).catch(function () {
      buildDialog((d && d.accounts) || [], groupModelChoices(d));
    });

    function buildDialog(accs, models) {

    function summaryHtml() {
      var members = st.accounts.map(function (id) {
        var a = state.accountById(id);
        return a ? a.name : id;
      });
      var modelTxt = st.models.length
        ? st.models.map(function (m) { return bareModel(m); }).join(', ')
        : 'all models (unrestricted)';
      return '<div class="grp-summary">' +
        '<div class="grp-summary-icon">' + icon('layers', 18) + '</div>' +
        '<div class="grp-summary-body">' +
        '<div class="grp-summary-title">' + (st.name ? escapeHtml(st.name) : 'Unnamed group') + '</div>' +
        '<div class="grp-summary-line"><span class="muted">members:</span> ' +
        escapeHtml(members.join(', ') || 'none selected') + '</div>' +
        '<div class="grp-summary-line"><span class="muted">serves:</span> ' +
        escapeHtml(modelTxt) + '</div>' +
        '<div class="grp-summary-note">' +
        (st.accounts.length > 1
          ? 'When one account nears its limit, the next member serves automatically (failover pool).'
          : 'With one member, this group behaves like that single account but stays ready for more.') +
        '</div>' +
        '</div></div>';
    }

    function captureName() {
      var inp = $('#grp-name', holder);
      if (inp) st.name = inp.value;
    }

    function render() {
      captureName();
      var html = summaryHtml() +
        '<div class="field"><label class="field-label">Group name</label>' +
        '<input type="text" class="field-input" id="grp-name" placeholder="e.g. DeepSeek pool, Backup keys" value="' + escapeHtml(st.name) + '"></div>' +
        '<div class="field"><label class="field-label">Member accounts <span class="muted">(checked, top = preferred \u2014 failover order)</span></label>' +
        '<div class="chain-list" id="grp-accounts">' +
        (accs || []).map(function (a) {
          var on = st.accounts.indexOf(a.id) >= 0;
          return '<div class="chain-row' + (on ? ' checked' : '') + '" data-id="' + escapeHtml(a.id) + '">' +
            '<label class="chain-check"><input type="checkbox" data-id="' + escapeHtml(a.id) + '"' + (on ? ' checked' : '') + '><span></span></label>' +
            '<span class="chain-name">' + escapeHtml(a.name) + ' <span class="muted">[' + escapeHtml(a.provider || 'opencode') + ']</span></span>' +
            '<span class="chain-actions">' +
            '<button class="icon-btn chain-up" data-id="' + escapeHtml(a.id) + '" title="Move up (higher priority)">' + icon('chevron-up', 14) + '</button>' +
            '<button class="icon-btn chain-down" data-id="' + escapeHtml(a.id) + '" title="Move down (lower priority)">' + icon('chevron-down', 14) + '</button>' +
            '</span></div>';
        }).join('') + '</div></div>' +
        '<div class="field"><label class="field-label">Models this group may serve <span class="muted">(empty = all models)</span></label>' +
        '<div class="chain-list" id="grp-models">' +
        ((models && models.length) ? models.map(function (m) {
          var on = hasModel(st.models, m);
          return '<div class="chain-row' + (on ? ' checked' : '') + '" data-id="' + escapeHtml(m) + '">' +
            '<label class="chain-check"><input type="checkbox" data-id="' + escapeHtml(m) + '"' + (on ? ' checked' : '') + '><span></span></label>' +
            '<span class="chain-name">' + escapeHtml(m) + '</span></div>';
        }).join('') : '<div class="chain-empty">No models available \u2014 the upstream catalog is unreachable. You can still save the group (it will serve any model) or retry later.</div>') +
        '</div>' +
        '<p class="wiz-hint">Leave empty to let this group serve any model. When models are checked, the group serves ONLY those models \u2014 pick the model type this group is for.</p></div>';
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
      save.textContent = editing ? 'Save changes' : 'Create group';
      save.disabled = st.accounts.length === 0;
      save.addEventListener('click', function () {
        var name = ($('#grp-name').value || '').trim();
        if (!name) { toast('Group name is required', 'error'); return; }
        if (!st.accounts.length) { toast('Pick at least one member account', 'error'); return; }
        var payload = { id: grp ? grp.id : undefined, name: name, accounts: st.accounts, models: st.models, enabled: st.enabled, paused: st.paused };
        var req = editing ? api.put('/api/groups', payload) : api.post('/api/groups', payload);
        req.then(function () {
          dlg.close();
          state.refreshQuiet();
          toast(editing ? 'Group updated' : 'Group created', 'success');
        }).catch(function (err) {
          toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
        });
      });
      footer.appendChild(save);

      var oldFooter = $('.modal-footer', dlg.body);
      if (oldFooter) oldFooter.remove();
      dlg.body.appendChild(footer);

      $$('#grp-accounts .chain-check input', holder).forEach(function (cb) {
        cb.addEventListener('change', function () {
          var id = cb.getAttribute('data-id');
          if (cb.checked) { if (st.accounts.indexOf(id) < 0) st.accounts.push(id); }
          else st.accounts = st.accounts.filter(function (x) { return x !== id; });
          render();
        });
      });
      $$('#grp-accounts .chain-up', holder).forEach(function (btn) {
        btn.addEventListener('click', function () {
          var id = btn.getAttribute('data-id');
          var i = st.accounts.indexOf(id);
          if (i <= 0) return;
          var t = st.accounts[i - 1];
          st.accounts[i - 1] = id;
          st.accounts[i] = t;
          render();
        });
      });
      $$('#grp-accounts .chain-down', holder).forEach(function (btn) {
        btn.addEventListener('click', function () {
          var id = btn.getAttribute('data-id');
          var i = st.accounts.indexOf(id);
          if (i < 0 || i >= st.accounts.length - 1) return;
          var t = st.accounts[i + 1];
          st.accounts[i + 1] = id;
          st.accounts[i] = t;
          render();
        });
      });
      $$('#grp-models .chain-check input', holder).forEach(function (cb) {
        cb.addEventListener('change', function () {
          var m = cb.getAttribute('data-id');
          if (cb.checked) { if (!hasModel(st.models, m)) st.models.push(m); }
          else st.models = removeModel(st.models, m);
          render();
        });
      });
    }

    render();
    } // end buildDialog
  }

  // --- Open-Design tracked usage + on-demand AMR limit probe (UI-only) ---
  // amrProbe holds the last probe outcome per account id:
  //   { state: 'loading' | 'done' | 'error', data?, message? }
  // It is deliberately not part of the app snapshot — the probe is an
  // on-demand admin action (POST /api/accounts/{id}/amr-probe), never polled.
  var amrProbe = {};

  // fmtProbeTime renders an RFC3339 reset timestamp as HH:MM:SSZ.
  function fmtProbeTime(s) {
    var d = new Date(s);
    if (!isFinite(d.getTime())) return String(s);
    function p2(x) { return (x < 10 ? '0' : '') + x; }
    return p2(d.getUTCHours()) + ':' + p2(d.getUTCMinutes()) + ':' + p2(d.getUTCSeconds()) + 'Z';
  }

  // localUsageLine renders the LOCAL tracked usage row for an open-design
  // account ("5h · N req · T tok — 7d · … — 30d · …"). These numbers are
  // counted by GoProxy from its own proxied traffic — not upstream quota. It
  // is hidden once a control-plane reading is available: the gauges above then
  // show the real Coding Plan allowance.
  function localUsageLine(a) {
    if (a.provider !== 'open-design' || !a.localUsage) return '';
    if (a.quota && a.quota.control && !a.quota.unsupported) return '';
    var lu = a.localUsage;
    function win(w) {
      w = w || {};
      return (w.requests || 0) + ' req \u00b7 ' + FMT.compact(w.totalTokens || 0) + ' tok';
    }
    return '<div class="ar-sub ar-tracked" title="Locally tracked usage \u2014 counted by GoProxy from proxied traffic, not an upstream quota">' +
      '<span class="tracked-label">Tracked</span>' +
      '<span>5h \u00b7 ' + escapeHtml(win(lu.window5h)) + '</span>' +
      '<span class="muted">\u2014</span>' +
      '<span>7d \u00b7 ' + escapeHtml(win(lu.window7d)) + '</span>' +
      '<span class="muted">\u2014</span>' +
      '<span>30d \u00b7 ' + escapeHtml(win(lu.window30d)) + '</span>' +
      '</div>';
  }

  // controlPlanLine renders the Open-Design control-plane detail: tier, USD
  // balance, and the raw credit windows. Percent gauges come from a.quota;
  // this line carries the numbers the vendor actually reports (credits are not
  // USD, so they are not turned into a dollar estimate).
  function controlPlanLine(a) {
    if (a.provider !== 'open-design' || !a.quota) return '';
    var c = a.quota.control;
    if (!c) return '';
    var bits = [];
    if (a.quota.unsupported) {
      bits.push('usage unsupported');
    } else {
      if (c.tier) bits.push('plan ' + c.tier);
      if (c.hasBalance) bits.push('balance ' + FMT.money(c.balanceUsd || 0));
    }
    // Credits are not shown on the card; the exact numbers are in the tooltip.
    var tip = 'Open-Design control plane: read with the control key; counts for the switch threshold';
    (c.windows || []).forEach(function (w) {
      if (!w) return;
      var label = w.name || (w.durationSeconds === 18000 ? '5h' : (w.durationSeconds === 604800 ? '7d' : 'window'));
      tip += '\n' + label + ': ' + FMT.compact(w.usedCredits || 0) + ' of ' + FMT.compact(w.limitCredits || 0) + ' credits';
    });
    if (!bits.length && !c.note) return '';
    var label = a.quotaAdvisory ? 'Control' : 'Usage';
    var note = c.note ? '<span class="muted">' + escapeHtml(c.note) + '</span>' : '';
    return '<div class="ar-sub ar-control" title="' + escapeHtml(tip) + '">' +
      '<span class="tracked-label">' + label + '</span>' +
      (bits.length ? '<span>' + escapeHtml(bits.join(' \u00b7 ')) + '</span>' : '') +
      note + '</div>';
  }

  // signInForUsage runs the Open-Design device sign-in from the UI (the
  // equivalent of scripts/open-design-login.sh): the daemon starts it and
  // returns the approval page, which opens in a new tab; the daemon polls
  // for the approval itself and stores the control key on the account. The
  // dialog only shows progress, so closing it loses nothing.
  function signInForUsage(acct) {
    var path = '/api/accounts/' + encodeURIComponent(acct.id) + '/od-login';
    // Open the tab inside the click so popup blockers allow it; it is pointed
    // at the approval page once the daemon returns it.
    var win = null;
    try {
      win = window.open('', '_blank');
      if (win) {
        win.opener = null;
        win.document.title = 'Open-Design sign-in';
        win.document.body.textContent = 'Starting the Open-Design sign-in\u2026';
      }
    } catch (e) { win = null; }

    var body = document.createElement('div');
    body.className = 'od-login';
    var timer = null;
    var modal = openModal('Sign in to Open-Design for usage', body, {
      actions: [{ label: 'Close', onClick: function () { stop(); } }]
    });
    function stop() { if (timer) { clearTimeout(timer); timer = null; } }
    function alive() { return document.body.contains(modal.overlay); }

    function safeURL(u) { return typeof u === 'string' && /^https:\/\//.test(u) ? u : ''; }

    function render(st, errMsg) {
      var html = '<p>Account <strong>' + escapeHtml(acct.name) + '</strong> needs an Open-Design control key to show its Coding Plan usage.</p>';
      var url = safeURL(st && st.activationUrl);
      if (st && st.state === 'pending') {
        html += '<ol class="od-steps"><li>Approve the sign-in on the Open-Design page' +
          (win ? ' (opened in a new tab)' : '') + '.</li>';
        if (st.userCode) html += '<li>Check that it shows the code <code class="od-code">' + escapeHtml(st.userCode) + '</code>.</li>';
        html += '</ol>';
        if (url) {
          html += '<p><a class="btn btn-primary" href="' + escapeHtml(url) + '" target="_blank" rel="noopener noreferrer">Open approval page</a> ' +
            '<button class="btn btn-ghost btn-sm" data-od="copy">' + icon('copy', 14) + ' Copy link</button></p>';
        }
        html += '<p class="muted od-status">Waiting for approval\u2026 GoProxy saves the key automatically.</p>';
      } else if (st && st.state === 'approved') {
        html += '<p class="od-ok">' + icon('check', 16) + ' Approved. Control key saved' +
          (st.controlKeyMasked ? ' (<code>' + escapeHtml(st.controlKeyMasked) + '</code>)' : '') + '; usage will appear shortly.</p>';
      } else if (st && st.state) {
        html += '<p class="err">' + escapeHtml(st.message || ('Sign-in ' + st.state)) + '</p>' +
          '<p><button class="btn btn-primary btn-sm" data-od="retry">Try again</button></p>';
      } else if (errMsg) {
        html += '<p class="err">' + escapeHtml(errMsg) + '</p>';
      } else {
        html += '<p class="muted">Starting the sign-in\u2026</p>';
      }
      body.innerHTML = html;
      var copy = body.querySelector('[data-od="copy"]');
      if (copy && url) copy.addEventListener('click', function () {
        (navigator.clipboard ? navigator.clipboard.writeText(url) : Promise.reject())
          .then(function () { toast('Link copied', 'success'); })
          .catch(function () { toast('Copy failed', 'error'); });
      });
      var retry = body.querySelector('[data-od="retry"]');
      if (retry) retry.addEventListener('click', function () { modal.close(); signInForUsage(acct); });
    }

    function poll() {
      if (!alive()) { stop(); return; }
      api.get(path, { quiet: true }).then(function (st) {
        if (!alive()) return;
        render(st);
        if (st.state === 'pending') timer = setTimeout(poll, 2000);
        else if (st.state === 'approved') {
          toast('Open-Design usage key saved for ' + acct.name, 'success');
          state.refreshQuiet();
        }
      }).catch(function () { if (alive()) timer = setTimeout(poll, 4000); });
    }

    render(null);
    api.post(path, null, { quiet: true }).then(function (st) {
      var url = safeURL(st && st.activationUrl);
      if (win) {
        if (url) { try { win.location.href = url; } catch (e) {} } else { try { win.close(); } catch (e) {} win = null; }
      }
      render(st);
      if (st.state === 'pending') timer = setTimeout(poll, 2000);
    }).catch(function (err) {
      if (win) { try { win.close(); } catch (e) {} win = null; }
      render(null, 'Could not start the sign-in: ' + ((err && err.data && err.data.error) || 'error'));
    });
  }

  // probeLine renders the last amr-probe outcome inline on the card, e.g.
  // "Concurrency 11/10 · resets 16:16:30Z · tier go · models 12/39".
  function probeLine(a) {
    var p = amrProbe[a.id];
    if (a.provider !== 'open-design' || !p) return '';
    if (p.state === 'loading') {
      return '<div class="ar-sub ar-probe"><span class="tracked-label">Probe</span>' +
        '<span class="muted">probing limits\u2026</span></div>';
    }
    if (p.state === 'error') {
      return '<div class="ar-sub ar-probe"><span class="tracked-label tracked-err">Probe</span>' +
        '<span class="err">' + escapeHtml(p.message || 'probe failed') + '</span></div>';
    }
    var d = p.data || {};
    var bits = [];
    if (d.concurrencyLimit > 0) {
      bits.push('Concurrency ' + (d.concurrencyUsed || 0) + '/' + d.concurrencyLimit);
      if (d.concurrencyResetsAt) bits.push('resets ' + fmtProbeTime(d.concurrencyResetsAt));
    } else if (d.note) {
      bits.push(d.note);
    }
    if (d.tier) bits.push('tier ' + d.tier);
    if (d.modelsTotal > 0) bits.push('models ' + (d.modelsEnabled || 0) + '/' + d.modelsTotal);
    if (d.probeRequests) bits.push(d.okCount + ' ok \u00b7 ' + d.limitedCount + ' limited');
    if (!bits.length) bits.push('no data');
    return '<div class="ar-sub ar-probe"><span class="tracked-label">Probe</span>' +
      '<span>' + escapeHtml(bits.join(' \u00b7 ')) + '</span></div>';
  }

  // runAMRProbe POSTs the on-demand AMR limit probe and re-renders the row
  // with the outcome (loading → result/error). Results live in amrProbe, so
  // later re-renders keep them visible.
  function runAMRProbe(acct) {
    amrProbe[acct.id] = { state: 'loading' };
    renderView(false);
    api.post('/api/accounts/' + encodeURIComponent(acct.id) + '/amr-probe').then(function (res) {
      amrProbe[acct.id] = { state: 'done', data: res || {} };
      renderView(false);
      toast('Limit probe complete: ' + acct.name, 'success');
    }).catch(function (err) {
      var msg = (err && err.data && err.data.error) || (err && err.message) || 'probe failed';
      amrProbe[acct.id] = { state: 'error', message: msg };
      renderView(false);
      toast('Limit probe failed: ' + msg, 'error');
    });
  }

  function accountRow(a, i, preferredId) {
    var chips = '';
    if (a.provider === 'commandcode') {
      chips += '<span class="chip chip-indigo chip-badge">command</span>';
    } else if (a.provider === 'open-design') {
      chips += '<span class="chip chip-grey chip-badge">open-design</span>';
      if (a.quotaAdvisory && a.quota && !a.quota.unsupported) {
        chips += '<span class="chip chip-amber chip-badge" title="Quota read on the control plane with the control key; it counts for the switch threshold">control quota</span>';
      }
    }
    if (preferredId && preferredId === a.id) {
      chips += '<span class="chip chip-green chip-state">preferred</span>';
    }
    var st = accountStatus(a);
    if (st === 'rate-limited') chips += '<span class="chip chip-red chip-state">rate-limited</span>';
    else if (st === 'no api access') chips += '<span class="chip chip-amber chip-state">no api access</span>';
    // VPN chip: global mode → all accounts show VPN status; legacy per-account mode → only a.vpn.enabled.
    var gvOn = !!(state.data && state.data.settings && state.data.settings.globalVpn && state.data.settings.globalVpn.enabled);
    if (gvOn || (a.vpn && a.vpn.enabled)) {
      var vs = (state.vpnFor ? state.vpnFor(a.id) : null) || (state.data && state.data.vpn ? state.data.vpn[a.id] : null);
      var egress = vs ? (vs.egressIp || vs.egressIP || '') : '';
      var errMsg = vs ? (vs.error || '') : '';
      if (errMsg) chips += '<span class="chip chip-red chip-badge" title="' + escapeHtml(errMsg) + '">VPN: error</span>';
      else if (egress) chips += '<span class="chip chip-teal chip-badge" title="' + escapeHtml(egress) + '">VPN: ' + escapeHtml(egress) + '</span>';
      else if (vs && vs.connected) chips += '<span class="chip chip-green chip-badge">VPN: connected</span>';
      else if (vs && vs.enabled) chips += '<span class="chip chip-amber chip-badge">VPN: connecting\u2026</span>';
      else chips += '<span class="chip chip-teal chip-badge">VPN</span>';
    }

    var labels = '';
    if (!a.enabled) labels += '<span class="dt-sub muted">paused</span>';
    if (a.invalid) labels += '<span class="dt-sub err">invalid key</span>';
    if (a.noApiAccess) labels += '<span class="dt-sub err">no API access (Go plan)</span>';

    // When global VPN is enabled, per-account VPN controls are hidden
    // (tunnel is managed centrally). Keep one shield to inspect egress.
    var showPerAccountVpn = !gvOn;
    return '<div class="account-row" draggable="true" data-id="' + escapeHtml(a.id) + '" data-i="' + i + '">' +
      '<span class="drag-handle">' + icon('drag', 18) + '</span>' +
      '<div class="ar-main">' +
      '<div class="ar-title"><span class="ar-name">' + escapeHtml(a.name) + '</span> ' + chips + '<span class="ar-break" aria-hidden="true"></span></div>' +
      '<div class="ar-sub"><span class="mono">' + escapeHtml(a.keyMasked || '') + '</span> ' + labels + '</div>' +
      controlPlanLine(a) + localUsageLine(a) + probeLine(a) +
      '</div>' +
      '<div class="ar-actions">' +
      (showPerAccountVpn ? '<button class="icon-btn" data-action="vpn" data-id="' + escapeHtml(a.id) + '" title="VPN config" aria-label="VPN config">' + icon('shield', 16) + '</button>' : '<button class="icon-btn" data-action="vpn" data-id="' + escapeHtml(a.id) + '" title="Global VPN egress" aria-label="Global VPN egress">' + icon('shield', 16) + '</button>') +
      '<button class="icon-btn" data-action="reveal" data-id="' + escapeHtml(a.id) + '" title="Reveal key" aria-label="Reveal key">' + icon('eye', 16) + '</button>' +
      '<div class="kebab-wrap">' +
      '<button class="icon-btn kebab-btn" data-action="kebab" data-id="' + escapeHtml(a.id) + '" aria-label="Account menu">' + icon('dots', 16) + '</button>' +
      '<div class="kebab-menu" hidden>' +
      '<button class="kebab-item" data-action="move-up" data-id="' + escapeHtml(a.id) + '" title="Move up (higher priority)">' + icon('chevron-up', 14) + ' Move up</button>' +
      '<button class="kebab-item" data-action="move-down" data-id="' + escapeHtml(a.id) + '" title="Move down (lower priority)">' + icon('chevron-down', 14) + ' Move down</button>' +
      '<button class="kebab-item" data-action="vpn">' + icon('shield', 14) + ' VPN</button>' +
      '<button class="kebab-item" data-action="edit">' + icon('edit', 14) + ' Edit</button>' +
      (a.provider === 'open-design' ? '<button class="kebab-item" data-action="probe">' + icon('bolt', 14) + ' Probe limits</button>' : '') +
      (a.provider === 'open-design' ? '<button class="kebab-item" data-action="od-login">' + icon('chart', 14) + ' Sign in for usage\u2026</button>' : '') +
      '<button class="kebab-item" data-action="pause">' + icon(a.enabled ? 'pause' : 'play', 14) + ' ' + (a.enabled ? 'Pause' : 'Resume') + '</button>' +
      '<button class="kebab-item kebab-danger" data-action="delete">' + icon('trash', 14) + ' Delete</button>' +
      '</div></div>' +
      '</div></div>';
  }

  // wireProvidersPane binds drag-and-drop, reveal, kebab + wizard triggers.
  // Click actions use delegation (bound once on the list container), so rows
  // replaced by the live patcher keep working without re-wiring.
  var providerDragId = null;

  // bindRowDrag attaches the drag-and-drop handlers to one account row. Used
  // both at render time and when the live patcher replaces a row.
  function bindRowDrag(row, list) {
    row.addEventListener('dragstart', function (e) {
      providerDragId = row.getAttribute('data-id');
      row.classList.add('dragging');
      e.dataTransfer.effectAllowed = 'move';
      e.dataTransfer.setData('text/plain', providerDragId);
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
      if (!providerDragId) return;
      var rows = $$('.account-row', list);
      var from = rows.map(function (r) { return r.getAttribute('data-id'); }).indexOf(providerDragId);
      var to = rows.indexOf(row);
      if (from < 0 || to < 0 || from === to) return;
      // Visible rows hold only ungrouped accounts — reorder them, then merge
      // back into the full priority order (grouped accounts keep their
      // positions). SetOrder requires every account id exactly once.
      var visible = rows.map(function (r) { return r.getAttribute('data-id'); });
      visible.splice(to, 1);
      visible.splice(from, 0, providerDragId);
      saveVisibleOrder(visible, 'Priority order saved');
    });
  }

  // saveVisibleOrder saves the priority order. visible lists the ungrouped
  // accounts in their new order; grouped accounts keep their positions.
  // SetOrder requires every account id exactly once. The list keeps its
  // scroll position across the redraw.
  function saveVisibleOrder(visible, okText) {
    var inVisible = {};
    visible.forEach(function (id) { inVisible[id] = true; });
    var vi = 0;
    var order = ((state.data && state.data.accounts) || []).map(function (a) {
      return inVisible[a.id] ? visible[vi++] : a.id;
    });
    var keep = viewEl.scrollTop;
    return api.put('/api/accounts/order', { order: order }).then(function () {
      toast(okText, 'success');
      return state.refreshQuiet();
    }, function (e) {
      toast('Reorder failed: ' + ((e && e.data && e.data.error) || 'error'), 'error');
    }).then(function () {
      if (CURRENT_VIEW === 'accounts') viewEl.scrollTop = keep;
    });
  }

  // moveAccountRow moves one ungrouped account up (dir -1) or down (dir 1)
  // by one place. It is the touch way to reorder, next to the drag handle,
  // and uses the same save as a drop.
  function moveAccountRow(id, dir) {
    var list = $('[data-role="account-list"]', viewEl);
    closeKebabs();
    if (!list) return;
    var visible = $$('.account-row', list).map(function (r) { return r.getAttribute('data-id'); });
    var from = visible.indexOf(id), to = from + dir;
    if (from < 0 || to < 0 || to >= visible.length) return;
    visible.splice(from, 1);
    visible.splice(to, 0, id);
    saveVisibleOrder(visible, 'Moved to place ' + (to + 1) + ' of ' + visible.length);
  }

  // syncMoveButtons disables "Move up" on the first row and "Move down" on
  // the last one. Run after every render or row swap of the providers list.
  function syncMoveButtons(list) {
    var rows = $$('.account-row', list);
    rows.forEach(function (r, i) {
      var up = r.querySelector('[data-action="move-up"]');
      var down = r.querySelector('[data-action="move-down"]');
      if (up) up.disabled = i === 0;
      if (down) down.disabled = i === rows.length - 1;
    });
  }

  function wireProvidersPane() {
    var add = $('#acct-add');
    if (add) add.addEventListener('click', function () { openAccountWizard(null); });

    var list = $('[data-role="account-list"]');
    if (list) {
      $$('.account-row', list).forEach(function (row) { bindRowDrag(row, list); });
      syncMoveButtons(list);
    }

    // Group row actions (delegated on the groups section — explicit buttons).
    var groupsSection = $('.groups-section', viewEl);
    if (groupsSection) {
      var grpAddBtn = $('#grp-add');
      if (grpAddBtn) grpAddBtn.addEventListener('click', function () { openGroupDialog(null, state.data); });
      groupsSection.addEventListener('click', function (e) {
        var btn = e.target.closest('[data-action]');
        if (!btn) return;
        var id = btn.getAttribute('data-id');
        var action = btn.getAttribute('data-action');
        var grp = state.groupById(id);
        if (!grp) return;
        if (action === 'grp-toggle') {
          var next = !grp.enabled;
          api.put('/api/groups', { id: grp.id, name: grp.name, accounts: grp.accounts || [], models: grp.models || [], enabled: next, paused: !!grp.paused }).then(function () {
            state.refreshQuiet();
            toast(next ? 'Group enabled' : 'Group disabled', 'success');
          }).catch(function (err) {
            toast('Update failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        } else if (action === 'grp-edit') openGroupDialog(grp, state.data);
        else if (action === 'grp-delete') {
          confirmDialog('Delete group "' + grp.name + '"? Its accounts stay as individual providers.', {
            title: 'Delete group?', confirmLabel: 'Delete', danger: true
          }).then(function (ok) {
            if (!ok) return;
            api.del('/api/groups/' + encodeURIComponent(grp.id)).then(function () {
              state.refreshQuiet();
              toast('Group deleted', 'success');
            }).catch(function (err) {
              toast('Delete failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
            });
          });
        }
      });
    }

    if (!list) return;

    // Row buttons and menu items, delegated: a live update replaces single
    // rows (patchAccounts), and listeners on the items would go with them.
    list.addEventListener('click', function (e) {
      var btn = e.target.closest('[data-action]');
      var row = btn && btn.closest('.account-row');
      if (!row) return;
      var action = btn.getAttribute('data-action');
      var acct = state.accountById(row.getAttribute('data-id'));
      if (!acct) return;
      if (btn.classList.contains('kebab-item')) closeKebabs();
      if (action === 'vpn') openAccountVPNConfig(acct);
      else if (action === 'reveal') revealKey(acct);
      else if (action === 'kebab') toggleKebab(btn);
      else if (action === 'move-up') moveAccountRow(acct.id, -1);
      else if (action === 'move-down') moveAccountRow(acct.id, 1);
      else if (action === 'edit') openAccountWizard(acct);
      else if (action === 'probe') runAMRProbe(acct);
      else if (action === 'od-login') signInForUsage(acct);
      else if (action === 'pause') {
        api.put('/api/accounts', { id: acct.id, enabled: !acct.enabled }).then(function () {
          state.refreshQuiet();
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
            state.refreshQuiet();
            toast('Account deleted', 'success');
          }).catch(function (err) {
            toast('Delete failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          });
        });
      }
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
    if (!menu) return;
    menu.hidden = open;
    menu.classList.remove('kebab-up');
    if (open) return;
    // Near the end of the page it opens upwards, so it is not cut off.
    var bar = $('#tabbar'), barTop = bar ? bar.getBoundingClientRect().top : 0; // 0: not shown
    var end = Math.min(viewEl.getBoundingClientRect().bottom, barTop || Infinity);
    var r = menu.getBoundingClientRect();
    if (r.bottom <= end) return;
    if (btn.getBoundingClientRect().top - r.height > viewEl.getBoundingClientRect().top) menu.classList.add('kebab-up');
    else menu.scrollIntoView({ block: 'nearest' }); // no room above either (small phones)
  }

  // vpnCountries is NordVPN's country list ([{code, name, servers}]), loaded
  // once from /api/vpn/countries for the Global VPN's exit country.
  var vpnCountries = null;
  var vpnCountriesLoading = false;

  // vpnCountryOptions is the <option>s of the exit country: Any, then the
  // list (or just the saved code while it loads).
  function vpnCountryOptions(sel) {
    var html = '<option value=""' + (sel ? '' : ' selected') + '>Any (NordVPN recommends)</option>';
    var seen = false;
    (vpnCountries || []).forEach(function (c) {
      if (c.code === sel) seen = true;
      html += '<option value="' + escapeHtml(c.code) + '"' + (c.code === sel ? ' selected' : '') + '>' +
        escapeHtml(c.name) + ' (' + Number(c.servers || 0) + ' servers)</option>';
    });
    if (sel && !seen) html += '<option value="' + escapeHtml(sel) + '" selected>' + escapeHtml(sel) + '</option>';
    return html;
  }

  // vpnCountryName is the name of a saved exit country ("any country" for "").
  function vpnCountryName(code) {
    if (!code) return 'any country';
    for (var i = 0; i < (vpnCountries || []).length; i++) if (vpnCountries[i].code === code) return vpnCountries[i].name;
    return code;
  }

  // ------------------------------------------------------------------
  // Per-account VPN config modal (T6 — file picker via FileReader).
  // Global VPN mode hijacks this: when globalVpn.enabled, the modal is
  // read-only and explains that VPN is managed globally.
  // ------------------------------------------------------------------
  function openAccountVPNConfig(acct) {
    var gv = (state.data && state.data.settings && state.data.settings.globalVpn) || null;
    if (gv && gv.enabled) {
      var note = document.createElement('div');
      note.innerHTML = '<p class="confirm-text">VPN is managed globally. Disable Global VPN in Settings to configure per-account VPN.</p>' +
        '<div class="setting-note muted mt-8">Global: ' + escapeHtml(gv.authUser || '') + ' \u00b7 exit in ' + escapeHtml(vpnCountryName(gv.country || '')) + ' \u00b7 ' + (gv.hasAuth ? 'credentials saved' : 'no credentials') + '</div>' +
        (function () {
          var vs2 = (state.vpnFor ? state.vpnFor(acct.id) : null) || (state.data && state.data.vpn ? state.data.vpn[acct.id] : null);
          if (!vs2) return '';
          if (vs2.error) return '<div class="field-error">' + escapeHtml(vs2.error) + '</div>';
          var e = vs2.egressIp || vs2.egressIP || '';
          if (e) return '<div class="setting-note">Egress: <span class="badge badge-teal">' + escapeHtml(e) + '</span></div>';
          if (vs2.connected) return '<div class="setting-note"><span class="badge badge-green">connected</span></div>';
          if (vs2.enabled) return '<div class="setting-note"><span class="badge badge-amber">connecting\u2026</span></div>';
          return '';
        }());
      openModal('VPN \u2014 ' + acct.name, note, { width: '480px' });
      return;
    }
    var vpn = acct.vpn || { enabled: false };
    var ovpnText = null; // non-null when user picked a new file
    var holder = document.createElement('div');
    var vs = (state.vpnFor ? state.vpnFor(acct.id) : null) || (state.data && state.data.vpn ? state.data.vpn[acct.id] : null);
    var statusHtml = (function () {
      if (!vs) return '<span class="muted">disabled</span>';
      if (vs.error) return '<span class="badge badge-red" title="' + escapeHtml(vs.error) + '">error: ' + escapeHtml(String(vs.error).slice(0, 80)) + '</span>';
      var egress = vs.egressIp || vs.egressIP || '';
      if (egress) return '<span class="badge badge-teal">' + escapeHtml(egress) + '</span> <span class="muted">connected</span>';
      if (vs.connected) return '<span class="badge badge-green">connected</span>';
      if (vs.enabled) return '<span class="badge badge-amber">connecting\u2026</span>';
      return '<span class="muted">disabled</span>';
    }());
    var ovpnLabel = (vpn.ovpnSet || vpn.hasOvpn) ? 'configured on core (redacted)' : 'not set';
    holder.innerHTML =
      '<div class="field"><label class="field-label">VPN for ' + escapeHtml(acct.name) + ' — status: ' + statusHtml + '</label></div>' +
      '<div class="field"><label class="field-label">Enabled</label>' +
      '<label class="switch switch-inline"><input type="checkbox" id="vpn-enabled"' + (vpn.enabled ? ' checked' : '') + '><span class="track"></span></label></div>' +
      '<div class="field"><label class="field-label">OVPN file (.ovpn)</label>' +
      '<div class="setting-note muted" id="vpn-ovpn-label">' + escapeHtml(ovpnLabel) + '</div>' +
      '<input type="file" id="vpn-ovpn-file" accept=".ovpn" class="file-input-vpn">' +
      '<div class="setting-note muted" id="vpn-ovpn-picked" hidden></div></div>' +
      '<div class="field"><label class="field-label">Auth user</label>' +
      '<input type="text" class="field-input" id="vpn-auth-user" placeholder="Nord service username" autocomplete="off"></div>' +
      '<div class="field"><label class="field-label">Auth pass</label>' +
      '<input type="password" class="field-input" id="vpn-auth-pass" placeholder="Nord service password" autocomplete="new-password"></div>' +
      '<div class="field-error" id="vpn-error" hidden></div>';

    var dlg = openModal('VPN \u2014 ' + acct.name, holder, { width: '480px' });
    var fileInput = $('#vpn-ovpn-file', holder);
    var pickedNote = $('#vpn-ovpn-picked', holder);
    fileInput.addEventListener('change', function () {
      var f = fileInput.files && fileInput.files[0];
      if (!f) { ovpnText = null; pickedNote.hidden = true; return; }
      if (f.size > 64 * 1024) {
        var e2 = $('#vpn-error', holder); e2.textContent = 'File too large (max 64KB)'; e2.hidden = false;
        fileInput.value = ''; ovpnText = null; pickedNote.hidden = true; return;
      }
      var reader = new FileReader();
      reader.onload = function () {
        ovpnText = String(reader.result || '');
        if (!ovpnText || ovpnText.indexOf('remote ') < 0 && ovpnText.indexOf('remote\t') < 0) {
          var e3 = $('#vpn-error', holder); e3.textContent = 'OVPN must contain a remote directive'; e3.hidden = false;
          ovpnText = null; pickedNote.hidden = true; return;
        }
        pickedNote.textContent = 'Picked: ' + f.name + ' (' + f.size + ' bytes)';
        pickedNote.hidden = false;
        var e4 = $('#vpn-error', holder); e4.hidden = true;
      };
      reader.onerror = function () {
        var e5 = $('#vpn-error', holder); e5.textContent = 'Failed to read file'; e5.hidden = false;
      };
      reader.readAsText(f);
    });

    // Wire Save/Cancel footer.
    var footer = document.createElement('div');
    footer.className = 'modal-footer';
    var cancel = document.createElement('button'); cancel.className = 'btn'; cancel.textContent = 'Cancel';
    cancel.addEventListener('click', dlg.close);
    var saveBtn = document.createElement('button'); saveBtn.className = 'btn btn-primary'; saveBtn.textContent = 'Save';
    footer.appendChild(cancel); footer.appendChild(saveBtn);
    holder.appendChild(footer);
    saveBtn.addEventListener('click', function () {
      var enabled = !!$('#vpn-enabled', holder).checked;
      var authUser = ($('#vpn-auth-user', holder).value || '').trim();
      var authPass = $('#vpn-auth-pass', holder).value || '';
      var errEl = $('#vpn-error', holder);
      errEl.hidden = true;
      if (enabled) {
        var hasExisting = !!(vpn.ovpnSet || vpn.hasOvpn);
        var hasNew = ovpnText != null && String(ovpnText).trim() !== '';
        if (!hasExisting && !hasNew) { errEl.textContent = 'OVPN file is required when VPN is enabled'; errEl.hidden = false; return; }
      }
      var payload = { id: acct.id, vpn: { enabled: enabled } };
      if (ovpnText != null) payload.vpn.ovpn = ovvpnText;
      if (authUser) payload.vpn.authUser = authUser;
      if (authPass) payload.vpn.authPass = authPass;
      // When no new OVPN was picked, omit ovpn so backend preserves the stored value (merge).
      // Auth fields omitted when blank also preserve.
      saveBtn.disabled = true; saveBtn.classList.add('is-loading');
      api.put('/api/accounts', payload).then(function () {
        dlg.close();
        state.refreshQuiet();
        toast('VPN saved: ' + acct.name, 'success');
      }).catch(function (err) {
        var msg = (err && err.data && err.data.error) || (err && err.message) || 'error';
        errEl.textContent = 'Save failed: ' + msg; errEl.hidden = false;
      }).finally(function () {
        saveBtn.disabled = false; saveBtn.classList.remove('is-loading');
      });
    });
  }

  // revealKey shows the raw key (GET /api/state?showKeys=1) or the masked form.
  // The server asks for the admin password again when the last entry is over
  // 10 minutes old; verify-password refreshes that check, then it retries.
  function revealKey(acct) {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
    openModal('API key \u2014 ' + acct.name, holder, { width: '480px' });
    var load = function () {
      api.get('/api/state', { query: { showKeys: 1 }, quiet: true }).then(function (snap) {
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
        if (err && err.status === 401 && err.data && err.data.error === 'password required') {
          mcpAskPassword('Show API key', 'Enter the admin password to show ' + acct.name + '\u2019s key.', function (pw) {
            return api.post('/api/auth/verify-password', { password: pw }, { quiet: true });
          }).then(function () {
            load();
          }).catch(function () {
            holder.innerHTML = '<div class="dlg-empty">Cancelled.</div>';
          });
          return;
        }
        var msg = (err && err.data && err.data.error) || (err && err.message) || 'error';
        holder.innerHTML = '<div class="dlg-empty">Failed to load key: ' + escapeHtml(msg) + '</div>';
      });
    };
    load();
  }

  // ------------------------------------------------------------------
  // Add/Edit account wizard (5 steps with progress dots)
  // ------------------------------------------------------------------
  function openAccountWizard(acct) {
    var isEdit = !!acct;
    var state2 = {
      step: 0,
      kind: 'account', // 'account' | 'group'
      provider: acct ? acct.provider : 'opencode',
      name: acct ? acct.name : '',
      key: '',
      controlKey: '',
      clearControlKey: false,
      groupName: '',
      groupAccounts: [],
      groupModels: [],
      testing: false,
      testResult: null,
      error: null
    };

    var holder = document.createElement('div');
    holder.className = 'wizard';
    var dlg = openModal(isEdit ? 'Edit account' : 'Add provider', holder, { width: '480px' });

    function render() {
      var isGroup = state2.kind === 'group';
      // Step 0 is always the kind selector (Account | Provider group).
      // Account steps: 1=Provider, 2=Name, 3=API key, 4=Test, 5=Save.
      // Group steps: 1=Group name, 2=Members, 3=Models, 4=Save.
      var labels = isGroup
        ? ['Provider type', 'Group name', 'Member accounts', 'Models', 'Save']
        : ['Provider type', 'Provider', 'Name', 'API key', 'Test', 'Save'];
      var dots = '<div class="wizard-dots">' + labels.map(function (l, i) {
        return '<span class="wizard-dot' + (i <= state2.step ? ' active' : '') + '" title="' + escapeHtml(l) + '"></span>';
      }).join('') + '</div>';

      var body = '';
      if (state2.step === 0) {
        // Kind selector — always shown first.
        body = '<div class="wizard-step">' +
          '<label class="field-label">What are you adding?</label>' +
          '<div class="radio-card' + (state2.kind === 'account' ? ' selected' : '') + '" data-kind="account">' +
          '<div class="rc-title">Account</div>' +
          '<div class="rc-sub">A single provider subscription (OpenCode Go or Command Code)</div></div>' +
          '<div class="radio-card' + (state2.kind === 'group' ? ' selected' : '') + '" data-kind="group">' +
          '<div class="rc-title">Provider group</div>' +
          '<div class="rc-sub">Multiple accounts acting as one provider \u2014 automatic failover when one nears its limit</div></div></div>';
      } else if (isGroup) {
        switch (state2.step) {
          case 1:
            body = '<div class="wizard-step"><label class="field-label">Group name</label>' +
              '<input type="text" class="field-input" id="wiz-group-name" placeholder="e.g. GOAT pool, Backup" value="' + escapeHtml(state2.groupName) + '"></div>';
            break;
          case 2:
            // Refresh state so a freshly created account is selectable here.
            // The refresh is awaited once (the initial render re-runs when it
            // lands) — a fire-and-forget refresh left this list stale.
            if (!state2._refreshed) {
              state2._refreshed = true;
              state.refresh().then(function () { render(); }).catch(function () {});
            }
            body = '<div class="wizard-step"><label class="field-label">Member accounts (checked, top = preferred)</label>' +
              '<div class="chain-list" id="wiz-group-accounts">' +
              ((state.data && state.data.accounts) || []).map(function (a) {
                var on = state2.groupAccounts.indexOf(a.id) >= 0;
                return '<div class="chain-row' + (on ? ' checked' : '') + '" data-id="' + escapeHtml(a.id) + '">' +
                  '<label class="chain-check"><input type="checkbox" data-id="' + escapeHtml(a.id) + '"' + (on ? ' checked' : '') + '><span></span></label>' +
                  '<span class="chain-name">' + escapeHtml(a.name) + ' <span class="muted">[' + escapeHtml(a.provider || 'opencode') + ']</span></span>' +
                  '<span class="chain-actions">' +
                  '<button class="icon-btn chain-up" data-id="' + escapeHtml(a.id) + '" title="Move up">' + icon('chevron-up', 14) + '</button>' +
                  '<button class="icon-btn chain-down" data-id="' + escapeHtml(a.id) + '" title="Move down">' + icon('chevron-down', 14) + '</button>' +
                  '</span></div>';
              }).join('') + '</div>' +
              '<p class="wiz-hint">A group needs at least 1 account.</p></div>';
            break;
          case 3:
            body = '<div class="wizard-step"><label class="field-label">Model allow-list</label>' +
              '<div class="chain-list" id="wiz-group-models">' +
              groupModelChoices(state.data).map(function (m) {
                var on = hasModel(state2.groupModels, m);
                return '<div class="chain-row' + (on ? ' checked' : '') + '" data-id="' + escapeHtml(m) + '">' +
                  '<label class="chain-check"><input type="checkbox" data-id="' + escapeHtml(m) + '"' + (on ? ' checked' : '') + '><span></span></label>' +
                  '<span class="chain-name">' + escapeHtml(m) + '</span></div>';
              }).join('') + '</div>' +
              '<p class="wiz-hint">Leave empty = this group may serve any model. Checked models are the ONLY ones this group serves.</p></div>';
            break;
          case 4:
            body = '<div class="wizard-step"><p class="wiz-hint">Save group \u201c' + escapeHtml(state2.groupName) +
              '\u201d with ' + state2.groupAccounts.length + ' account(s)' +
              (state2.groupModels.length ? ' restricted to ' + state2.groupModels.length + ' model(s)' : ' (all models)') + '?</p></div>';
            break;
        }
      } else {
        switch (state2.step) {
          case 1:
            body = '<div class="wizard-step">' +
              '<label class="field-label">Provider</label>' +
              '<div class="radio-card' + (state2.provider === 'opencode' ? ' selected' : '') + '" data-provider="opencode">' +
              '<div class="rc-title">OpenCode Go</div>' +
              '<div class="rc-sub">opencode.ai/zen/go</div></div>' +
              '<div class="radio-card' + (state2.provider === 'commandcode' ? ' selected' : '') + '" data-provider="commandcode">' +
              '<div class="rc-title">Command Code</div>' +
              '<div class="rc-sub">api.commandcode.ai</div></div>' +
              '<div class="radio-card' + (state2.provider === 'open-design' ? ' selected' : '') + '" data-provider="open-design">' +
              '<div class="rc-title">Open-Design</div>' +
              '<div class="rc-sub">amr-link.open-design.ai</div></div></div>';
            break;
          case 2:
            body = '<div class="wizard-step"><label class="field-label">Account name</label>' +
              '<input type="text" class="field-input" id="wiz-name" placeholder="e.g. Work, Personal" value="' + escapeHtml(state2.name) + '"></div>';
            break;
          case 3:
            body = '<div class="wizard-step">' +
              '<label class="field-label">API key</label>' +
              '<input type="password" class="field-input" id="wiz-key" autocomplete="new-password" placeholder="' +
              (isEdit ? 'Leave blank to keep the current key' : (state2.provider === 'commandcode' ? 'Command Code API key' : (state2.provider === 'open-design' ? 'Open-Design API token (sk-amr-\u2026)' : 'sk-\u2026 (OpenCode Go subscription key)'))) +
              '" value="' + escapeHtml(state2.key) + '">' +
              (state2.provider === 'open-design'
                ? '<label class="field-label mt-14">Control key <span class="muted">(optional \u2014 Coding Plan usage)</span></label>' +
                  '<input type="password" class="field-input" id="wiz-control-key" autocomplete="new-password" placeholder="' +
                  (isEdit && acct.controlKeySet ? 'Leave blank to keep the current control key' : 'vela_ctrl_\u2026 from the CLI sign-in') +
                  '" value="' + escapeHtml(state2.controlKey) + '">' +
                  '<p class="wiz-hint">Reads the 5-hour / 7-day allowance from amr-api.open-design.ai. It is never sent to the model endpoint; without it, quota is shown as unsupported.</p>' +
                  (isEdit && acct.controlKeySet
                    ? '<label class="wiz-hint wiz-hint-row">' +
                      '<input type="checkbox" id="wiz-clear-control-key"' + (state2.clearControlKey ? ' checked' : '') + '> Remove the stored control key</label>'
                    : '')
                : '') +
              '</div>';
            break;
          case 4:
            if (isEdit && !state2.key) {
              body = '<div class="wizard-step">' + (state2.testResult
                ? '<div class="test-ok">' + icon('check', 16) + ' ' + escapeHtml(state2.testResult) + '</div>'
                : '<p class="wiz-hint">Test the saved account against its provider usage API before saving.</p>') +
                '<button class="btn btn-primary" id="wiz-test">' + icon('bolt', 15) + ' Test connection</button></div>';
            } else {
              body = '<div class="wizard-step"><p class="wiz-hint">Key will be validated on save.</p></div>';
            }
            break;
          case 5:
            body = '<div class="wizard-step"><p class="wiz-hint">Save \u201c' + escapeHtml(state2.name) +
              '\u201d? The key is stored encrypted by the core.</p></div>';
            break;
        }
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

      if (isEdit && state2.step === 0 && state2.kind === 'account') {
        // Editing an existing account: skip the kind selector entirely and
        // start at the provider step (an account cannot change into a group).
        state2.step = 1;
      }
      var totalSteps = isGroup ? 5 : 6;
      var next = document.createElement('button');
      next.className = 'btn btn-primary';
      if (state2.step === 0) {
        // Kind selector: Next advances into the chosen flow's first step.
        next.textContent = 'Next';
        next.addEventListener('click', function () {
          state2.step = 1;
          state2.error = null;
          render();
        });
      } else if (state2.step < totalSteps - 1) {
        next.textContent = 'Next';
        next.addEventListener('click', function () {
          if (isGroup) {
            if (state2.step === 1 && !$('#wiz-group-name').value.trim()) {
              state2.error = 'Group name is required';
              render();
              return;
            }
            if (state2.step === 2 && state2.groupAccounts.length === 0) {
              state2.error = 'Pick at least one account';
              render();
              return;
            }
            if (state2.step === 1) state2.groupName = $('#wiz-group-name').value.trim();
            state2.step += 1;
            state2.error = null;
            render();
            return;
          }
          if (state2.step === 2 && !$('#wiz-name').value.trim()) {
            state2.error = 'Name is required';
            render();
            return;
          }
          if (state2.step === 3 && !isEdit && !$('#wiz-key').value.trim()) {
            state2.error = 'API key is required';
            render();
            return;
          }
          if (state2.step === 2) state2.name = $('#wiz-name').value.trim();
          if (state2.step === 3) {
            state2.key = $('#wiz-key').value.trim();
            var ck = $('#wiz-control-key');
            if (ck) state2.controlKey = ck.value.trim();
            var cc = $('#wiz-clear-control-key');
            if (cc) state2.clearControlKey = !!cc.checked;
          }
          state2.step += 1;
          state2.error = null;
          render();
        });
      } else if (state2.step === totalSteps - 1) {
        next.textContent = isGroup ? 'Save group' : 'Save';
        next.addEventListener('click', function () {
          if (isGroup) saveGroup();
          else doSave();
        });
      }
      footer.appendChild(next);

      // Re-wire per-step interactions.
      var cards = $$('.radio-card', holder);
      cards.forEach(function (c) {
        c.addEventListener('click', function () {
          var kind = c.getAttribute('data-kind');
          if (kind) {
            state2.kind = kind;
            state2.step = 0;
            state2.error = null;
          } else {
            state2.provider = c.getAttribute('data-provider');
            $$('.radio-card', holder).forEach(function (x) { x.classList.toggle('selected', x === c); });
          }
          render();
        });
      });
      var testBtn = $('#wiz-test');
      if (testBtn) testBtn.addEventListener('click', doTest);

      // Group account/model checklists.
      $$('#wiz-group-accounts .chain-check input', holder).forEach(function (cb) {
        cb.addEventListener('change', function () {
          var id = cb.getAttribute('data-id');
          var list = state2.groupAccounts;
          if (cb.checked) { if (list.indexOf(id) < 0) list.push(id); }
          else list = list.filter(function (x) { return x !== id; });
          state2.groupAccounts = list;
          render();
        });
      });
      $$('#wiz-group-accounts .chain-up', holder).forEach(function (btn) {
        btn.addEventListener('click', function () {
          var id = btn.getAttribute('data-id');
          var i = state2.groupAccounts.indexOf(id);
          if (i <= 0) return;
          var t = state2.groupAccounts[i - 1];
          state2.groupAccounts[i - 1] = id;
          state2.groupAccounts[i] = t;
          render();
        });
      });
      $$('#wiz-group-accounts .chain-down', holder).forEach(function (btn) {
        btn.addEventListener('click', function () {
          var id = btn.getAttribute('data-id');
          var i = state2.groupAccounts.indexOf(id);
          if (i < 0 || i >= state2.groupAccounts.length - 1) return;
          var t = state2.groupAccounts[i + 1];
          state2.groupAccounts[i + 1] = id;
          state2.groupAccounts[i] = t;
          render();
        });
      });
      $$('#wiz-group-models .chain-check input', holder).forEach(function (cb) {
        cb.addEventListener('change', function () {
          var m = cb.getAttribute('data-id');
          var list = state2.groupModels;
          if (cb.checked) { if (!hasModel(list, m)) list.push(m); }
          else list = removeModel(list, m);
          state2.groupModels = list;
          render();
        });
      });

      // Replace the previous footer (steps re-render inside the same modal).
      var oldFooter = $('.modal-footer', dlg.body);
      if (oldFooter) oldFooter.remove();
      dlg.body.appendChild(footer);
    }

    function saveGroup() {
      var payload = {
        name: state2.groupName,
        accounts: state2.groupAccounts,
        models: state2.groupModels,
        enabled: true
      };
      api.post('/api/groups', payload).then(function () {
        dlg.close();
        state.refreshQuiet();
        toast('Provider group created', 'success');
      }).catch(function (err) {
        state2.error = 'Save failed: ' + ((err && err.data && err.data.error) || (err && err.message) || 'error');
        render();
      });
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
      if (state2.provider === 'open-design' && state2.controlKey) {
        payload.controlKey = state2.controlKey;
      }
      if (state2.provider === 'open-design' && state2.clearControlKey) {
        payload.clearControlKey = true;
      }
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
        state.refreshQuiet();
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
    // Go's zero time ("0001-01-01T00:00:00Z") means "not seen since start".
    if (!u.lastSeen || u.lastSeen.indexOf('0001-01-01') === 0) bits.push('never used');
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
      '<div class="ar-sub dt-sub oc-signins">opencode sign-ins: ' + (u.consoleSignins || 0) + '</div>' +
      '</div>' +
      '<div class="ar-actions">' +
      (u.consoleSignins > 0 ? '<button class="btn btn-secondary btn-sm console-revoke" data-id="' + escapeHtml(u.id) + '">Revoke</button>' : '') +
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
      var rv = e.target.closest('.console-revoke');
      if (rv) {
        revokeConsoleSignins(rv.getAttribute('data-id'));
        return;
      }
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

  // revokeConsoleSignins stops every opencode sign-in of a user at once.
  function revokeConsoleSignins(id) {
    var u = state.userById(id);
    var name = u ? u.name : 'this user';
    confirmDialog('Every opencode PC signed in as ' + name + ' stops working at once. They can sign in again with a new approval.', {
      title: 'Revoke opencode sign-ins',
      confirmLabel: 'Revoke',
      danger: true
    }).then(function (ok) {
      if (!ok) return;
      return api.post('/api/users/' + encodeURIComponent(id) + '/console-revoke').then(function () {
        toast('opencode sign-ins revoked', 'success');
        return state.refresh();
      }).catch(function () {
        toast('Revoke failed', 'error');
      });
    });
  }

  // patchUser PATCHes only the changed fields, then refreshes + toasts.
  function patchUser(id, fields) {
    return api.patch('/api/users/' + encodeURIComponent(id), fields).then(function () {
      state.refreshQuiet();
      return state.data;
    });
  }

  function fmtDateTime(iso) { return FMT.dateTime(iso); }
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
            state.refreshQuiet();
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
      '<input type="number" class="field-input" id="rpm-val" min="0" step="1" value="' + escapeHtml(String(u.rpm > 0 ? u.rpm : '')) + '" placeholder="0 = unlimited"></div>' +
      '<div class="field"><label class="field-label">Tokens per minute (TPM)</label>' +
      '<input type="number" class="field-input" id="tpm-val" min="0" step="1" value="' + escapeHtml(String(u.tpm > 0 ? u.tpm : '')) + '" placeholder="0 = unlimited"></div>';
    openModal('Rate limits \u2014 ' + u.name, holder, {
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
    openModal('Model access \u2014 ' + u.name, holder, {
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
        state.refreshQuiet();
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
        state.refreshQuiet();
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
    // Show provider groups covering this model (group-managed pools).
    var groups = state.groupsForModel ? state.groupsForModel(model) : [];
    var groupLabel = groups.length
      ? ' <span class="muted">\u00b7 groups: ' + groups.map(function (g) { return escapeHtml(g.name); }).join(', ') + '</span>'
      : '';

    return '<div class="rule-row" data-model="' + escapeHtml(model) + '">' +
      '<span class="rule-icon">' + icon(isWildcard ? 'infinity' : 'route', 18) + '</span>' +
      '<div class="rule-main">' +
      '<div class="rule-title">' + escapeHtml(isWildcard ? '* (default)' : model) +
      (protocol ? ' <span class="protocol-chip ' + protoCls + '">' + escapeHtml(protocol) + '</span>' : '') + '</div>' +
      '<div class="rule-sub">' + escapeHtml(isWildcard ? 'Default chain: ' : 'Chain: ') + escapeHtml(chainLabel) + groupLabel + '</div>' +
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
        state.refreshQuiet();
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
        state.refreshQuiet();
        toast(catalogRefreshSummary(res), 'success');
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
              state.refreshQuiet();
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
          state.refreshQuiet();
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
  // Settings (Phase 6): all sections save via PUT /api/settings with the
  // full current settings object (state.data.settings) as the base.
  // ------------------------------------------------------------------
  function renderSettingsView(d) {
    var s = (d && d.settings) || {};
    var accounts = (d && d.accounts) || [];
    var paused = !!(d && d.routing && d.routing.paused);
    var adminPort = s.adminPort || 4881;
    var proxyPort = s.proxyPort || 4880;

    var html = '<div class="view-header">' +
      '<div><h2>Settings</h2>' +
      '<p class="view-sub">Core daemon configuration \u2014 changes apply immediately (except the proxy port)</p></div></div>';
    html += '<div id="set-warnings">' + warningsBannerInner(d) + '</div>';
    html += '<div class="settings-grid">';

    html += '<h3 class=\"set-group\" data-grp="conn">Connection</h3>';
    // 1. Proxy
    html += settingsCard('Proxy', 'network', '<div class="setting-row">' +
      '<div class="setting-label">Proxy port' +
      '<span class="setting-sub">Requires a core restart to take effect</span></div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-proxy-port" ' +
      'min="1" max="65535" value="' + escapeHtml(String(proxyPort)) + '"></div></div>' +
      '<div class="mono-hint" id="set-baseurl-hint">&quot;baseURL&quot;: &quot;http://127.0.0.1:' + escapeHtml(String(proxyPort)) + '&quot;' +
      '<button class="icon-btn mono-copy" data-copy="http://127.0.0.1:' + escapeHtml(String(proxyPort)) + '" title="Copy base URL" aria-label="Copy base URL">' + icon('copy', 14) + '</button></div>');

    // Appearance: System / Light / Dark (localStorage, applied immediately).
    var themePref = 'system';
    try { themePref = localStorage.getItem('goproxy.theme') || 'system'; } catch (e) {}
    html += settingsCard('Appearance', 'eye',
      '<div class="setting-row"><div class="setting-label">Theme' +
      '<span class="setting-sub">Follow the system theme or force Light / Dark on this browser.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-theme">' +
      '<option value="system"' + (themePref === 'system' ? ' selected' : '') + '>System</option>' +
      '<option value="light"' + (themePref === 'light' ? ' selected' : '') + '>Light</option>' +
      '<option value="dark"' + (themePref === 'dark' ? ' selected' : '') + '>Dark</option>' +
      '</select></div></div></div>');

    // Screenshots (Connection group on phones): shrink images before they are
    // sent. settings.shrinkImages: "" off, "medium" 1024 px, "small" 768 px.
    var shrinkMode = (s.shrinkImages === 'medium' || s.shrinkImages === 'small') ? s.shrinkImages : '';
    html += settingsCard('Screenshots', 'eye', '<div class="setting-row">' +
      '<div class="setting-label">Shrink screenshots before sending' +
      '<span class="setting-sub">opencode sends all earlier screenshots again with every step. Smaller ones upload faster; the model sees less fine detail.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-shrink-images">' +
      shrinkOptions(shrinkMode) + '</select></div></div></div>');

    html += '<h3 class=\"set-group\" data-grp="accounts">Accounts and quota</h3>';
    // 1.5 Global VPN
    var gv = (s.globalVpn && typeof s.globalVpn === 'object') ? s.globalVpn : {};
    var gvHasAuth = !!gv.hasAuth;
    html += settingsCard('Global VPN', 'shield',
      settingsSwitchRow('set-globalvpn-enabled', 'Enable VPN for all accounts', 'One Nord service credential pair — each enabled account gets a distinct Nord exit (auto-downloaded ovpn, Docker factory). Max 3 active.', !!gv.enabled) +
      '<div class="setting-row"><div class="setting-label">Nord service username<span class="setting-sub">Service credentials (not email)</span></div>' +
      '<div class="setting-control"><input type="text" class="field-input" id="set-globalvpn-user" placeholder="service username" value="' + escapeHtml(gv.authUser || '') + '" autocomplete="off"></div></div>' +
      '<div class="setting-row"><div class="setting-label">Nord service password<span class="setting-sub">' + (gvHasAuth ? 'Leave blank to keep saved password' : 'Service password') + '</span></div>' +
      '<div class="setting-control"><input type="password" class="field-input" id="set-globalvpn-pass" autocomplete="new-password" placeholder="' + (gvHasAuth ? '\u2022\u2022\u2022\u2022\u2022\u2022\u2022\u2022 (saved)' : '') + '"></div></div>' +
      '<div class="setting-row"><div class="setting-label">Exit country<span class="setting-sub">Where the accounts\' traffic leaves NordVPN. Any uses NordVPN\'s recommended servers.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-globalvpn-country">' + vpnCountryOptions(gv.country || '') + '</select></div></div></div>' +
      '<div class="setting-row"><button class="btn btn-primary btn-sm" id="set-globalvpn-save">' + icon('check', 13) + ' Save VPN</button><span class="setting-sub ml-8" id="set-globalvpn-hint">' + (gvHasAuth ? 'Credentials saved' : 'Enter service credentials and enable') + '</span></div>');

    // 2. Switching
    var pct = Math.round((s.switchThreshold != null ? s.switchThreshold : 0.8) * 100);
    html += settingsCard('Switching', 'refresh', '<div class="slider-row">' +
      '<div class="slider-head"><span class="th-label">Switch threshold</span>' +
      '<span class="th-value" id="set-threshold-val">' + pct + '%</span></div>' +
      '<input type="range" class="range" id="set-threshold" min="0.50" max="1.00" step="0.01" ' +
      'value="' + escapeHtml(String(s.switchThreshold != null ? s.switchThreshold : 0.8)) + '"></div>' +
      '<div class="setting-note">An account is skipped once any quota window reaches this percentage.</div>' +
      '<div class="setting-row mt-8">' +
      '<div class="setting-label">Quota poll interval</div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-poll-interval">' +
      pollOptions(s.pollIntervalSec || 60) + '</select></div></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">When all accounts are out of quota' +
      '<span class="setting-sub">opencode\'s reply waits until the first account is back, shows when, and then continues by itself. Longer waits are answered at once with the reset time.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-quota-wait">' +
      quotaWaitOptions(typeof s.quotaWaitHours === 'number' ? s.quotaWaitHours : 12) + '</select></div></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Refresh account quotas now</div>' +
      '<button class="btn btn-secondary btn-sm" id="set-recheck"><span>' + icon('bolt', 14) + '</span> Re-check quotas</button>' +
      '</div>');

    html += '<h3 class=\"set-group\" data-grp="advanced">Advanced</h3>';
    // 3. Startup
    html += settingsCard('Startup', 'power', settingsSwitchRow('set-autostart', 'Launch at login', 'Linux autostart .desktop entry; on the web this still controls the daemon setting.', s.autostart));

    // 4. Notifications
    html += settingsCard('Notifications', 'clock', settingsSwitchRow('set-notifications', 'Desktop notifications', 'Web UI shows in-app toasts; this controls the desktop app.', s.notifications));
    var push = s.push || {};
    var alertMin = (typeof s.machineAlertMinutes === 'number') ? s.machineAlertMinutes : 5;
    html += settingsCard('Phone notifications', 'bell',
      '<div class="setting-note">For what needs you: no account can serve, a rejected key, a waiting session, a Remote PC in trouble. The bell at the top lists the same alerts.</div>' +
      pushSecretRow('set-push-ntfy', 'ntfy topic URL', 'Anyone who knows it can read these notifications.', push.hasNtfyUrl, push.ntfyHost, 'https://ntfy.sh/topic') +
      '<div class="setting-row setting-row-stack"><div class="setting-label">Gotify URL</div>' +
      '<div class="setting-control push-secret"><input class="field-input" id="set-push-gotify" placeholder="https://gotify.example" value="' + escapeHtml(push.gotifyUrl || '') + '"></div></div>' +
      pushSecretRow('set-push-gotify-token', 'Gotify token', 'Application token.', push.hasGotifyToken, '', 'token') +
      pushSecretRow('set-push-webhook', 'Webhook URL', 'Gets every alert as JSON.', push.hasWebhookUrl, push.webhookHost, 'https://example/hook') +
      '<div class="setting-row"><div class="setting-label">Tell me when a session waits longer than</div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-push-wait" aria-label="Tell me when a session waits longer than">' +
      alertMinuteOptions(push.waitMinutes || 10) + '</select></div></div></div>' +
      '<div class="setting-row"><div class="setting-label">Tell me when a Remote PC is offline longer than' +
      '<span class="setting-sub">Needs "Check Remote PCs" on.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-push-offline" aria-label="Tell me when a Remote PC is offline longer than">' +
      alertMinuteOptions(alertMin) + '</select></div></div></div>' +
      settingsSwitchRow('set-push-jobs', 'Tell me when a Remote PC job ends', 'Off: only the bell lists it.', !push.skipJobs) +
      '<div class="setting-row"><div class="setting-label"></div><div class="setting-control">' +
      '<button class="btn btn-primary btn-sm" id="set-push-save">Save notifications</button></div></div>');

    html += '<h3 class=\"set-group\" data-grp="storage">Storage</h3>';
    // 5. Request capture
    html += settingsCard('Request capture', 'split', settingsSwitchRow('set-capture', 'Capture request bodies', 'Store request bodies locally so they can be replayed. Off keeps the request log content-free.', s.captureBodies) +
      '<div class="setting-row">' +
      '<div class="setting-label">Max bodies (MB)</div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-bodies-mb" min="1" value="' + escapeHtml(String(s.replayMaxBodiesMB || 64)) + '"></div></div>' +
      '<hr class="setting-divider">' +
      settingsSwitchRow('set-capture-resp', 'Capture responses (Inspect)', 'Keep the last responses in memory so the request log can show full request + response content. Nothing is written to disk.', s.captureResponses));

    // 8.5 Vision bridge
    var vb = (s.visionBridge && typeof s.visionBridge === 'object') ? s.visionBridge : {};
    var vbSnapshot = (d && d.visionBridge && typeof d.visionBridge === 'object') ? d.visionBridge : {};
    var pvm = (vbSnapshot.providerVisionModels && typeof vbSnapshot.providerVisionModels === 'object') ? vbSnapshot.providerVisionModels : { opencode: ['gpt-5.6-luna', 'gemini-3.7-flash', 'qwen3.7-flash', 'qwen3.8-max', 'glm-5.3', 'mimo-v2.5', 'mimo-v2.5-pro'], commandcode: ['gpt-5.6-luna', 'google/gemini-3.7-flash', 'alibaba/qwen3.7-flash', 'alibaba/qwen3.8-max', 'zai/glm-5.3', 'xiaomi/mimo-v2.5', 'xiaomi/mimo-v2.5-pro'] };
    var selProvider = vb.provider || '';
    var modelList = selProvider ? (pvm[selProvider] || []) : [].concat(pvm.opencode || []).concat(pvm.commandcode || []);
    // Dedup modelList
    var seen = {}; var uniq = []; for (var mi=0; mi<modelList.length; mi++) { if (!seen[modelList[mi]]) { seen[modelList[mi]]=1; uniq.push(modelList[mi]); } } modelList = uniq;
    var modelOpts = '<option value=""' + (!vb.visionModel ? ' selected' : '') + '>Auto (cheapest)</option>' + modelList.map(function(m){ return '<option value="'+escapeHtml(m)+'"'+(vb.visionModel===m?' selected':'')+'>'+escapeHtml(m)+'</option>'; }).join('');
    html += settingsCard('Vision bridge', 'eye', settingsSwitchRow('set-vb-enabled', 'Read images for text-only models', 'Images sent to text-only models are read by a vision engine and replaced with a text transcript (opt-in \u2014 reads spend quota).', !!vb.enabled) +
      '<div class="setting-row">' +
      '<div class="setting-label">Provider<span class="setting-sub">Provider limit reached → next same-provider account, then cross-provider</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-vb-provider">' +
      '<option value=""' + (!selProvider ? ' selected' : '') + '>Auto</option>' +
      '<option value="opencode"' + (selProvider==='opencode' ? ' selected' : '') + '>Opencode</option>' +
      '<option value="commandcode"' + (selProvider==='commandcode' ? ' selected' : '') + '>CommandCode</option>' +
      '<option value="open-design"' + (selProvider==='open-design' ? ' selected' : '') + '>Open-Design</option>' +
      '</select></div></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Vision model<span class="setting-sub">Model that supports images in that provider</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-vb-visionmodel">' + modelOpts + '</select></div></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Engine (legacy)<span class="setting-sub">Account id pin; empty = use Provider+Model above</span></div>' +
      '<div class="setting-control"><input type="text" class="field-input" id="set-vb-engine" placeholder="account id or gpt-5.6-luna" value="' + escapeHtml(vb.engine || '') + '" autocomplete="off"></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Effort</div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-vb-effort">' +
      '<option value=""' + (!vb.effort ? ' selected' : '') + '>Auto</option>' +
      '<option value="low"' + (vb.effort === 'low' ? ' selected' : '') + '>Low</option>' +
      '<option value="medium"' + (vb.effort === 'medium' ? ' selected' : '') + '>Medium</option>' +
      '<option value="high"' + (vb.effort === 'high' ? ' selected' : '') + '>High</option>' +
      '</select></div></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Local engine base URL<span class="setting-sub">Optional Ollama/LM Studio endpoint</span></div>' +
      '<div class="setting-control"><input type="text" class="field-input" id="set-vb-local-url" placeholder="http://127.0.0.1:11434/v1" value="' + escapeHtml((vb.local && vb.local.baseUrl) || '') + '" autocomplete="off"></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Local model</div>' +
      '<div class="setting-control"><input type="text" class="field-input" id="set-vb-local-model" placeholder="qwen2.5vl:3b" value="' + escapeHtml((vb.local && vb.local.model) || '') + '" autocomplete="off"></div></div>');

    // 8.6 Tool result aging
    var ta = (s.toolResultAging && typeof s.toolResultAging === 'object') ? s.toolResultAging : {};
    html += settingsCard('Tool result aging', 'compress', settingsSwitchRow('set-ta-enabled', 'Compact old large tool results', 'After the model acts on a large tool result, replace it with a compact receipt (size / sha256 / preview) to cut re-billed input tokens. Opt-in.', !!ta.enabled) +
      '<div class="setting-row">' +
      '<div class="setting-label">Min bytes<span class="setting-sub">Results smaller than this are never touched</span></div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-ta-minbytes" min="1024" placeholder="32768" value="' + escapeHtml(ta.minBytes || 32768) + '"></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Frontier<span class="setting-sub">Newest tool results always left intact</span></div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-ta-frontier" min="1" placeholder="4" value="' + escapeHtml(ta.frontier || 4) + '"></div></div>' +
      '<div class="setting-row">' +
      '<div class="setting-label">Retention (days)<span class="setting-sub">0 = receipts only, nothing persisted; &gt;0 stores originals privately in the data dir</span></div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-ta-ttl" min="0" max="365" placeholder="0" value="' + escapeHtml(ta.retentionTtlDays || 0) + '"></div></div>' +
      '<div class="setting-row">' +
      '<button type="button" class="btn btn-secondary btn-sm" id="set-ta-purge">' + icon('trash', 13) + ' Purge retained originals</button>' +
      '<span class="setting-sub ml-8">Report-first; deletes only stored .result files</span></div>');

    // 9. Kill switch
    html += settingsCard('Kill switch', 'power', '<div class="kill-switch">' +
      '<span class="kill-switch-label">' + (paused ? 'Routing paused \u2014 proxy rejects all requests' : 'Pause routing (emergency stop)') + '</span>' +
      '<span class="switch"><input type="checkbox" id="set-killswitch"' + (paused ? ' checked' : '') + '><span class="track"></span></span></div>');

    // 9b. Low-write mode (SD card): the switch, the memory total, and what is
    // saved when. The server resolves lowWrite (absent = off, 200 MB).
    var lw = (s.lowWrite && typeof s.lowWrite === 'object') ? s.lowWrite : {};
    html += settingsCard('Low-write mode (SD card)', 'shield',
      settingsSwitchRow('set-lowwrite', 'Low-write mode', 'Fewer writes to the SD card or disk. Applies at once.', !!lw.enabled) +
      '<div class="setting-row"><div class="setting-label">Memory for data kept in RAM (MB)<span class="setting-sub">32 to 200. Only used while low-write mode is on.</span></div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-lowwrite-mb" min="32" max="200" value="' + escapeHtml(String(lw.memoryMB || 200)) + '"></div></div>' +
      '<div class="lowwrite-list">' +
      '<p><strong>Saved at once:</strong> your settings, accounts and Remote PCs.</p>' +
      '<p><strong>Saved every 30 minutes:</strong> usage totals, quota state and what AI tools did on Remote PCs, and always at a clean stop.</p>' +
      '<p><strong>Kept only in memory, lost on restart:</strong> the request list, recorded requests and bodies, the daemon log and retained tool results. Sessions are written only at a clean stop.</p>' +
      '</div>');

    // 10. Backup
    var encOn = !!s.configEncrypted;
    html += settingsCard('Config encryption', 'shield',
      '<div class="setting-row"><div class="setting-label">' + (encOn ? 'Config is encrypted' : 'Config is stored in plaintext') +
      '<span class="setting-sub">' + (encOn
        ? 'The password is in config-password (0600); goproxy.sh passes it to the daemon.'
        : 'Encrypts config.json with a generated password saved in config-password (0600); the old plaintext file is kept as a .bak backup.') +
      '</span></div>' + (encOn ? '' : '<div class="setting-control"><button class="btn btn-primary btn-sm" id="set-encrypt-config">' +
        icon('lock', 13) + ' Encrypt config</button></div>') + '</div>');
    html += settingsCard('Backup', 'download', '<div class="backup-list">' +
      backupBtn('set-backup-now', 'Back up now', 'Everything in one encrypted file, to bring GoProxy back or to move it', 'shield') +
      backupBtn('set-backup-restore', 'Restore a backup', 'Replace everything with what is in a backup file', 'upload') + '</div>' +
      '<div id="set-nightly" class="nightly"><p class="setting-note">Loading\u2026</p></div>' +
      '<div class="setting-note">Parts, not encrypted:</div><div class="backup-list">' +
      backupBtn('set-export-config', 'Export config', 'Accounts, routing, settings, prices (no keys)', 'download') +
      backupBtn('set-export-config-keys', 'Export config with keys', 'Full restore: includes account keys', 'eye') +
      backupBtn('set-import-config', 'Import config', 'Replace the current config from a JSON file', 'upload') +
      backupBtn('set-export-requests', 'Export request log', 'Request history as JSONL', 'menu') +
      backupBtn('set-export-stats', 'Export stats', 'Full usage stats snapshot as JSON', 'chart') +
      '</div>' +
      '<input type="file" id="set-import-file" accept=".json,application/json" hidden>');

    // 11. Observability
    var metricsPath = escapeHtml((d && d.metricsPath) || '/api/metrics');
    var metricsAdminPort = escapeHtml(String(adminPort));
    // The full URL (with the live session token) is only used for copy-to-
    // clipboard; the DISPLAYED url masks the token so it can't be shoulder-
    // surfed off the settings screen.
    // Credentials are never put in the URL: scrapers send the admin token in
    // an Authorization header (see the snippet below).
    var metricsUrlCopy = 'http://127.0.0.1:' + adminPort + ((d && d.metricsPath) || '/api/metrics');
    var metricsUrlShown = metricsUrlCopy;
    html += settingsCard('Observability', 'chart', '<div class="setting-row">' +
      '<div class="setting-label">Metrics endpoint<span class="setting-sub">Read-only \u2014 copy to scrape</span></div>' +
      '<button class="btn btn-secondary btn-sm" data-copy="' + escapeHtml(metricsUrlCopy) + '" title="Copy metrics URL">' + icon('copy', 13) + ' Copy</button></div>' +
      '<div class="mono-hint mt-4" id="set-metrics-url">' + escapeHtml(metricsUrlShown) + '</div>' +
      '<div class="setting-note">Prometheus scrape config:</div>' +
      '<div class="scrape-snippet">scrape_configs:\n  - job_name: goproxy\n    metrics_path: ' + metricsPath + '\n    scheme: http\n    static_configs:\n      - targets: ["127.0.0.1:' + metricsAdminPort + '"]\n    authorization:\n      type: Bearer\n      credentials: "&lt;admin-token&gt;"</div>');

    // 11b. API tokens (phone app) — list/create/revoke via /api/tokens.
    html += settingsCard('API tokens (phone app)', 'network', '<div class="setting-note">' +
      'A token lets the phone app read GoProxy and make changes (pause, routing, accounts, users). Keys, Remote PCs and sign-ins still need the admin password. A read-only token can only look. A token ends after 90 days without use; revoke a lost phone.</div>' +
      '<div id="set-api-tokens" class="api-token-list"><div class="setting-sub">Loading…</div></div>' +
      '<div class="api-token-actions">' +
      '<button class="btn btn-primary btn-sm" id="set-api-token-create">' + icon('plus', 13) + ' Create token</button>' +
      '<a class="btn btn-secondary btn-sm" href="/api/openapi.json" target="_blank" rel="noopener">API description (OpenAPI)</a>' +
      '</div>');

    // 11c. opencode: sign-in address, provider name, workspace, and the
    // by-hand connect command (values from GET /api/settings via state).
    var oc = state.opencode || {};
    var ocDerived = 'http://' + location.hostname + ':' + proxyPort;
    html += settingsCard('opencode', 'network', '<div class="setting-note">' +
      'Lets opencode on other PCs on this network use GoProxy, without copying API keys. Approve each PC once.</div>' +
      '<div class="setting-row"><div class="setting-label">Address opencode uses to reach GoProxy' +
      '<span class="setting-sub">Leave empty to use ' + escapeHtml(ocDerived) + '</span></div>' +
      '<div class="setting-control"><input type="url" class="field-input" id="set-oc-url" placeholder="' + escapeHtml(ocDerived) + '" value="' + escapeHtml(oc.publicURL || '') + '"></div></div>' +
      '<div class="setting-row"><div class="setting-label">Provider name in opencode' +
      '<span class="setting-sub">Lowercase letters, digits and dashes</span></div>' +
      '<div class="setting-control"><input type="text" class="field-input" id="set-oc-provider" placeholder="goproxy" value="' + escapeHtml(oc.providerID || '') + '"></div></div>' +
      '<div class="setting-row"><div class="setting-label">Workspace name</div>' +
      '<div class="setting-control"><input type="text" class="field-input" id="set-oc-workspace" placeholder="GoProxy" value="' + escapeHtml(oc.workspaceName || '') + '"></div></div>' +
      '<div class="setting-row"><div class="setting-label">Wait for the first answer' +
      '<span class="setting-sub">How long opencode waits for a reply to start before it gives up. Raise it when requests are large, for example with many screenshots. opencode reads it when it starts.</span></div>' +
      '<div class="setting-control"><select class="field-select wait-select" id="set-oc-wait" aria-label="Wait for the first answer">' +
      waitOptionsHTML(oc.headerTimeoutSec || WAIT_DEFAULT_SEC, false, 0) + '</select></div></div>' +
      '<div class="setting-row"><button class="btn btn-primary btn-sm" id="set-oc-save">' + icon('check', 13) + ' Save opencode settings</button></div>' +
      '<div class="oc-connect"><div class="setting-label">Connect opencode by hand' +
      '<span class="setting-sub">Run this in a terminal on the other PC</span></div>' +
      '<div class="oc-command mono-hint" id="set-oc-command">Loading\u2026</div>' +
      '<button class="btn btn-secondary btn-sm" id="set-oc-copy" disabled>' + icon('copy', 13) + ' Copy command</button></div>' +
      '<div class="setting-row"><div class="setting-label">Sign-ins waiting for approval</div>' +
      '<a class="btn btn-secondary btn-sm" href="#opencode-approve" id="set-oc-pending">Review sign-ins</a></div>');

    // 11d. AI access to Remote PCs (MCP): switch, address, keys. wireMcpCard loads
    // GET /api/mcp and GET /api/machines and fills #set-mcp.
    var mcSec = (typeof s.machineCheckSec === 'number') ? s.machineCheckSec : 60;
    html += '<h3 class=\"set-group\" data-grp="ai">AI access and PCs</h3>';
    html += settingsCard('Remote PCs', 'network', '<div class="setting-row">' +
      '<div class="setting-label">Check Remote PCs' +
      '<span class="setting-sub">How often GoProxy checks your PCs, also with no browser open. Off also turns the PC alerts off.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="set-machine-check">' +
      machineCheckOptions(mcSec) + '</select></div></div></div>' +
      settingsSwitchRow('set-allow-tailscale', 'Allow Tailscale peers',
        'Accept Remote PCs on Tailscale addresses (100.64.0.0/10). Only turn this on when your PCs are on your tailnet.', !!s.allowTailscale) +
      '<div class="setting-row"><div class="setting-label">Compact earlier at (tokens)' +
      '<span class="setting-sub">Start opencode / DSH auto-compaction once a session reaches this many tokens. Empty = client default.</span></div>' +
      '<div class="setting-control"><input type="number" class="field-input num-input" id="set-compact-at" min="10000" step="10000" value="' +
      escapeHtml(String((typeof s.compactAtTokens === 'number' && s.compactAtTokens > 0) ? s.compactAtTokens : '')) + '" placeholder="default"></div></div>');
    html += settingsCard('AI access to Remote PCs (MCP)', 'network',
      '<p class="setting-note">AI tools with a key can run commands and long jobs and change files on the PCs you choose.</p>' +
      '<p class="setting-note mcp-warn">Whoever has a key can do what the PC\'s user can do, and text that a model reads can trick it. ' +
      'Start with a PC you can afford to lose.</p>' +
      '<div id="set-mcp" class="mcp-card"><div class="setting-sub">Loading\u2026</div></div>' +
      '<details id="set-mcp-history" class="log-card mcp-history"><summary>Show what AI tools did (newest 200)</summary>' +
      '<div class="log-filters mcp-history-filters"><label>PC <select class="field-select" data-hist="pc"><option value="">All</option></select></label>' +
      '<label>Key <select class="field-select" data-hist="key"><option value="">All</option></select></label></div>' +
      '<div id="set-mcp-history-list" class="audit-list"></div></details>');

    // 12. Core
    html += settingsCard('Core', 'gear', '<div class="dl-row">' +
      '<span class="dl-label">Core daemon</span>' +
      '<span class="dl-value mono">goproxyd v' + escapeHtml(d && d.version || 'dev') + ' \u00b7 admin ' + escapeHtml(String(adminPort)) + '</span></div>' +
      '<div class="dl-row">' +
      '<span class="dl-label">Data directory</span>' +
      '<span class="dl-value mono break-all" id="set-data-dir">' + escapeHtml(dataDirLabel()) + '</span>' +
      '<button class="icon-btn" data-copy="' + escapeHtml(dataDirLabel()) + '" title="Copy data directory" aria-label="Copy data directory">' + icon('copy', 14) + '</button></div>');

    // 13. Self-check and the history of changes.
    html += settingsCard('Self-check', 'shield', '<div id="set-check" aria-live="polite"><p class="setting-note">Checking\u2026</p></div>' +
      '<div class="log-tools"><button class="btn btn-secondary btn-sm" id="set-check-again">' + icon('refresh', 13) + ' Check again</button></div>');
    html += settingsCard('History of changes', 'clock', '<details class="log-card" id="set-audit">' +
      '<summary>Show who changed what (newest 200)</summary><div id="set-audit-list" class="audit-list"></div></details>');

    // 14. Daemon log: loaded only when the card is opened.
    html += settingsCard('Log', 'menu', '<details class="log-card" id="set-log">' +
      '<summary>Show the daemon log (newest 500 lines)</summary>' +
      '<div class="log-tools"><button class="btn btn-secondary btn-sm" id="set-log-refresh">' + icon('refresh', 13) + ' Refresh</button>' +
      '<span class="setting-sub" id="set-log-status"></span></div>' +
      '<pre class="log-view" id="set-log-view" tabindex="0">Opening loads the log.</pre></details>');

    html += '</div>';
    viewEl.innerHTML = html;
    discloseSections(viewEl, 'set', {
      'set:proxy': String(proxyPort),
      'set:global-vpn': onOff(gv.enabled),
      'set:switching': pct + '%',
      'set:startup': onOff(s.autostart),
      'set:notifications': onOff(s.notifications),
      'set:request-capture': onOff(s.captureBodies),
      'set:vision-bridge': onOff(vb.enabled),
      'set:tool-result-aging': onOff(ta.enabled),
      'set:low-write-mode-sd-card': onOff(lw.enabled),
      'set:screenshots': shrinkLabel(shrinkMode),
      'set:remote-pcs': machineCheckChoices(mcSec).filter(function (o) { return o.v === mcSec; })[0].label
    });
    wireSettingsView(d);
    wireSelfCheck();
    wireAudit();
    wireBackup();
    wireApiTokens();
    wireMcpCard();
    wireMcpHistory();
  }

  // wireSelfCheck fills the Self-check card: the problems with a button to the
  // place that solves each, then what is fine.
  function wireSelfCheck() {
    var box = $('#set-check');
    var again = $('#set-check-again');
    if (!box) return;
    function draw(res) {
      var checks = (res && res.checks) || [];
      var n = (res && res.problems) || 0;
      setDiscValue('set:self-check', n ? n + (n === 1 ? ' problem' : ' problems') : 'All fine');
      box.innerHTML = checks.map(function (c) {
        var bad = c.level !== 'ok';
        var btn = '';
        if (c.action) btn = '<button class="btn btn-primary btn-sm" data-check-fix="' + escapeHtml(c.action) + '">Fix</button>';
        else if (c.page && c.page !== 'settings') btn = '<a class="btn btn-secondary btn-sm" href="#/' + escapeHtml(c.page) + '">Open</a>';
        return '<div class="check-row check-' + escapeHtml(c.level) + '">' + icon(bad ? 'alert' : 'check', 15) +
          '<div class="setting-label">' + (bad ? '<span class="sr-only">' + (c.level === 'error' ? 'Problem: ' : 'Warning: ') + '</span>' : '') +
          escapeHtml(c.title) + (c.detail ? '<span class="setting-sub">' + escapeHtml(c.detail) + '</span>' : '') + '</div>' + btn + '</div>';
      }).join('');
    }
    function run(req) {
      if (again) again.disabled = true;
      req.then(draw).catch(function () {
        box.innerHTML = '<p class="setting-note">The check did not work. Try again.</p>';
      }).finally(function () { if (again) again.disabled = false; });
    }
    if (again) again.addEventListener('click', function () { run(api.get('/api/selfcheck')); });
    box.addEventListener('click', function (e) {
      var fix = e.target.closest('[data-check-fix]');
      if (!fix) return;
      fix.disabled = true;
      run(api.post('/api/actions/' + fix.getAttribute('data-check-fix')));
    });
    run(api.get('/api/selfcheck'));
  }

  // wireAudit loads the history of changes each time its card is opened.
  function wireAudit() {
    var card = $('#set-audit');
    var list = $('#set-audit-list');
    if (!card || !list) return;
    card.addEventListener('toggle', function () {
      if (!card.open) return;
      list.innerHTML = '<p class="setting-note">Loading\u2026</p>';
      api.get('/api/audit?limit=200').then(function (res) {
        var rows = (res && res.entries) || [];
        list.innerHTML = rows.length ? rows.map(function (e) {
          var refused = Number(e.status) >= 400;
          return '<div class="audit-row"><span class="audit-what">' + escapeHtml(e.action) +
            (refused && !/^(Failed|Login refused)/.test(e.action) ? ' <span class="badge badge-red">not done</span>' : '') + '</span>' +
            '<span class="setting-sub">' + escapeHtml(new Date(e.time).toLocaleString()) + ' \u00b7 ' +
            escapeHtml(e.who || 'unknown') + (e.from ? ' \u00b7 ' + escapeHtml(e.from) : '') + '</span></div>';
        }).join('') : '<p class="setting-note">No changes yet.</p>';
      }).catch(function () {
        list.innerHTML = '<p class="setting-note">The history could not be loaded.</p>';
      });
    });
  }

  // wireApiTokens loads the device-token list and wires create/revoke for the
  // "API tokens (phone app)" settings card. Server strings are escaped.
  function wireApiTokens() {
    var listEl = $('#set-api-tokens');
    var createBtn = $('#set-api-token-create');
    if (!listEl || !createBtn) return;

    function load() {
      api.get('/api/tokens').then(function (tokens) {
        renderApiTokenList(listEl, Array.isArray(tokens) ? tokens : []);
      }).catch(function () {
        listEl.innerHTML = '<div class="setting-sub">Could not load tokens.</div>';
      });
    }

    listEl.addEventListener('click', function (e) {
      var btn = e.target.closest && e.target.closest('[data-revoke-token]');
      if (!btn) return;
      var id = btn.getAttribute('data-revoke-token');
      var name = btn.getAttribute('data-token-name') || id;
      confirmDialog('Revoke "' + name + '"? The phone using it loses access immediately.', {
        title: 'Revoke token', confirmLabel: 'Revoke', danger: true
      }).then(function (ok) {
        if (!ok) return;
        api.del('/api/tokens/' + encodeURIComponent(id)).then(function () {
          toast('Token revoked', 'success');
          load();
        }).catch(function () {
          toast('Revoke failed', 'error');
        });
      });
    });

    createBtn.addEventListener('click', function () {
      var holder = document.createElement('div');
      holder.innerHTML = '<div class="field"><label class="field-label">Device name</label>' +
        '<input type="text" class="field-input" id="api-token-name" maxlength="64" placeholder="e.g. My phone"></div>' +
        '<label class="machine-check"><input type="checkbox" id="api-token-readonly"> ' +
        '<span>Read-only: this device can look, but not change anything</span></label>';
      var dlg = openModal('Create API token', holder, {
        width: '420px',
        actions: [
          { label: 'Cancel' },
          { label: 'Create', variant: 'btn-primary', onClick: function () {
            var name = $('#api-token-name', holder).value.trim();
            if (!name) return false;
            var readOnly = $('#api-token-readonly', holder).checked;
            api.post('/api/tokens', { name: name, readOnly: readOnly }).then(function (created) {
              dlg.close();
              load();
              showPhoneTokenDialog(created && created.token, created && created.name, created && created.readOnly);
            }).catch(function (err) {
              toast('Create failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
            });
            return false; // stay open until the POST resolves
          } }
        ]
      });
    });

    load();
  }

  // renderApiTokenList renders name, created, last used and prefix (never the
  // secret) with a Revoke button per token.
  function renderApiTokenList(el, tokens) {
    if (!tokens.length) {
      el.innerHTML = '<div class="setting-sub">No tokens yet.</div>';
      return;
    }
    el.innerHTML = tokens.map(function (t) {
      return '<div class="dl-row api-token-row">' +
        '<span class="dl-label">' + escapeHtml(t.name || '') +
        (t.readOnly ? ' <span class="badge badge-grey">Read-only</span>' : '') +
        '<span class="setting-sub">' + escapeHtml(t.prefix || '') + '… · created ' + escapeHtml(fmtDateTime(t.createdAt)) +
        ' · last used ' + escapeHtml(t.lastUsedAt ? fmtDateTime(t.lastUsedAt) : 'never') + '</span></span>' +
        '<button class="btn btn-danger btn-sm" data-revoke-token="' + escapeHtml(t.id) + '" data-token-name="' + escapeHtml(t.name || '') + '">Revoke</button></div>';
    }).join('');
  }

  // showPhoneTokenDialog shows the plaintext token exactly once.
  function showPhoneTokenDialog(token, name, readOnly) {
    var holder = document.createElement('div');
    holder.innerHTML = '<p class="wiz-hint">' + (name ? 'Device: ' + escapeHtml(name) + '<br>' : '') +
      '<strong>This token will not be shown again.</strong> Enter it in the phone app. ' +
      (readOnly ? 'It is read-only. ' : 'It can change settings, accounts and routing. ') +
      'It ends after 90 days without use; revoke it here if the phone is lost.</p>' +
      '<div class="token-dialog"><div class="token-value mono">' + escapeHtml(token || '') + '</div>' +
      '<button class="btn btn-secondary btn-sm token-copy"><span>' + icon('copy', 14) + '</span> Copy</button></div>';
    openModal('API token created', holder, { width: '480px', dismissible: false });
    var copyBtn = $('.token-copy', holder);
    if (copyBtn) copyBtn.addEventListener('click', function () {
      copyText(token || '').then(function () {
        toast('Token copied', 'success');
      }).catch(function () {
        toast('Copy failed', 'error');
      });
    });
  }

  // ------------------------------------------------------------------
  // AI access to Remote PCs (MCP) settings card
  // ------------------------------------------------------------------
  // A key is shown only inside its create dialog: it is kept in no global,
  // no storage and no URL, and closing the dialog removes it from the page.

  // mcpSend runs one MCP call. When the server wants the admin password (a web
  // login older than 10 minutes), a dialog asks for it and the call is repeated.
  // The promise rejects with {cancelled: true} when that dialog is closed.
  function mcpSend(method, path, body, title, hint) {
    return api[method](path, body, { quiet: true }).catch(function (e) {
      if (!(e && e.status === 401 && e.data && e.data.error === 'password required')) throw e;
      return mcpAskPassword(title, hint, function (pw) {
        return api[method](path, Object.assign({}, body, { password: pw }), { quiet: true });
      });
    });
  }

  // mcpAskPassword opens the admin password dialog. send(pw) runs the call; a
  // failure shows in the dialog, which stays open.
  function mcpAskPassword(title, hint, send) {
    return new Promise(function (resolve, reject) {
      var body = document.createElement('div');
      body.innerHTML = '<p class="term-pw-hint">' + escapeHtml(hint) + ' It is asked again after 10 minutes.</p>' +
        machineField('mcp-pw-in', 'Admin password', 'password', '', '') +
        '<div class="machine-dlg-err" id="mcp-pw-err" hidden></div>';
      var dlg = openModal(title, body, {
        onClose: function () { reject({ cancelled: true }); },
        actions: [
          { label: 'Cancel' },
          {
            label: 'Continue',
            variant: 'btn-primary',
            onClick: function () {
              var pw = $('#mcp-pw-in', body).value;
              if (!pw) { errShow('mcp-pw-err', body, 'Enter the admin password.'); return false; }
              send(pw).then(function (res) {
                resolve(res);
                dlg.close();
              }, function (e) {
                errShow('mcp-pw-err', body, termErrText(e, 'Could not check the password.'));
              });
              return false;
            }
          }
        ]
      });
      var pwIn = $('#mcp-pw-in', body);
      pwIn.addEventListener('keydown', function (e) {
        if (e.key !== 'Enter') return;
        e.preventDefault();
        dlg.overlay.querySelector('.modal-footer .btn-primary').click();
      });
      pwIn.focus();
    });
  }

  // mcpAllHTML is the "All PCs, also ones added later" switch over a list of
  // PC ticks. The list sits in a .mcp-pc-list inside the same .mcp-all-scope;
  // while the switch is on the list is hidden (the change listener below).
  function mcpAllHTML(inputCls, labelCls, on) {
    return '<label class="' + labelCls + '"><input type="checkbox" class="' + inputCls + ' mcp-all-toggle"' + (on ? ' checked' : '') +
      '> <span><strong>All PCs, also ones added later</strong></span></label>';
  }
  function mcpListOpen(on) {
    return '<div class="mcp-pc-list"' + (on ? ' hidden' : '') + '>';
  }
  document.addEventListener('change', function (e) {
    var t = e.target;
    if (!t || !t.classList || !t.classList.contains('mcp-all-toggle')) return;
    var scope = t.closest('.mcp-all-scope');
    var list = scope && scope.querySelector('.mcp-pc-list');
    if (list) list.hidden = t.checked;
  });
  // mcpAllOn reports whether the "All PCs" switch in root is on.
  function mcpAllOn(root, inputCls) {
    var c = root.querySelector('.' + inputCls);
    return !!(c && c.checked);
  }

  // mcpChecked lists the PC ids ticked in a key form.
  function mcpChecked(root) {
    return Array.prototype.map.call(root.querySelectorAll('.mcp-pc-in:checked'), function (c) {
      return c.value;
    });
  }

  // mcpFormHTML is the name and PC checkboxes of the create and edit dialogs.
  function mcpFormHTML(name, selected, machines, all) {
    var pcs = machines.length ? machines.map(function (m) {
      return '<label class="mcp-pc"><input type="checkbox" class="mcp-pc-in" value="' + escapeHtml(m.id) + '"' +
        (selected.indexOf(m.id) >= 0 ? ' checked' : '') + '><span>' + escapeHtml(m.name || m.id) + '</span></label>';
    }).join('') : '<p class="setting-note">No Remote PCs yet.</p>';
    return '<div class="field"><label class="field-label" for="mcp-name">Name</label>' +
      '<input type="text" class="field-input" id="mcp-name" maxlength="64" placeholder="e.g. Laptop AI tool" value="' + escapeHtml(name) + '"></div>' +
      '<fieldset class="mcp-pcs mcp-all-scope"><legend class="field-label">PCs this key may use</legend>' +
      mcpAllHTML('mcp-all-in', 'mcp-pc', all) + mcpListOpen(all) + pcs + '</div></fieldset>' +
      '<div class="machine-dlg-err" id="mcp-form-err" hidden></div>';
  }

  // The setup text for each client. The key is read from GOPROXY_MCP_KEY.
  function mcpSnippetOpencode(url) {
    return JSON.stringify({ mcp: { servers: { 'goproxy-pcs': { type: 'remote', url: url, headers: { Authorization: 'Bearer {env:GOPROXY_MCP_KEY}' }, timeout: { execution: 620000 } } } } }, null, 2);
  }
  // The opencode service reads the variable when it starts, so it must be set there.
  function mcpNoteOpencode() {
    return 'Restart opencode afterwards (opencode service restart). GOPROXY_MCP_KEY must be set where the opencode service starts.';
  }
  function mcpSnippetClaude(url) {
    return 'claude mcp add --transport http goproxy-pcs ' + url + ' --header "Authorization: Bearer $GOPROXY_MCP_KEY"';
  }
  function mcpSnippetCodex(url) {
    return '[mcp_servers.goproxy-pcs]\nurl = "' + url + '"\nbearer_token_env_var = "GOPROXY_MCP_KEY"\ntool_timeout_sec = 620';
  }

  // showMcpKeyView turns the create dialog into the one-time key view.
  function showMcpKeyView(dlg, res, url) {
    var key = res.key || '';
    var body = dlg.body;
    body.innerHTML = '';
    dlg.overlay.querySelector('.modal-header h3').textContent = 'Key created';
    var intro = document.createElement('p');
    intro.className = 'wiz-hint';
    intro.innerHTML = '<strong>This is the only time you see it.</strong> Copy the key now and keep it safe. ' +
      'If you lose it, delete the key and make a new one.';
    body.appendChild(intro);

    function copyBox(text, label, className) {
      var box = document.createElement('div');
      box.className = 'token-dialog';
      var val = document.createElement('div');
      val.className = 'token-value mono ' + (className || '');
      val.textContent = text;
      var btn = document.createElement('button');
      btn.className = 'btn btn-secondary btn-sm token-copy';
      btn.textContent = label;
      btn.addEventListener('click', function () {
        copyText(text).then(function () { toast('Copied', 'success'); }, function () { toast('Copy failed', 'error'); });
      });
      box.appendChild(val);
      box.appendChild(btn);
      return box;
    }
    body.appendChild(copyBox(key, 'Copy key'));

    var exportLine = 'export GOPROXY_MCP_KEY=' + key;
    var setupTitle = document.createElement('p');
    setupTitle.className = 'setting-note';
    setupTitle.textContent = 'Set the variable in the shell that starts your AI tool, then add the server to it:';
    body.appendChild(setupTitle);
    body.appendChild(copyBox(exportLine, 'Copy line'));

    var sel = document.createElement('select');
    sel.className = 'field-input';
    sel.id = 'mcp-client';
    [['opencode', 'opencode (opencode.json)'], ['claude', 'Claude Code'], ['codex', 'Codex (~/.codex/config.toml)']].forEach(function (o) {
      var opt = document.createElement('option');
      opt.value = o[0];
      opt.textContent = o[1];
      sel.appendChild(opt);
    });
    var label = document.createElement('label');
    label.className = 'field-label';
    label.setAttribute('for', 'mcp-client');
    label.textContent = 'Tool';
    body.appendChild(label);
    body.appendChild(sel);

    var current = '';
    var pre = document.createElement('pre');
    pre.className = 'token-value mono mcp-snippet';
    var note = document.createElement('p');
    note.className = 'setting-note';
    body.appendChild(pre);
    body.appendChild(note);
    var snippetBtn = document.createElement('button');
    snippetBtn.className = 'btn btn-secondary btn-sm token-copy';
    snippetBtn.textContent = 'Copy setup';
    body.appendChild(snippetBtn);
    function show() {
      var v = sel.value;
      current = v === 'claude' ? mcpSnippetClaude(url) : v === 'codex' ? mcpSnippetCodex(url) : mcpSnippetOpencode(url);
      pre.textContent = current;
      note.textContent = v === 'opencode' ? mcpNoteOpencode() : '';
    }
    sel.addEventListener('change', show);
    snippetBtn.addEventListener('click', function () {
      copyText(current).then(function () { toast('Setup copied', 'success'); }, function () { toast('Copy failed', 'error'); });
    });
    show();

    var footer = dlg.overlay.querySelector('.modal-footer');
    footer.innerHTML = '';
    var done = document.createElement('button');
    done.className = 'btn btn-primary';
    done.textContent = 'Done';
    done.addEventListener('click', function () { dlg.close(); });
    footer.appendChild(done);
    dlg.setDismissible(false);
  }

  // openNewMcpKey is the create dialog. machines are the Remote PCs; reload
  // refreshes the card behind it.
  function openNewMcpKey(machines, url, reload) {
    var holder = document.createElement('div');
    holder.innerHTML = mcpFormHTML('', [], machines, false);
    var dlg = openModal('New AI key', holder, {
      width: '480px',
      actions: [
        { label: 'Cancel' },
        {
          label: 'Create',
          variant: 'btn-primary',
          onClick: function () {
            var name = $('#mcp-name', holder).value.trim();
            if (!name) { errShow('mcp-form-err', holder, 'Enter a name for the key.'); return false; }
            var all = mcpAllOn(holder, 'mcp-all-in');
            mcpSend('post', '/api/mcp/keys', { name: name, allMachines: all, machines: all ? [] : mcpChecked(holder) }, 'Create key',
              'Creating a key needs the admin password.').then(function (res) {
              reload();
              showMcpKeyView(dlg, res, url);
            }, function (e) {
              if (e && e.cancelled) return;
              errShow('mcp-form-err', holder, termErrText(e, 'Could not create the key.'));
            });
            return false; // stays open: the key is shown in this dialog
          }
        }
      ]
    });
    $('#mcp-name', holder).focus();
  }

  // openEditMcpKey changes a key's name and PCs. The key itself is not shown again.
  function openEditMcpKey(k, machines, reload) {
    var holder = document.createElement('div');
    holder.innerHTML = '<p class="setting-note">The key itself cannot be shown again. If you lost it, delete this key and make a new one.</p>' +
      mcpFormHTML(k.name || '', k.machines || [], machines, !!k.allMachines);
    var dlg = openModal('Edit key', holder, {
      width: '480px',
      actions: [
        { label: 'Cancel' },
        {
          label: 'Save',
          variant: 'btn-primary',
          onClick: function () {
            var name = $('#mcp-name', holder).value.trim();
            if (!name) { errShow('mcp-form-err', holder, 'Enter a name for the key.'); return false; }
            var all = mcpAllOn(holder, 'mcp-all-in');
            mcpSend('patch', '/api/mcp/keys/' + encodeURIComponent(k.id), { name: name, allMachines: all, machines: all ? [] : mcpChecked(holder) }, 'Give the key more PCs',
              'Giving a key more PCs needs the admin password.').then(function () {
              dlg.close();
              toast('Key saved', 'success');
              reload();
            }, function (e) {
              if (e && e.cancelled) return;
              errShow('mcp-form-err', holder, termErrText(e, 'Could not save the key.'));
            });
            return false;
          }
        }
      ]
    });
  }

  // wireMcpCard loads and draws the "AI access to Remote PCs (MCP)" card.
  function wireMcpCard() {
    var box = $('#set-mcp');
    if (!box) return;
    var st = { enabled: false, url: '', keys: [] };
    var machines = [];

    function load() {
      box.innerHTML = '<div class="setting-sub">Loading…</div>';
      Promise.all([api.get('/api/mcp', { quiet: true }), api.get('/api/machines', { quiet: true })]).then(function (res) {
        st = res[0] || st;
        st.keys = st.keys || [];
        machines = (res[1] && res[1].machines) || [];
        render();
      }, function () {
        box.innerHTML = '<div class="setting-sub">Could not load AI access settings.</div>';
      });
    }

    function machineName(id) {
      for (var i = 0; i < machines.length; i++) if (machines[i].id === id) return machines[i].name || id;
      return '';
    }

    function keyPCs(k) {
      if (k.allMachines) return 'All PCs';
      var names = (k.machines || []).map(machineName).filter(Boolean);
      return names.length ? names.join(', ') : 'no PCs';
    }

    function render() {
      var nKeys = (st.keys || []).length;
      setDiscValue('set:ai-access-to-remote-pcs-mcp', nKeys === 1 ? '1 key' : nKeys + ' keys');
      var html = '<label class="setting-row mcp-switch" for="set-mcp-enabled"><span class="setting-label">Allow AI tools to use Remote PCs' +
        '<span class="setting-sub">When off, keys do not work, and running commands and jobs end</span></span>' +
        '<span class="setting-control"><span class="switch"><input type="checkbox" id="set-mcp-enabled"' + (st.enabled ? ' checked' : '') + '><span class="track"></span></span></span></label>' +
        '<div class="setting-row"><div class="setting-label">Address for AI tools' +
        '<span class="setting-sub">Put this address in the tool\'s config</span></div>' +
        '<button class="btn btn-secondary btn-sm" id="set-mcp-copy">' + icon('copy', 13) + ' Copy</button></div>' +
        '<div class="mono-hint mt-4" id="set-mcp-url">' + escapeHtml(st.url || '') + '</div>' +
        '<div class="mcp-keys-head"><span class="setting-label">Keys</span></div>';
      if (!st.keys.length) {
        html += '<div class="setting-sub">No keys yet.</div>';
      } else {
        html += st.keys.map(function (k) {
          var ago = k.lastUsed ? timeAgo(k.lastUsed) : '';
          return '<div class="dl-row api-token-row mcp-key-row">' +
            '<span class="dl-label">' + escapeHtml(k.name || '') + (k.active ? ' <span class="badge badge-green">running now</span>' : '') +
            '<span class="setting-sub">' + escapeHtml(keyPCs(k)) + ' · last used ' + escapeHtml(ago || 'never') + '</span></span>' +
            '<span class="mcp-key-btns"><button class="btn btn-secondary btn-sm" data-mcp-edit="' + escapeHtml(k.id) + '">Edit</button>' +
            '<button class="btn btn-danger btn-sm" data-mcp-delete="' + escapeHtml(k.id) + '">Delete</button></span></div>';
        }).join('');
      }
      html += '<div class="api-token-actions"><button class="btn btn-primary btn-sm" id="set-mcp-new"' + (machines.length ? '' : ' disabled') + '>' +
        icon('plus', 13) + ' New key</button></div>';
      if (!machines.length) {
        html += '<p class="setting-note">Add a Remote PC first, on the <a href="#/machines">Remote PCs</a> page.</p>';
      }
      box.innerHTML = html;

      $('#set-mcp-enabled', box).addEventListener('change', onSwitch);
      $('#set-mcp-copy', box).addEventListener('click', function () {
        copyText(st.url || '').then(function () { toast('Address copied', 'success'); }, function () { toast('Copy failed', 'error'); });
      });
      var newBtn = $('#set-mcp-new', box);
      newBtn.addEventListener('click', function () { openNewMcpKey(machines, st.url || '', load); });
    }

    function onSwitch(e) {
      var on = e.target.checked;
      if (on) {
        mcpSend('put', '/api/mcp', { enabled: true }, 'Turn on AI access', 'Turning on AI access needs the admin password.').then(function () {
          toast('AI access is on', 'success');
          load();
        }, function (err) {
          if (!(err && err.cancelled)) toast(termErrText(err, 'Could not turn it on.'), 'error');
          load();
        });
        return;
      }
      var off = function () {
        api.put('/api/mcp', { enabled: false }, { quiet: true }).then(function () {
          toast('AI access is off', 'success');
          load();
        }, function (err) {
          toast(termErrText(err, 'Could not turn it off.'), 'error');
          load();
        });
      };
      if (!st.keys.length) { off(); return; }
      confirmDialog('Running commands and jobs end, and temporary logins to the PCs are taken back. AI tools lose access until you turn it on again.', {
        title: 'Turn off AI access?', confirmLabel: 'Turn off', danger: true
      }).then(function (ok) {
        if (ok) off(); else load(); // a cancel shows the real state again
      });
    }

    box.addEventListener('click', function (e) {
      var edit = e.target.closest && e.target.closest('[data-mcp-edit]');
      var del = e.target.closest && e.target.closest('[data-mcp-delete]');
      if (!edit && !del) return;
      var id = (edit || del).getAttribute(edit ? 'data-mcp-edit' : 'data-mcp-delete');
      var k = st.keys.filter(function (x) { return x.id === id; })[0];
      if (!k) return;
      if (edit) { openEditMcpKey(k, machines, load); return; }
      confirmDialog('Delete "' + k.name + '"? Its running commands and jobs end, and its temporary logins to the PCs are taken back.', {
        title: 'Delete key', confirmLabel: 'Delete', danger: true
      }).then(function (ok) {
        if (!ok) return;
        api.del('/api/mcp/keys/' + encodeURIComponent(id), { quiet: true }).then(function () {
          toast('Key deleted', 'success');
          load();
        }, function (err) {
          toast(termErrText(err, 'Delete failed'), 'error');
        });
      });
    });

    load();
  }

  // MCP_TOOL_TEXT names the MCP tools in the history. A tool that is not here is
  // shown by its own name.
  var MCP_TOOL_TEXT = {
    list_pcs: 'List PCs', run_command: 'Command', get_ssh_access: 'SSH access',
    start_job: 'Start job', job_status: 'Job status', job_output: 'Job output', stop_job: 'Stop job', list_jobs: 'List jobs',
    read_file: 'Read file', write_file: 'Write file'
  };

  // wireMcpHistory loads what AI tools did each time the history is opened or a
  // filter is changed.
  function wireMcpHistory() {
    var card = $('#set-mcp-history');
    var list = $('#set-mcp-history-list');
    if (!card || !list) return;
    var pc = $('[data-hist="pc"]', card);
    var key = $('[data-hist="key"]', card);
    var asked = 0;

    // fill keeps the choice. Two PCs or keys of the same name are told apart by id.
    function fill(sel, all) {
      var cur = sel.value;
      sel.innerHTML = '<option value="">All</option>' + (all || []).map(function (o) {
        var twin = all.some(function (x) { return x.name === o.name && x.id !== o.id; });
        return '<option value="' + escapeHtml(o.id) + '">' + escapeHtml((o.name || o.id) + (twin ? ' (' + o.id.slice(0, 6) + ')' : '')) + '</option>';
      }).join('');
      sel.value = cur;
      if (sel.selectedIndex < 0) sel.value = '';
    }

    function row(e) {
      var bad = e.failed || /exit [1-9]/.test(e.result);
      return '<div class="audit-row"><span class="audit-what"><strong>' + escapeHtml(MCP_TOOL_TEXT[e.tool] || e.tool) + '</strong>' +
        (e.pc ? ' on ' + escapeHtml(e.pc) : '') + ' <span class="badge ' + (bad ? 'badge-red' : 'badge-green') + '">' +
        escapeHtml(e.failed ? 'not done' : e.result) + '</span></span>' +
        (e.detail ? '<code class="mcp-history-detail">' + escapeHtml(e.detail) + '</code>' : '') +
        (e.failed ? '<span class="setting-sub">' + escapeHtml(e.result) + '</span>' : '') +
        '<span class="setting-sub">' + escapeHtml(new Date(e.time).toLocaleString()) + ' \u00b7 ' + escapeHtml(e.key || e.keyId || '') +
        ' \u00b7 ' + escapeHtml((Number(e.ms || 0) / 1000).toFixed(1)) + ' s</span></div>';
    }

    function load() {
      var mine = ++asked;
      list.innerHTML = '<p class="setting-note">Loading\u2026</p>';
      api.get('/api/mcp/history?limit=200&pc=' + encodeURIComponent(pc.value) + '&key=' + encodeURIComponent(key.value), { quiet: true }).then(function (res) {
        if (mine !== asked) return;
        fill(pc, res && res.pcs);
        fill(key, res && res.keys);
        var rows = (res && res.entries) || [];
        list.innerHTML = rows.length ? rows.map(row).join('')
          : '<p class="setting-note">' + (pc.value || key.value ? 'Nothing for this choice.' : 'AI tools have done nothing yet.') + '</p>';
      }, function () {
        if (mine === asked) list.innerHTML = '<p class="setting-note">The history could not be loaded.</p>';
      });
    }

    card.addEventListener('toggle', function () { if (card.open) load(); });
    pc.addEventListener('change', load);
    key.addEventListener('change', load);
  }

  // loadMachineMcpAccess shows, above the PC's activity list, which MCP keys may
  // use this PC. The page may have been replaced while the call ran.
  function loadMachineMcpAccess(id) {
    api.get('/api/mcp', { quiet: true }).then(function (st) {
      var box = viewEl.querySelector('#mach-mcp-access');
      if (!box || CURRENT_VIEW !== 'machines' || machineIdFromHash() !== id) return;
      var names = ((st && st.keys) || []).filter(function (k) {
        return k.allMachines || (k.machines || []).indexOf(id) >= 0;
      }).map(function (k) { return k.name || ''; });
      if (!names.length) return;
      box.innerHTML = '<p class="mcp-access"><strong>AI access:</strong> ' + escapeHtml(names.join(', ')) +
        ' · <a href="#/settings">Settings</a></p>';
    }, function () { /* the list still works without this line */ });
  }

  // shrinkOptions and shrinkLabel: the choices of "Shrink screenshots before
  // sending" (settings.shrinkImages) and the short text of the closed row.
  function shrinkOptions(mode) {
    return [['', 'Off'], ['medium', 'To 1024 px (about 40% of the size)'], ['small', 'To 768 px (about 25% of the size)']]
      .map(function (o) { return '<option value="' + o[0] + '"' + (o[0] === mode ? ' selected' : '') + '>' + escapeHtml(o[1]) + '</option>'; })
      .join('');
  }
  function shrinkLabel(mode) {
    return mode === 'medium' ? '1024 px' : mode === 'small' ? '768 px' : 'Off';
  }

  // settingsCard wraps a section title + body in a card.
  function settingsCard(title, iconName, body) {
    return '<div class="settings-card">' +
      '<h3>' + icon(iconName, 15) + escapeHtml(title) + '</h3>' + body + '</div>';
  }

  // settingsSwitchRow renders a labelled switch row (setting-row layout).
  function settingsSwitchRow(id, label, sub, checked) {
    return '<div class="setting-row">' +
      '<div class="setting-label">' + escapeHtml(label) + (sub ? '<span class="setting-sub">' + escapeHtml(sub) + '</span>' : '') + '</div>' +
      '<div class="setting-control"><span class="switch"><input type="checkbox" id="' + id + '"' + (checked ? ' checked' : '') + '><span class="track"></span></span></div></div>';
  }

  // pollOptions renders the poll-interval <option> list.
  function pollOptions(current) {
    var opts = [
      { v: 15, label: '15 s' }, { v: 30, label: '30 s' }, { v: 60, label: '60 s' },
      { v: 120, label: '2 min' }, { v: 300, label: '5 min' }
    ];
    return opts.map(function (o) {
      return '<option value="' + o.v + '"' + (current === o.v ? ' selected' : '') + '>' + o.label + '</option>';
    }).join('');
  }

  // quotaWaitOptions renders the choices of "When all accounts are out of quota"
  // (settings.quotaWaitHours); a value set through the API is listed as well.
  function quotaWaitOptions(current) {
    var hours = [1, 3, 6, 12, 24, 72];
    if (current > 0 && hours.indexOf(current) < 0) hours.push(current);
    hours.sort(function (a, b) { return a - b; });
    var opts = [{ v: 0, label: 'Answer at once (do not wait)' }].concat(hours.map(function (h) {
      return { v: h, label: 'Wait up to ' + (h === 1 ? '1 hour' : h + ' hours') + (h === 12 ? ' (default)' : '') };
    }));
    return opts.map(function (o) {
      return '<option value="' + o.v + '"' + (o.v === current ? ' selected' : '') + '>' + escapeHtml(o.label) + '</option>';
    }).join('');
  }

  // machineCheckChoices lists the "Check Remote PCs" choices, with the current value.
  function machineCheckChoices(current) {
    var choices = [
      { v: 0, label: 'Off (only Check now)' }, { v: 30, label: 'Every 30 seconds' },
      { v: 60, label: 'Every minute' }, { v: 120, label: 'Every 2 minutes' },
      { v: 300, label: 'Every 5 minutes' }, { v: 900, label: 'Every 15 minutes' }
    ];
    if (!choices.some(function (o) { return o.v === current; })) {
      choices.push({ v: current, label: 'Every ' + current + ' seconds' });
      choices.sort(function (a, b) { return a.v - b.v; });
    }
    return choices;
  }

  // pushSecretRow is a push address or token. GoProxy never sends the saved
  // value back: the empty field says that there is one, and Remove clears it.
  function pushSecretRow(id, label, sub, saved, host, placeholder) {
    return '<div class="setting-row setting-row-stack"><div class="setting-label">' + escapeHtml(label) +
      '<span class="setting-sub">' + escapeHtml(sub + (saved ? ' Leave empty to keep the saved one.' : '')) + '</span></div>' +
      '<div class="setting-control push-secret"><input class="field-input" id="' + id + '" type="' + (id === 'set-push-gotify-token' ? 'password' : 'text') + '" autocomplete="off" aria-label="' + escapeHtml(label) +
      '" placeholder="' + escapeHtml(saved ? 'saved' + (host ? ' (' + host + ')' : '') : placeholder) + '" value="">' +
      (saved ? '<button type="button" class="btn btn-secondary btn-sm" data-push-remove="' + id + '">Remove</button>' : '') + '</div></div>';
  }

  // alertMinuteOptions are the choices of an alert's delay (-1 is off). A value
  // set through the API that is not in the list is added.
  function alertMinuteOptions(current) {
    var cur = current < 0 ? -1 : current;
    var mins = [1, 2, 5, 10, 15, 30, 60];
    if (cur > 0 && mins.indexOf(cur) < 0) mins = mins.concat(cur).sort(function (a, b) { return a - b; });
    return [-1].concat(mins).map(function (m) {
      return '<option value="' + m + '"' + (m === cur ? ' selected' : '') + '>' +
        (m < 0 ? 'Off' : m === 1 ? '1 minute' : m === 60 ? '1 hour' : m + ' minutes') + '</option>';
    }).join('');
  }

  function onOff(on) { return on ? 'On' : 'Off'; }

  // machineCheckOptions renders the "Check Remote PCs" choices. A value set
  // through the API that is not in the list is added, so it is still shown.
  function machineCheckOptions(current) {
    return machineCheckChoices(current).map(function (o) {
      return '<option value="' + o.v + '"' + (current === o.v ? ' selected' : '') + '>' + escapeHtml(o.label) + '</option>';
    }).join('');
  }

  // backupBtn renders a backup action row.
  function backupBtn(id, title, sub, iconName) {
    return '<button type="button" class="backup-btn" id="' + id + '">' + icon(iconName || 'download', 16) +
      '<span><span class="backup-title">' + escapeHtml(title) + '</span>' +
      '<span class="backup-sub">' + escapeHtml(sub) + '</span></span></button>';
  }

  // dataDirLabel: the core's data directory. The web app is same-origin with
  // the daemon; the standard path is ~/.config/goproxy (the snapshot does not
  // expose it). There is no xdg-open on the web.
  function dataDirLabel() {
    if (state.data && state.data.dataDir) return state.data.dataDir;
    return '~/.config/goproxy';
  }

  // wireSettingsView binds every settings control. Saves PUT only the changed
  // keys (the server applies PATCH semantics: omitted keys keep their value,
  // blank secrets keep the stored secret), then refresh + toast.
  var settingsLogOpen = false;

  function wireSettingsView(d) {
    var s = (d && d.settings) || {};

    function saveSettings(patch) {
      var next = {};
      Object.keys(patch).forEach(function (k) { next[k] = patch[k]; });
      return api.put('/api/settings', next).then(function () {
        // Force re-render even if a toggle still has focus: the checkbox
        // change must be visible immediately. The global onState guard now
        // exempts checkbox/radio, but blurring here makes it explicit and
        // also covers the save-via-button path.
        try {
          if (document.activeElement && document.activeElement.blur) document.activeElement.blur();
        } catch (_) {}
        return state.refresh();
      }).then(function () {
        toast('Saved', 'success');
      }).catch(function (err) {
        toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      });
    }

    wireOpencodeCard(saveSettings);

    // --- proxy port ---
    var portField = $('#set-proxy-port');
    if (portField) portField.addEventListener('change', function () {
      var v = parseInt(portField.value, 10);
      if (isNaN(v) || v < 1 || v > 65535) {
        toast('Port must be 1\u201365535', 'error');
        portField.value = (state.data && state.data.settings && state.data.settings.proxyPort) || 4880;
        return;
      }
      saveSettings({ proxyPort: v }).then(function () {
        var p = (state.data && state.data.settings && state.data.settings.proxyPort) || v;
        var hint = $('#set-baseurl-hint');
        if (hint) {
          hint.childNodes[0].nodeValue = '"baseURL": "http://127.0.0.1:' + p + '" ';
          var copyBtn = $('.mono-copy', hint);
          if (copyBtn) copyBtn.setAttribute('data-copy', 'http://127.0.0.1:' + p);
        }
      });
    });

    // --- switch threshold slider (save on release) ---
    var slider = $('#set-threshold');
    if (slider) {
      var thVal = $('#set-threshold-val');
      slider.addEventListener('input', function () {
        var p = Math.round(parseFloat(slider.value) * 100);
        slider.style.setProperty('--range-pct', ((parseFloat(slider.value) - 0.50) / 0.50 * 100) + '%');
        if (thVal) thVal.textContent = p + '%';
      });
      slider.addEventListener('change', function () {
        var v = parseFloat(slider.value);
        if (isFinite(v)) saveSettings({ switchThreshold: v });
      });
      // set the initial fill
      slider.style.setProperty('--range-pct', ((parseFloat(slider.value) - 0.50) / 0.50 * 100) + '%');
    }

    // --- poll interval ---
    var shrinkSel = $('#set-shrink-images');
    if (shrinkSel) shrinkSel.addEventListener('change', function () {
      saveSettings({ shrinkImages: shrinkSel.value });
    });

    var pollSel = $('#set-poll-interval');
    if (pollSel) pollSel.addEventListener('change', function () {
      var v = parseInt(pollSel.value, 10);
      if (!isNaN(v)) saveSettings({ pollIntervalSec: v });
    });

    // --- Remote PCs check interval (applies on the next tick, no reload) ---
    var mcSel = $('#set-machine-check');
    if (mcSel) mcSel.addEventListener('change', function () {
      var v = parseInt(mcSel.value, 10);
      if (!isNaN(v)) saveSettings({ machineCheckSec: v });
    });
    var tsAllow = $('#set-allow-tailscale');
    if (tsAllow) tsAllow.addEventListener('change', function () {
      saveSettings({ allowTailscale: !!tsAllow.checked });
    });
    var compactAt = $('#set-compact-at');
    if (compactAt) compactAt.addEventListener('change', function () {
      var v = parseInt(compactAt.value, 10);
      saveSettings({ compactAtTokens: (!isNaN(v) && v > 0) ? v : 0 });
    });

    // --- re-check quotas ---
    var qwSel = $('#set-quota-wait');
    if (qwSel) qwSel.addEventListener('change', function () {
      var v = parseInt(qwSel.value, 10);
      if (!isNaN(v)) saveSettings({ quotaWaitHours: v });
    });

    var recheck = $('#set-recheck');
    if (recheck) recheck.addEventListener('click', function () {
      recheck.classList.add('is-loading');
      recheck.disabled = true;
      api.post('/api/actions/recheck').then(function () {
        return state.refresh();
      }).then(function () {
        toast('Quota re-check scheduled', 'success');
      }).catch(function () {
        toast('Re-check failed', 'error');
      }).finally(function () {
        recheck.classList.remove('is-loading');
        recheck.disabled = false;
      });
    });

    // --- generic switches ---
    var switchIds = {
      'set-autostart': 'autostart',
      'set-notifications': 'notifications',
      'set-capture': 'captureBodies',
      'set-capture-resp': 'captureResponses'
    };
    Object.keys(switchIds).forEach(function (id) {
      var el = $('#' + id);
      if (!el) return;
      el.addEventListener('change', function () {
        var patch = {};
        patch[switchIds[id]] = el.checked;
        saveSettings(patch);
      });
    });

    // --- low-write mode: switch and memory total (nested, so not in switchIds) ---
    var lwSwitch = $('#set-lowwrite');
    if (lwSwitch) lwSwitch.addEventListener('change', function () {
      saveSettings({ lowWrite: { enabled: lwSwitch.checked } });
    });
    var lwMB = $('#set-lowwrite-mb');
    if (lwMB) lwMB.addEventListener('change', function () {
      var v = parseInt(lwMB.value, 10);
      if (isNaN(v) || v < 32 || v > 200) {
        toast('Memory must be 32 to 200 MB', 'error');
        var cur = (state.data && state.data.settings && state.data.settings.lowWrite) || {};
        lwMB.value = cur.memoryMB || 200;
        return;
      }
      saveSettings({ lowWrite: { memoryMB: v } });
    });

    // --- daemon log: fetched when the card opens, and on Refresh ---
    var logCard = $('#set-log');
    var logView = $('#set-log-view');
    var logRefresh = $('#set-log-refresh');
    var logStatus = $('#set-log-status');
    function loadLog() {
      if (!logView) return;
      if (logRefresh) logRefresh.disabled = true;
      if (logStatus) logStatus.textContent = 'Loading\u2026';
      api.get('/api/logs?n=500').then(function (res) {
        var lines = (res && res.lines) || [];
        logView.textContent = lines.length ? lines.join('\n') : 'The log is empty.';
        logView.scrollTop = logView.scrollHeight;
        if (logStatus) logStatus.textContent = lines.length + ' lines';
      }).catch(function () {
        if (logStatus) logStatus.textContent = 'Could not load the log.';
      }).finally(function () {
        if (logRefresh) logRefresh.disabled = false;
      });
    }
    // The page redraws when settings change; an open log stays open.
    if (logCard) {
      logCard.open = settingsLogOpen;
      if (settingsLogOpen) loadLog();
      logCard.addEventListener('toggle', function () {
        if (logCard.open && !settingsLogOpen) loadLog();
        settingsLogOpen = logCard.open;
      });
    }
    if (logRefresh) logRefresh.addEventListener('click', loadLog);

    // --- numeric fields (bodies MB) ---
    ['set-bodies-mb'].forEach(function (id) {
      var el = $('#' + id);
      if (!el) return;
      el.addEventListener('change', function () {
        var v = parseInt(el.value, 10);
        if (isNaN(v) || v < 1) {
          toast('Value must be at least 1 MB', 'error');
          // Reset to the last good value (don't leave invalid input sitting
          // in the field).
          var s = (state.data && state.data.settings) || {};
          el.value = s.replayMaxBodiesMB || 64;
          return;
        }
        saveSettings({ replayMaxBodiesMB: v });
      });
    });

    // --- global VPN ---
    (function () {
      var en = $('#set-globalvpn-enabled');
      var user = $('#set-globalvpn-user');
      var pass = $('#set-globalvpn-pass');
      var save = $('#set-globalvpn-save');
      var hint = $('#set-globalvpn-hint');
      var country = $('#set-globalvpn-country');
      // Fill the country list once; a later render uses the loaded copy.
      if (country && !vpnCountries && !vpnCountriesLoading) {
        vpnCountriesLoading = true;
        api.get('/api/vpn/countries', { quiet: true }).then(function (res) {
          vpnCountries = (res && res.countries) || [];
          var sel = $('#set-globalvpn-country');
          if (sel) sel.innerHTML = vpnCountryOptions(sel.value);
        }, function () {
          var h = $('#set-globalvpn-hint');
          if (h) h.textContent = 'Could not load NordVPN\'s country list; Any still works.';
        }).then(function () { vpnCountriesLoading = false; });
      }
      // A new country is saved at once when the credentials are saved; the
      // VPNs then reconnect through that country.
      if (country) country.addEventListener('change', function () {
        var cur = (state.data && state.data.settings && state.data.settings.globalVpn) || {};
        if (!cur.hasAuth || !cur.authUser) {
          if (hint) hint.textContent = 'Press Save VPN to keep the country';
          return;
        }
        var value = country.value;
        try { country.blur(); } catch (_) {}
        saveSettings({ globalVpn: { enabled: !!cur.enabled, authUser: cur.authUser, country: value } });
      });
      if (save) save.addEventListener('click', function () {
        var enabled = en ? !!en.checked : false;
        var u = user ? user.value.trim() : '';
        var p = pass ? pass.value : '';
        var cur = (state.data && state.data.settings && state.data.settings.globalVpn) || {};
        var hasAuth = !!cur.hasAuth;
        if (enabled && !u) { toast('Nord service username is required', 'error'); return; }
        if (enabled && !p && !hasAuth) { toast('Nord service password is required', 'error'); return; }
        var gv = { enabled: enabled, country: country ? country.value : (cur.country || '') };
        if (u) gv.authUser = u;
        else if (cur.authUser) gv.authUser = cur.authUser;
        if (p) gv.authPass = p;
        // blank pass + hasAuth → omit so server preserves
        saveSettings({ globalVpn: gv }).then(function () {
          if (hint) hint.textContent = 'Saved';
          if (pass) { pass.value = ''; }
        });
      });
      // Also save on toggle change alone (when creds already saved).
      // Blur so the global onState full re-render isn't suppressed by the
      // activeElement guard (it skips full renders while an INPUT has focus
      // to preserve typing — correct for text fields but not for toggles).
      if (en) en.addEventListener('change', function (ev) {
        var checked = ev && ev.target ? !!ev.target.checked : !!en.checked;
        var cur = (state.data && state.data.settings && state.data.settings.globalVpn) || {};
        var hasAuth = !!cur.hasAuth;
        var hasUser = !!(cur.authUser);
        if (checked && (!hasAuth || !hasUser)) {
          toast('Enter username and password first', 'error');
          en.checked = false;
          return;
        }
        // Release focus so the post-save state.refresh() can re-render
        // the settings grid (showing enabled:false and teardown state).
        // Capture checked first — blur does not change it but we read from
        // the event to avoid any stale reference.
        try { en.blur(); } catch (_) {}
        if (document.activeElement && document.activeElement.blur) {
          try { document.activeElement.blur(); } catch (_) {}
        }
        var u = user ? user.value.trim() : '';
        var gv = { enabled: checked };
        if (u) gv.authUser = u;
        else if (cur.authUser) gv.authUser = cur.authUser;
        var p = pass ? pass.value : '';
        if (p) gv.authPass = p;
        // blank pass → omit so server preserves saved secret (disable must
        // not require re-typing)
        saveSettings({ globalVpn: gv });
      });
    })();

    // --- vision bridge (nested block: merge, don't replace) ---
    function vbBase() {
      var cur = (state.data && state.data.settings && state.data.settings.visionBridge) || {};
      return {
        enabled: !!cur.enabled,
        engine: cur.engine || '',
        effort: cur.effort || '',
        provider: cur.provider || '',
        visionModel: cur.visionModel || '',
        local: (cur.local && cur.local.baseUrl) ? { baseUrl: cur.local.baseUrl, model: cur.local.model || '' } : undefined
      };
    }
    function saveVb(patch) {
      var next = vbBase();
      Object.keys(patch).forEach(function (k) { next[k] = patch[k]; });
      saveSettings({ visionBridge: next });
    }
    var vbEnabled = $('#set-vb-enabled');
    if (vbEnabled) vbEnabled.addEventListener('change', function () {
      saveVb({ enabled: vbEnabled.checked });
    });
    var vbProvider = $('#set-vb-provider');
    if (vbProvider) vbProvider.addEventListener('change', function () {
      var prov = vbProvider.value;
      // Repopulate model dropdown for new provider.
      var snap = (state.data && state.data.visionBridge) || {};
      var pvm2 = (snap.providerVisionModels) || { opencode: ['gpt-5.6-luna', 'gemini-3.7-flash', 'qwen3.7-flash', 'qwen3.8-max', 'glm-5.3', 'mimo-v2.5', 'mimo-v2.5-pro'], commandcode: ['gpt-5.6-luna', 'google/gemini-3.7-flash', 'alibaba/qwen3.7-flash', 'alibaba/qwen3.8-max', 'zai/glm-5.3', 'xiaomi/mimo-v2.5', 'xiaomi/mimo-v2.5-pro'] };
      var list2 = prov ? (pvm2[prov] || []) : [].concat(pvm2.opencode||[]).concat(pvm2.commandcode||[]);
      var seen2={}; var uniq2=[]; for(var j=0;j<list2.length;j++){ if(!seen2[list2[j]]){seen2[list2[j]]=1; uniq2.push(list2[j]);}} list2=uniq2;
      var sel = $('#set-vb-visionmodel');
      if (sel) {
        var curVal = sel.value;
        sel.innerHTML = '<option value="">Auto (cheapest)</option>' + list2.map(function(m){ return '<option value="'+escapeHtml(m)+'">'+escapeHtml(m)+'</option>'; }).join('');
        // Keep previous if still valid
        var found=false; for(var k=0;k<list2.length;k++) if(list2[k]===curVal) found=true;
        sel.value = found ? curVal : '';
      }
      saveVb({ provider: prov });
    });
    var vbVisionModel = $('#set-vb-visionmodel');
    if (vbVisionModel) vbVisionModel.addEventListener('change', function () {
      saveVb({ visionModel: vbVisionModel.value });
    });
    var vbEngine = $('#set-vb-engine');
    if (vbEngine) vbEngine.addEventListener('change', function () {
      saveVb({ engine: vbEngine.value.trim() });
    });
    var vbEffort = $('#set-vb-effort');
    if (vbEffort) vbEffort.addEventListener('change', function () {
      saveVb({ effort: vbEffort.value });
    });
    var vbLocalUrl = $('#set-vb-local-url');
    var vbLocalModel = $('#set-vb-local-model');
    function saveLocal() {
      var url = vbLocalUrl ? vbLocalUrl.value.trim() : '';
      var model = vbLocalModel ? vbLocalModel.value.trim() : '';
      saveVb({ local: url ? { baseUrl: url, model: model } : undefined });
    }
    if (vbLocalUrl) vbLocalUrl.addEventListener('change', saveLocal);
    if (vbLocalModel) vbLocalModel.addEventListener('change', saveLocal);

    // --- tool result aging (nested block: merge, don't replace) ---
    function taBase() {
      var cur = (state.data && state.data.settings && state.data.settings.toolResultAging) || {};
      return {
        enabled: !!cur.enabled,
        minBytes: cur.minBytes || 32768,
        frontier: cur.frontier || 4,
        retentionTtlDays: cur.retentionTtlDays || 0
      };
    }
    function saveTa(patch) {
      var next = taBase();
      Object.keys(patch).forEach(function (k) { next[k] = patch[k]; });
      saveSettings({ toolResultAging: next });
    }
    var taEnabled = $('#set-ta-enabled');
    if (taEnabled) taEnabled.addEventListener('change', function () {
      saveTa({ enabled: taEnabled.checked });
    });
    var taMin = $('#set-ta-minbytes');
    if (taMin) taMin.addEventListener('change', function () {
      var v = parseInt(taMin.value, 10);
      if (isNaN(v) || v < 1024) { toast('Min bytes must be >= 1024', 'error'); return; }
      saveTa({ minBytes: v });
    });
    var taFrontier = $('#set-ta-frontier');
    if (taFrontier) taFrontier.addEventListener('change', function () {
      var v = parseInt(taFrontier.value, 10);
      if (isNaN(v) || v < 1) { toast('Frontier must be >= 1', 'error'); return; }
      saveTa({ frontier: v });
    });
    var taTtl = $('#set-ta-ttl');
    if (taTtl) taTtl.addEventListener('change', function () {
      var v = parseInt(taTtl.value, 10);
      if (isNaN(v) || v < 0 || v > 365) { toast('Retention must be 0..365 days', 'error'); return; }
      saveTa({ retentionTtlDays: v });
    });
    var taPurge = $('#set-ta-purge');
    if (taPurge) taPurge.addEventListener('click', function () {
      api.post('/api/actions/aging/purge').then(function (res) {
        var n = (res && res.purged) || 0;
        confirmDialog('Delete ' + n + ' retained original(s)? This cannot be undone.', { title: 'Purge retained tool results', danger: true, confirmLabel: 'Purge' })
          .then(function (yes) {
            if (!yes) return;
            api.post('/api/actions/aging/purge?yes=1').then(function (r2) {
              toast('Purged ' + ((r2 && r2.purged) || 0) + ' file(s)', 'success');
            }).catch(function () { toast('Purge failed', 'error'); });
          });
      }).catch(function () {
        toast('Purge unavailable (retention disabled?)', 'error');
      });
    });

    // --- kill switch (pause/resume) ---
    var kill = $('#set-killswitch');
    if (kill) kill.addEventListener('change', function () {
      var target = kill.checked ? '/api/actions/pause' : '/api/actions/resume';
      api.post(target).then(function () {
        state.refreshQuiet();
        toast(kill.checked ? 'Routing paused' : 'Routing resumed', 'success');
      }).catch(function () {
        toast('Pause toggle failed', 'error');
        kill.checked = !kill.checked;
      });
    });

    // --- copy buttons (delegated) ---
    $$('#view .mono-copy, #view [data-copy]').forEach(function (btn) {
      btn.addEventListener('click', function () {
        var val = btn.getAttribute('data-copy') || '';
        navigator.clipboard.writeText(val).then(function () {
          toast('Copied', 'success');
        }).catch(function () {
          toast('Copy failed', 'error');
        });
      });
    });
    // --- backup: export config (Blob download) ---
    var expConfig = $('#set-export-config');
    if (expConfig) expConfig.addEventListener('click', function () {
      exportDownload('/api/export/config?keys=0', 'goproxy-config-' + Date.now() + '.json', expConfig);
    });
    var expConfigKeys = $('#set-export-config-keys');
    if (expConfigKeys) expConfigKeys.addEventListener('click', function () {
      exportDownload('/api/export/config?keys=1', 'goproxy-config-' + Date.now() + '.json', expConfigKeys, true);
    });

    // --- backup: import config ---
    var importBtn = $('#set-import-config');
    var importFile = $('#set-import-file');
    if (importBtn && importFile) {
      importBtn.addEventListener('click', function () { importFile.click(); });
      importFile.addEventListener('change', function () {
        var file = importFile.files && importFile.files[0];
        if (!file) return;
        // Destructive: the import REPLACES the entire config. Confirm before
        // reading/POSTing the file.
        if (!window.confirm('Import "' + file.name + '"? This REPLACES the entire current config (accounts, routing, settings, prices).')) {
          importFile.value = '';
          return;
        }
        var reader = new FileReader();
        reader.onload = function () {
          var raw = String(reader.result || '');
          importBtn.classList.add('is-loading');
          importBtn.disabled = true;
          api.post('/api/import/config', raw).then(function () {
            return state.refresh();
          }).then(function () {
            toast('Config imported', 'success');
          }).catch(function (err) {
            toast('Import failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
          }).finally(function () {
            importBtn.classList.remove('is-loading');
            importBtn.disabled = false;
            importFile.value = '';
          });
        };
        reader.readAsText(file);
      });
    }

    // --- phone notifications ---
    var pushSave = $('#set-push-save');
    if (pushSave) pushSave.addEventListener('click', function () {
      // A secret left empty keeps the saved one; null removes it.
      function secret(id) {
        var el = $('#' + id);
        return el.getAttribute('data-removed') ? null : el.value.trim();
      }
      var gotify = $('#set-push-gotify').value.trim();
      saveSettings({
        push: {
          ntfyUrl: secret('set-push-ntfy'),
          gotifyUrl: gotify || null,
          gotifyToken: gotify ? secret('set-push-gotify-token') : null, // no server, no token
          webhookUrl: secret('set-push-webhook'),
          waitMinutes: Number($('#set-push-wait').value),
          skipJobs: !$('#set-push-jobs').checked
        },
        machineAlertMinutes: Number($('#set-push-offline').value)
      });
    });
    $$('[data-push-remove]', viewEl).forEach(function (b) {
      b.addEventListener('click', function () {
        var el = $('#' + b.getAttribute('data-push-remove'));
        el.value = '';
        el.placeholder = 'removed when you save';
        el.setAttribute('data-removed', '1');
        el.addEventListener('input', function () { el.removeAttribute('data-removed'); }, { once: true });
        b.disabled = true;
      });
    });

    // --- theme toggle ---
    var themeSel = $('#set-theme');
    if (themeSel) themeSel.addEventListener('change', function () {
      try { localStorage.setItem('goproxy.theme', themeSel.value); } catch (e) {}
      applyTheme();
    });

    // --- one-click config encryption ---
    var encBtn = $('#set-encrypt-config');
    if (encBtn) encBtn.addEventListener('click', function () {
      encBtn.disabled = true;
      encBtn.classList.add('is-loading');
      var runEncrypt = function () {
        return api.post('/api/actions/encrypt-config', {}).then(function (r) {
          toast(r && r.already ? 'Config is already encrypted' : 'Config encrypted; plaintext backup kept as config.json.bak', 'success');
          return state.refresh();
        });
      };
      runEncrypt().catch(function (err) {
        if (err && err.status === 401 && err.data && err.data.error === 'password required') {
          return mcpAskPassword('Encrypt config', 'Enter the admin password to encrypt config.json.', function (pw) {
            return api.post('/api/auth/verify-password', { password: pw }, { quiet: true });
          }).then(function () { return runEncrypt(); });
        }
        throw err;
      }).catch(function (err) {
        var msg = (err && err.data && err.data.error) || (err && err.message) || 'error';
        toast('Encrypt failed: ' + msg, 'error');
      }).finally(function () {
        if (encBtn) { encBtn.disabled = false; encBtn.classList.remove('is-loading'); }
      });
    });

    // --- backup: export request log + stats ---
    var expReq = $('#set-export-requests');
    if (expReq) expReq.addEventListener('click', function () {
      exportDownload('/api/export/requests?n=0', 'goproxy-requests-' + Date.now() + '.jsonl', expReq);
    });
    var expStats = $('#set-export-stats');
    if (expStats) expStats.addEventListener('click', function () {
      exportDownload('/api/export/stats.json', 'goproxy-stats-' + Date.now() + '.json', expStats);
    });
  }

  // exportDownload fetches an admin export and triggers a Blob download.
  // With secrets=true (config export with keys) the server may ask for the
  // admin password again; a password dialog refreshes that check and retries.
  function exportDownload(url, filename, btn, secrets) {
    btn.classList.add('is-loading');
    btn.disabled = true;
    var finish = function () {
      btn.classList.remove('is-loading');
      btn.disabled = false;
    };
    var go = function () {
      return fetch(url, {
        headers: { Authorization: 'Bearer ' + api.getSession() }
      }).then(function (res) {
        if (!res.ok) {
          return res.text().then(function (text) {
            var data = null;
            try { data = JSON.parse(text); } catch (e) { data = text; }
            var err = new Error('HTTP ' + res.status);
            err.status = res.status;
            err.data = data;
            throw err;
          });
        }
        return res.blob();
      });
    };
    var download = function (blob) {
      saveBlob(blob, filename);
      finish();
    };
    var fail = function (err) {
      var msg = (err && err.data && (typeof err.data.error === 'string' ? err.data.error : (err.data.error.message || ''))) ||
        (err && err.message) || 'error';
      toast('Export failed: ' + msg, 'error');
      finish();
    };
    go().then(download).catch(function (err) {
      if (secrets && err && err.status === 401 && err.data && err.data.error === 'password required') {
        mcpAskPassword('Export config with keys', 'Enter the admin password to export account keys.', function (pw) {
          return api.post('/api/auth/verify-password', { password: pw }, { quiet: true });
        }).then(function () {
          return go();
        }).then(download).catch(fail);
        return;
      }
      fail(err);
    });
  }

  // saveBlob hands a file to the browser's downloads.
  function saveBlob(blob, filename) {
    var a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    setTimeout(function () { URL.revokeObjectURL(a.href); a.remove(); }, 500);
    toast('Downloaded ' + filename, 'success');
  }

  // ------------------------------------------------------------------
  // Full backup, restore and the nightly backup (/api/backup)
  // ------------------------------------------------------------------
  // A passphrase lives only in its input field and in the call that needs it.

  // withPassword runs a call. When the server wants the admin password (a login
  // older than 10 minutes), a dialog asks for it and the call is repeated. The
  // promise rejects with {cancelled: true} when that dialog is closed.
  function withPassword(title, hint, call) {
    return call().catch(function (e) {
      if (!(e && e.status === 401)) throw e;
      if (!(e.data && e.data.error === 'password required')) { onUnauthorized(); throw { cancelled: true }; }
      return mcpAskPassword(title, hint, function (pw) {
        return api.post('/api/auth/verify-password', { password: pw }, { quiet: true });
      }).then(call);
    });
  }

  // backupErrText is what to show for a failed call: the server's own words.
  function backupErrText(e) {
    return termErrText(e, e && e.status ? 'It did not work.' : 'GoProxy does not answer. Try again in a moment.');
  }

  var PASSPHRASE_HINT = 'Without the passphrase nobody can open the file, not even you. Keep it somewhere else than on this computer.';

  function passphraseFields(prefix, saved) {
    return machineField(prefix + '-pass', 'Passphrase (at least 10 characters)', 'password', '', saved ? 'saved, leave empty to keep it' : '') +
      machineField(prefix + '-pass2', 'The same passphrase again', 'password', '', '');
  }

  // readPassphrase returns the passphrase of the two fields, or null after
  // saying what is wrong. With mayBeEmpty two empty fields are fine.
  function readPassphrase(prefix, root, mayBeEmpty) {
    var a = $('#' + prefix + '-pass', root).value;
    var b = $('#' + prefix + '-pass2', root).value;
    var problem = '';
    if (!a && !b && mayBeEmpty) return '';
    if (Array.from(a).length < 10) problem = 'The passphrase needs at least 10 characters.';
    else if (a !== b) problem = 'The two passphrases are not the same.';
    errShow(prefix + '-err', root, problem);
    return problem ? null : a;
  }

  // dialogBusy blocks the main button of a dialog while its call runs.
  function dialogBusy(dlg, on) {
    var b = dlg.overlay.querySelector('.modal-footer .btn-primary, .modal-footer .btn-danger');
    if (!b) return;
    b.disabled = on;
    b.classList.toggle('is-loading', on);
  }

  function openBackupDialog() {
    var body = document.createElement('div');
    body.innerHTML = '<p class="term-pw-hint">You get one encrypted file with everything: accounts and keys, users, Remote PCs, settings, sessions, statistics and the login.</p>' +
      passphraseFields('backup', false) +
      '<p class="setting-note">' + escapeHtml(PASSPHRASE_HINT) + '</p>' +
      '<div class="machine-dlg-err" id="backup-err" role="alert" hidden></div>';
    var dlg = openModal('Back up now', body, {
      width: '460px', dismissible: false,
      actions: [{ label: 'Cancel' }, {
        label: 'Make the backup', variant: 'btn-primary',
        onClick: function () {
          var phrase = readPassphrase('backup', body, false);
          if (phrase === null) return false;
          dialogBusy(dlg, true);
          withPassword('Back up now', 'Enter the admin password: the file holds all keys.', function () {
            return fetchBackup(phrase);
          }).then(function (file) {
            saveBlob(file.blob, file.name);
            dlg.close();
          }).catch(function (e) {
            if (!(e && e.cancelled)) errShow('backup-err', body, backupErrText(e));
          }).finally(function () { dialogBusy(dlg, false); });
          return false;
        }
      }]
    });
    $('#backup-pass', body).focus();
  }

  // fetchBackup gets the file with the name the server gives it. A download
  // that breaks off rejects, so half a file is never saved.
  function fetchBackup(passphrase) {
    return fetch('/api/backup/create', {
      method: 'POST',
      headers: { Authorization: 'Bearer ' + api.getSession(), 'Content-Type': 'application/json' },
      body: JSON.stringify({ passphrase: passphrase })
    }).then(function (res) {
      if (!res.ok) {
        return res.json().catch(function () { return null; }).then(function (data) { throw { status: res.status, data: data }; });
      }
      var m = /filename="([^"]+)"/.exec(res.headers.get('Content-Disposition') || '');
      return res.blob().then(function (blob) { return { blob: blob, name: m ? m[1] : 'goproxy.gpbackup' }; });
    });
  }

  function sendBackup(path, file, passphrase) {
    var form = new FormData();
    form.append('passphrase', passphrase); // the server reads it first
    form.append('file', file);
    return api.post(path, form, { quiet: true });
  }

  function openRestoreDialog() {
    var body = document.createElement('div');
    body.innerHTML = '<p class="term-pw-hint">Choose a backup file. GoProxy first shows what is in it and changes nothing.</p>' +
      machineField('restore-file', 'Backup file (its name ends with .gpbackup)', 'file', '', '') +
      machineField('restore-pass', 'Passphrase of the backup', 'password', '', '') +
      '<div class="machine-dlg-err" id="restore-err" role="alert" hidden></div>';
    var dlg = openModal('Restore a backup', body, {
      width: '460px', dismissible: false,
      actions: [{ label: 'Cancel' }, {
        label: 'Check the file', variant: 'btn-primary',
        onClick: function () {
          var file = $('#restore-file', body).files[0];
          var phrase = $('#restore-pass', body).value;
          errShow('restore-err', body, !file ? 'Choose the backup file.' : !phrase ? 'Enter the passphrase.' : '');
          if (!file || !phrase) return false;
          dialogBusy(dlg, true);
          withPassword('Restore a backup', 'Enter the admin password of this GoProxy.', function () {
            return sendBackup('/api/backup/check', file, phrase);
          }).then(function (what) {
            dlg.close();
            confirmRestore(what, file, phrase);
          }).catch(function (e) {
            if (!(e && e.cancelled)) errShow('restore-err', body, backupErrText(e));
          }).finally(function () { dialogBusy(dlg, false); });
          return false;
        }
      }]
    });
    $('#restore-file', body).focus();
  }

  // confirmRestore shows what the check has found; its button replaces all.
  function confirmRestore(what, file, passphrase) {
    function row(label, value) {
      return '<div class="dl-row"><span class="dl-label">' + escapeHtml(label) + '</span><span class="dl-value">' + escapeHtml(String(value)) + '</span></div>';
    }
    var body = document.createElement('div');
    body.innerHTML = row('Made on', fmtDateTime(what.created)) + (what.computer ? row('Computer', what.computer) : '') +
      row('GoProxy version', what.version) + row('Accounts', what.accounts) + row('Users', what.users) +
      row('Remote PCs', what.pcs) + row('Requests in the statistics', Number(what.requests || 0).toLocaleString()) +
      (what.notes || []).map(function (n) { return '<p class="setting-note">' + escapeHtml(n) + '</p>'; }).join('') +
      '<p class="confirm-text restore-warn"><strong>This replaces everything in this GoProxy, the login too.</strong> ' +
      'The present files are kept in a folder named before-restore in the data folder. GoProxy restarts, and open requests end.</p>' +
      '<div class="machine-dlg-err" id="restore-go-err" role="alert" hidden></div>';
    var dlg = openModal('What is in the backup', body, {
      width: '480px', dismissible: false,
      actions: [{ label: 'Cancel' }, {
        label: 'Restore and restart', variant: 'btn-danger',
        onClick: function () {
          dialogBusy(dlg, true);
          withPassword('Restore a backup', 'Enter the admin password of this GoProxy.', function () {
            return sendBackup('/api/backup/restore', file, passphrase);
          }).then(function () {
            dlg.close();
            waitForRestart();
          }).catch(function (e) {
            if (!(e && e.cancelled)) errShow('restore-go-err', body, backupErrText(e));
          }).finally(function () { dialogBusy(dlg, false); });
          return false;
        }
      }]
    });
  }

  // waitForRestart waits until GoProxy answers and no longer knows this login:
  // then it is the new one.
  function waitForRestart() {
    state.disconnect();
    var body = document.createElement('div');
    body.innerHTML = '<p class="confirm-text" role="status">GoProxy restarts with the backup. This can take half a minute.</p>';
    var dlg = openModal('Restarting\u2026', body, {});
    dlg.setDismissible(false);
    var began = Date.now();
    (function look() {
      api.probeSession().then(function (s) {
        if (!s.valid && !s.unreachable) {
          dlg.close();
          api.clearSession();
          state.data = null;
          showLogin('The backup is restored. Log in with the user name and password from the backup.');
          $('#login-username').value = '';
          return;
        }
        if (Date.now() - began > 90000) {
          $('.confirm-text', body).textContent = 'GoProxy does not answer yet. Look at its log on the computer it runs on. This page goes on trying.';
        }
        setTimeout(look, 1000);
      });
    })();
  }

  // The first page of an empty GoProxy offers a restore as well.
  var RESTORE_BUTTON = '<button type="button" class="btn btn-secondary" data-restore-backup>Restore a backup</button>';
  document.addEventListener('click', function (e) {
    if (e.target.closest && e.target.closest('[data-restore-backup], #set-backup-restore')) openRestoreDialog();
  });

  // wireBackup fills the nightly part of the Backup card.
  function wireBackup() {
    var now = $('#set-backup-now');
    if (now) now.addEventListener('click', openBackupDialog);
    var box = $('#set-nightly');
    if (!box) return;
    var n = {};

    function statusHTML() {
      if (!n.enabled) return '';
      if (n.error) return '<p class="machine-dlg-err">The last try did not work: ' + escapeHtml(n.error) + '. GoProxy tries again every hour.</p>';
      return '<p class="setting-note">' + (n.last ? 'Last backup: ' + escapeHtml(fmtDateTime(n.last)) : 'No backup in this folder yet.') + '</p>';
    }
    function draw() {
      setDiscValue('set:backup', !n.enabled ? '' : n.error ? 'Failed' : 'Every night');
      box.innerHTML = settingsSwitchRow('set-nightly', 'Back up every night', 'At 3:00, or when GoProxy runs again after that.', !!n.enabled) +
        '<div id="set-nightly-form"' + (n.enabled ? '' : ' hidden') + '>' +
        '<div class="setting-row"><div class="setting-label">Backups to keep<span class="setting-sub">Older ones are deleted. Only files the nightly backup made.</span></div>' +
        '<div class="setting-control"><input type="number" class="field-input num-input" id="set-nightly-keep" aria-label="Backups to keep" min="1" max="365" value="' + escapeHtml(String(n.keep || 7)) + '"></div></div>' +
        '<div class="setting-row setting-row-stack"><div class="setting-label">Folder<span class="setting-sub">Best on another disk: a backup is lost with the disk it is on.</span></div>' +
        '<div class="setting-control push-secret"><input type="text" class="field-input" id="set-nightly-folder" aria-label="Folder" placeholder="' + escapeHtml(n.defaultFolder || '') + '" value="' + escapeHtml(n.folder || '') + '"></div></div>' +
        passphraseFields('nightly', n.passphraseSet) +
        '<p class="setting-note">' + escapeHtml(PASSPHRASE_HINT) + '</p>' + statusHTML() +
        '<div class="machine-dlg-err" id="nightly-err" role="alert" hidden></div>' +
        '<div class="log-tools"><button class="btn btn-primary btn-sm" id="set-nightly-save">' + icon('check', 13) + ' Save</button></div></div>';
      $('#set-nightly', box).addEventListener('change', function () {
        $('#set-nightly-form', box).hidden = !this.checked;
        // Off needs no form; on waits for Save, which has the passphrase.
        if (!this.checked && n.enabled) save({ enabled: false, keep: n.keep, folder: n.folder || '' }, 'Nightly backup is off');
      });
      $('#set-nightly-save', box).addEventListener('click', function () {
        var phrase = readPassphrase('nightly', box, n.passphraseSet);
        if (phrase === null) return;
        save({
          enabled: true, passphrase: phrase,
          keep: Number($('#set-nightly-keep', box).value), folder: $('#set-nightly-folder', box).value.trim()
        }, 'Nightly backup saved');
      });
    }
    function show(res) { n = (res && res.nightly) || {}; if (document.body.contains(box)) draw(); }
    function load() { return api.get('/api/backup', { quiet: true }).then(show); }
    function save(change, done) {
      var btn = $('#set-nightly-save', box);
      btn.disabled = true;
      withPassword('Nightly backup', 'Enter the admin password to change the backup.', function () {
        return api.put('/api/backup/nightly', change, { quiet: true });
      }).then(function (res) {
        show(res);
        toast(done, 'success');
        // The first backup is made at once: show how it went.
        if (change.enabled) setTimeout(function () { if (document.body.contains(box)) load().catch(function () {}); }, 4000);
      }).catch(function (e) {
        btn.disabled = false;
        if (!change.enabled) $('#set-nightly', box).checked = true;
        $('#set-nightly-form', box).hidden = false;
        if (!(e && e.cancelled)) errShow('nightly-err', box, backupErrText(e));
      });
    }
    load().catch(function (e) { box.innerHTML = '<p class="setting-note">' + escapeHtml(backupErrText(e)) + '</p>'; });
  }

  // ------------------------------------------------------------------
  // Models (Phase 6): Best Price | OpenCode Go | Command Code views.
  // ------------------------------------------------------------------
  var modelsPane = 'best'; // 'best' | 'opencode' | 'commandcode' | 'opendesign'

  var MODEL_DISPLAY_NAMES = {
    'grok-4.5': 'Grok 4.5', 'gpt-5.6-luna': 'GPT 5.6 Luna', 'glm-5.3': 'GLM-5.3',
    'glm-5.2': 'GLM-5.2', 'glm-5.1': 'GLM-5.1', 'glm-5': 'GLM-5',
    'kimi-k3': 'Kimi K3', 'kimi-k2.7-code': 'Kimi K2.7 Code', 'kimi-k2.6': 'Kimi K2.6',
    'kimi-k2.5': 'Kimi K2.5', 'deepseek-v4-pro': 'DeepSeek V4 Pro',
    'deepseek-v4-flash': 'DeepSeek V4 Flash', 'deepseek-v4.1-flash': 'DeepSeek V4.1 Flash',
    'glm-5.3-flash': 'GLM-5.3 Flash',
    'mimo-v2.5': 'MiMo V2.5', 'mimo-v2.5-pro': 'MiMo V2.5 Pro', 'mimo-v2.6-pro': 'MiMo V2.6 Pro',
    'minimax-m3': 'MiniMax M3',
    'minimax-m2.7': 'MiniMax M2.7', 'minimax-m2.5': 'MiniMax M2.5',
    'qwen3.8-max': 'Qwen3.8 Max', 'qwen3.7-max': 'Qwen3.7 Max',
    'qwen3.7-plus': 'Qwen3.7 Plus', 'qwen3.6-plus': 'Qwen3.6 Plus', 'hy3': 'Hy3'
  };

  function modelDisplayName(model) {
    return MODEL_DISPLAY_NAMES[model] || model;
  }

  // modelProtocol: the upstream protocol for a model id.
  function modelProtocol(model) {
    var d = state.data;
    if (!d) return 'chat';
    var mc = (d.modelCatalog || {})[model];
    if (mc && mc.protocol) return mc.protocol;
    return (d.modelProtocols && d.modelProtocols[model]) || 'chat';
  }

  // modelEndpoint: the docs catalog upstream endpoint for a model, or the
  // protocol-derived default.
  function modelEndpoint(model, protocol) {
    var d = state.data;
    var mc = d && d.modelCatalog && d.modelCatalog[model];
    if (mc && mc.endpoint) return mc.endpoint;
    var paths = { responses: '/v1/responses', chat: '/v1/chat/completions', messages: '/v1/messages' };
    return 'https://opencode.ai/zen/go' + (paths[protocol] || paths.chat);
  }

  function modelSdkPackage(model) {
    var d = state.data;
    var mc = d && d.modelCatalog && d.modelCatalog[model];
    return (mc && mc.sdkPackage) || null;
  }

  // openPriceFor: the OpenCode price row for a model id (docs first tier
  // wins, then the flat table).
  function openPriceFor(model) {
    var d = state.data;
    if (!d) return null;
    var mc = d.modelCatalog && d.modelCatalog[model];
    if (mc && mc.tiers && mc.tiers.length) {
      var t = mc.tiers[0];
      return { input: t.in, output: t.out, cacheRead: t.cacheRead, cacheWrite: t.cacheWrite, u: t.u };
    }
    return (d.prices && d.prices[model]) || null;
  }

  // ccEntryFor: the Command Code catalog entry for a slug.
  function ccEntryFor(slug) {
    var d = state.data;
    var list = (d && d.commandCatalog) || [];
    for (var i = 0; i < list.length; i++) {
      if (list[i].slug === slug) return list[i];
    }
    return null;
  }

  // ccPriceFor: the Command Code price as a {input,output,cacheRead,u} row
  // (null when the model is unpriced, e.g. the free tier).
  function ccPriceFor(slug) {
    var e = ccEntryFor(slug);
    if (!e || (e.input <= 0 && e.output <= 0)) return null;
    return { input: e.input, output: e.output, cacheRead: e.cacheRead, cacheWrite: e.cacheWrite || 0, u: e.monthly };
  }

  // ccSlugForOpen: normalized-name match of an OpenCode id to a CC slug.
  function ccSlugForOpen(openModel) {
    var d = state.data;
    var list = (d && d.commandCatalog) || [];
    var target = state.normalizeModel(openModel);
    for (var i = 0; i < list.length; i++) {
      if (state.normalizeModel(list[i].slug) === target) return list[i].slug;
    }
    return null;
  }

  // openModelForCommand: normalized-name match of a CC slug to an OpenCode id.
  function openModelForCommand(slug) {
    var d = state.data;
    var models = (d && d.models) || [];
    var target = state.normalizeModel(slug);
    for (var i = 0; i < models.length; i++) {
      if (state.normalizeModel(models[i]) === target) return models[i];
    }
    return null;
  }

  // odEntryFor: the Open-Design catalog entry for a model id (normalized
  // match, so "open-design/DeepSeek-V4.1 Flash" finds "deepseek-v4.1-flash").
  function odEntryFor(id) {
    var d = state.data;
    var list = (d && d.openDesignModels) || [];
    var target = state.normalizeModel(id);
    for (var i = 0; i < list.length; i++) {
      if (state.normalizeModel(list[i].id) === target) return list[i];
    }
    return null;
  }

  // odPriceFor: the Open-Design list price as a {input,output,cacheRead,u}
  // row (null when GoProxy has no price for the model). Open-Design bills in
  // credits, so there is no monthly dollar allowance (u = 0).
  function odPriceFor(id) {
    var e = odEntryFor(id);
    if (!e || e.priceIn === null || e.priceIn === undefined) return null;
    return { input: e.priceIn, output: e.priceOut, cacheRead: e.priceCacheRead, cacheWrite: 0, u: 0 };
  }

  // winnerFor picks the cheapest provider among the priced ones: lower
  // input+output wins; a tie goes to the higher monthly allowance. Returns
  // 'oc' | 'cc' | 'od' or null when nothing is priced.
  function winnerFor(prices) {
    var best = null;
    var bestSum = Infinity;
    var bestU = -1;
    ['oc', 'cc', 'od'].forEach(function (p) {
      var pr = prices[p];
      if (!pr) return;
      var sum = Number(pr.input) + Number(pr.output);
      var u = Number(pr.u) || 0;
      if (best === null || sum < bestSum - 0.001 || (Math.abs(sum - bestSum) <= 0.001 && u > bestU)) {
        best = p;
        bestSum = sum;
        bestU = u;
      }
    });
    return best;
  }

  // routingForModel: the routing rule for a model id (exact or normalized
  // match, with the wildcard fallback) → {pinned, chainNames, wildcard}.
  function routingForModel(model, d) {
    d = d || state.data;
    var rules = (d && d.routing && d.routing.rules) || [];
    var names = {};
    ((d && d.accounts) || []).forEach(function (a) { names[a.id] = a.name; });
    var groups = state.groupsForModel ? state.groupsForModel(model) : [];
    var wildcard = null;
    var pinned = null;
    var target = state.normalizeModel(model);
    rules.forEach(function (r) {
      if (r.model === '*') wildcard = r;
      else if (r.model === model || state.normalizeModel(r.model) === target) pinned = r;
    });
    if (pinned && pinned.chain && pinned.chain.length) {
      return {
        pinned: true,
        chain: pinned.chain.map(function (id) { return names[id] || id; }),
        label: 'Pinned to: ' + pinned.chain.map(function (id) { return names[id] || id; }).join(', '),
        wildcard: false,
        groups: groups
      };
    }
    if (groups.length) {
      return {
        pinned: false,
        chain: [],
        label: 'Provider group: ' + groups.map(function (g) { return g.name; }).join(', '),
        wildcard: !!wildcard,
        groups: groups
      };
    }
    return {
      pinned: false,
      chain: [],
      label: wildcard ? 'Global order (*)' : 'Global order',
      wildcard: !!wildcard,
      groups: []
    };
  }

  // servingAccountFor: the account currently serving a model (first healthy
  // candidate of a pinned chain; else the first healthy account of the
  // provider groups covering the model; else preferred, else global order).
  function servingAccountFor(model, d) {
    d = d || state.data;
    var rules = (d && d.routing && d.routing.rules) || [];
    var pinned = null;
    var target = state.normalizeModel(model);
    rules.forEach(function (r) {
      if (r.model !== '*' && (r.model === model || state.normalizeModel(r.model) === target)) pinned = r;
    });
    var healthy = function (id) {
      var a = state.accountById(id);
      return a && a.enabled && !a.invalid && a.state !== 'rate-limited';
    };
    if (pinned && pinned.chain && pinned.chain.length) {
      for (var i = 0; i < pinned.chain.length; i++) {
        if (healthy(pinned.chain[i])) {
          var ac = state.accountById(pinned.chain[i]);
          return ac ? (ac.name || ac.id) : pinned.chain[i];
        }
      }
      var first = state.accountById(pinned.chain[0]);
      return first ? (first.name || first.id) : pinned.chain[0];
    }
    // Provider groups: the first healthy member of the first matching group.
    var groups = state.groupsForModel ? state.groupsForModel(model) : [];
    for (var g = 0; g < groups.length; g++) {
      var members = (groups[g].accounts || []);
      for (var k = 0; k < members.length; k++) {
        if (healthy(members[k])) {
          var ga = state.accountById(members[k]);
          return ga ? (ga.name || ga.id) : members[k];
        }
      }
    }
    var pref = d && d.routing && d.routing.preferred;
    if (pref) {
      var p = state.accountById(pref);
      if (p) return p.name || p.id;
    }
    var order = (d && d.routing && d.routing.order) || [];
    for (var j = 0; j < order.length; j++) {
      var a2 = state.accountById(order[j]);
      if (a2) return a2.name || a2.id;
    }
    return null;
  }

  // configHintFor: the "How to configure" column text.
  function configHintFor(model, d) {
    var r = routingForModel(model, d);
    if (r.pinned) return 'pinned \u2192 ' + r.chain.join(', ');
    return r.label === 'Global order (*)' ? 'global order (*)' : 'global order';
  }

  // fmtPrice: $2.00 / $15 / $0.0028 / — (zero or missing).
  function fmtPrice(v) {
    var x = Number(v);
    if (!isFinite(x) || x <= 0) return '\u2014';
    if (x % 1 === 0 && x < 100) return '$' + x;
    if (x < 0.01) return '$' + x;
    return '$' + x.toFixed(2);
  }

  // PROV_NAME / PROV_TAG: the three providers shown on the Models page.
  var PROV_NAME = { oc: 'OpenCode Go', cc: 'Command Code', od: 'Open-Design' };
  var PROV_TAG = { oc: 'OC', cc: 'CC', od: 'OD' };

  // noPriceHtml / notOfferedHtml: the muted placeholders that replace a bare
  // dash, each with a tooltip saying why the cell is empty.
  function noPriceHtml(why) {
    return '<span class="np" title="' + escapeHtml(why || 'No price for this model') + '">no price</span>';
  }
  function notOfferedHtml(prov) {
    return '<span class="np" title="' + escapeHtml(prov + ' does not offer this model') + '">not offered</span>';
  }

  // priceHtml renders one per-1M value, or the "no price" placeholder.
  function priceHtml(v, why) {
    var x = Number(v);
    if (!isFinite(x) || x <= 0) return noPriceHtml(why);
    return escapeHtml(fmtPrice(x));
  }

  // hasODAccount: whether any open-design account is configured.
  function hasODAccount(d) {
    return ((d && d.accounts) || []).some(function (a) { return a.provider === 'open-design'; });
  }

  // providerGroups joins the three catalogs by normalized model name. Each
  // group holds the OpenCode id, the Command Code slug and the Open-Design id
  // (each null when that provider does not serve the model).
  function providerGroups(d) {
    var groups = {};
    var order = [];
    function slot(k) {
      if (!groups[k]) {
        groups[k] = { key: k, oc: null, cc: null, od: null };
        order.push(k);
      }
      return groups[k];
    }
    ((d && d.models) || []).forEach(function (m) {
      var g = slot(state.normalizeModel(m));
      if (!g.oc) g.oc = m;
    });
    ((d && d.commandCatalog) || []).forEach(function (e) {
      if (!e || !e.slug) return;
      var g = slot(state.normalizeModel(e.slug));
      if (!g.cc) g.cc = e.slug;
    });
    ((d && d.openDesignModels) || []).forEach(function (e) {
      if (!e || !e.id) return;
      // Open-Design build suffixes (deepseek-v4.1-flash-1214) are the same
      // model GoProxy serves for the plain id, so they join its row.
      var g = slot(state.normalizeModel(e.id.replace(/-\d{4}$/, '')));
      if (!g.od) g.od = e.id;
    });
    return order.map(function (k) { return groups[k]; });
  }

  // groupCount is how many providers serve a group.
  function groupCount(g) {
    return (g.oc ? 1 : 0) + (g.cc ? 1 : 0) + (g.od ? 1 : 0);
  }

  // rowFromGroup turns a provider group into one table row: the member
  // prices, the winner (Best Price) and the id used for the detail dialog.
  function rowFromGroup(g) {
    var members = {
      oc: g.oc ? { id: g.oc, price: openPriceFor(g.oc) } : null,
      cc: g.cc ? { slug: g.cc, price: ccPriceFor(g.cc), entry: ccEntryFor(g.cc) } : null,
      od: g.od ? { id: g.od, price: odPriceFor(g.od), entry: odEntryFor(g.od) } : null
    };
    var prices = {
      oc: members.oc && members.oc.price,
      cc: members.cc && members.cc.price,
      od: members.od && members.od.price
    };
    return {
      key: g.key,
      model: g.oc || g.cc || g.od,
      members: members,
      shared: groupCount(g) >= 2,
      winner: winnerFor(prices),
      anyPrice: !!(prices.oc || prices.cc || prices.od)
    };
  }

  // buildModelRows assembles the sorted rows for the active pane. Rows on
  // two or more providers come first, then single-provider rows.
  function buildModelRows(d) {
    d = d || state.data;
    var groups = providerGroups(d);
    var byKey = function (a, b) { return a.key < b.key ? -1 : (a.key > b.key ? 1 : 0); };
    var shared = groups.filter(function (g) { return groupCount(g) >= 2; }).sort(byKey);
    var single = groups.filter(function (g) { return groupCount(g) === 1; }).sort(byKey);
    var ordered = shared.concat(single);

    var pick = function (prov) {
      return ordered.filter(function (g) { return g[prov]; }).map(rowFromGroup);
    };
    if (modelsPane === 'opencode') return pick('oc');
    if (modelsPane === 'commandcode') return pick('cc');
    if (modelsPane === 'opendesign') {
      return groups.filter(function (g) { return g.od; }).sort(byKey).map(rowFromGroup);
    }
    // Best Price: shared rows (with at least one price), then single-provider
    // rows grouped OC, CC, OD.
    var out = shared.map(rowFromGroup).filter(function (r) { return r.anyPrice; });
    ['oc', 'cc', 'od'].forEach(function (prov) {
      single.filter(function (g) { return g[prov]; }).forEach(function (g) {
        out.push(rowFromGroup(g));
      });
    });
    return out;
  }

  // rowName is the display name of a row (OpenCode docs name first).
  function rowName(row) {
    var mem = row.members;
    if (mem.oc && mem.oc.id && modelCatalogName(mem.oc.id)) return modelCatalogName(mem.oc.id);
    if (mem.cc && mem.cc.entry && mem.cc.entry.name) return mem.cc.entry.name;
    if (mem.od && mem.od.entry && mem.od.entry.name) return mem.od.entry.name;
    if (mem.oc) return modelDisplayName(mem.oc.id);
    if (mem.cc) return modelDisplayName(state.bareModel(mem.cc.slug));
    return mem.od ? mem.od.id : row.model;
  }

  function modelCatalogName(id) {
    var d = state.data;
    var mc = d && d.modelCatalog && d.modelCatalog[id];
    return (mc && mc.displayName) || '';
  }

  // rowFacts renders the context / vision / tier chips of a row.
  function rowFacts(row) {
    var mem = row.members;
    var mc = mem.oc && state.data && state.data.modelCatalog ? state.data.modelCatalog[mem.oc.id] : null;
    var ctx = (mc && mc.contextWindow) || (mem.cc && mem.cc.entry && mem.cc.entry.contextWindow) ||
      (mem.od && mem.od.entry && mem.od.entry.contextWindow) || 0;
    var vision = (mc && mc.vision) || (mem.cc && mem.cc.entry && mem.cc.entry.vision) || false;
    var html = '';
    if (ctx) html += '<span class="tier-chip chip-muted">' + escapeHtml(fmtCtx(ctx)) + ' ctx</span>';
    if (vision) html += '<span class="tier-chip chip-muted">vision</span>';
    return html;
  }

  // metricHtml renders one provider's value for a metric key (input, output,
  // cacheRead, or u = monthly allowance). Open-Design shows its credit
  // multiplier in the monthly column.
  function metricHtml(prov, mem, metric) {
    if (prov === 'od' && metric === 'u') {
      var e = mem.entry;
      var mult = e ? e.multiplier : 1;
      return '<span title="Share of the list price that counts against your Open-Design plan">×' + escapeHtml(String(mult)) + ' credits</span>';
    }
    var why = prov === 'od' ? 'GoProxy has no price for this model yet' : 'No public price for this model';
    if (!mem.price) return noPriceHtml(why);
    return priceHtml(mem.price[metric], why);
  }

  // multiCell renders the stacked per-provider values of a Best Price cell:
  // the winner is bold, losers struck through, absent providers "not offered".
  function multiCell(row, metric) {
    var lines = '';
    ['oc', 'cc', 'od'].forEach(function (prov) {
      var mem = row.members[prov];
      if (!mem && !row.shared) return;
      var cls;
      var val;
      if (!mem) {
        cls = 'dp-none';
        val = notOfferedHtml(PROV_NAME[prov]);
      } else {
        var priced = prov === 'od' && metric === 'u' ? true : !!mem.price;
        cls = !priced ? 'dp-none' : (row.winner === prov ? 'dp-win' : 'dp-lose');
        val = metricHtml(prov, mem, metric);
      }
      lines += '<span class="dp-row ' + cls + '"><span class="dp-tag ' + prov + '">' + PROV_TAG[prov] + '</span>' + val + '</span>';
    });
    return '<div class="dual-price">' + lines + '</div>';
  }

  // singleCell renders a single-provider value with an optional peak sub-line.
  function singleCell(valHtml, peak) {
    var peakLine = (peak > 0) ? '<span class="sp-peak">peak ' + escapeHtml(fmtPrice(peak)) + '</span>' : '';
    return '<div class="single-price"><span class="sp-val">' + valHtml + '</span>' + peakLine + '</div>';
  }

  // Models search text and legend state (phones). modelsQuery filters the
  // rows by name and id; it survives redraws.
  var modelsQuery = '';
  var modelsLegendOpen = false;

  // modelsFilter keeps the rows whose name or id contains the search text
  // (phones only: the search field is hidden on desktop).
  function modelsFilter(rows) {
    var q = isPhone() ? modelsQuery.trim().toLowerCase() : '';
    if (!q) return rows;
    return rows.filter(function (row) {
      var mem = row.members;
      var hay = [rowName(row), row.model, mem.oc && mem.oc.id, mem.cc && mem.cc.slug, mem.od && mem.od.id]
        .filter(Boolean).join(' ').toLowerCase();
      return hay.indexOf(q) >= 0;
    });
  }

  // modelsBodyHTML is the list under the header for the active pane: the
  // table (cards on phones), or the empty states.
  function modelsBodyHTML(d) {
    var all = buildModelRows(d);
    var rows = modelsFilter(all);
    var noMatch = '<div class="empty-state"><h3>No model matches “' + escapeHtml(modelsQuery.trim()) + '”</h3></div>';
    if (modelsPane === 'opendesign') {
      return openDesignPaneHtml(d, all, rows, noMatch);
    }
    if (!all.length) {
      return '<div class="empty-state"><div class="empty-icon">' + icon('tag', 28) + '</div>' +
        '<h3>No models in the catalog yet</h3>' +
        '<p>Refresh the catalog to load model pricing data.</p></div>';
    }
    if (!rows.length) return noMatch;
    var html = '<div class="price-table-wrap"><table class="price-table m-cards">' +
      '<thead><tr>' +
      '<th>Model</th>' +
      '<th class="num">Input $/1M</th>' +
      '<th class="num">Output $/1M</th>' +
      '<th class="num">Cache $/1M</th>' +
      '<th class="num">Monthly</th>' +
      '<th>Routing</th>' +
      '<th class="oc-col">Show in opencode</th>' +
      '<th class="m-toggle-cell"><span class="sr-only">Details</span></th>' +
      '</tr></thead><tbody>';
    rows.forEach(function (row) {
      html += modelRowHtml(row, d);
    });
    return html + '</tbody></table></div>';
  }

  // renderModelsView: the Models tab with the four-view toggle.
  function renderModelsView(d) {
    var rows = buildModelRows(d);
    var paneSub = {
      best: 'cheapest per model across OpenCode Go, Command Code and Open-Design',
      opencode: 'opencode.ai/zen/go pricing',
      commandcode: 'api.commandcode.ai GOAT pricing',
      opendesign: 'Open-Design models on your Go plan (credit multipliers)'
    };
    var paneNames = [['best', 'Best Price'], ['opencode', 'OpenCode Go'], ['commandcode', 'Command Code'], ['opendesign', 'Open-Design']];

    var html = '<div class="view-header">' +
      '<div><h2>Models &amp; pricing · ' + rows.length + ' models</h2>' +
      '<p class="view-sub">' + escapeHtml(paneSub[modelsPane] || '') + '</p></div>' +
      '<div class="view-actions">' +
      '<button class="btn btn-secondary" id="models-refresh"><span>' + icon('refresh', 15) + '</span> Refresh catalog</button>' +
      '</div></div>' +
      '<div class="pane-toggle models-seg" data-role="models-pane">' +
      '<button class="pane-btn' + (modelsPane === 'best' ? ' active' : '') + '" data-pane="best">Best Price</button>' +
      '<button class="pane-btn' + (modelsPane === 'opencode' ? ' active' : '') + '" data-pane="opencode">OpenCode Go</button>' +
      '<button class="pane-btn' + (modelsPane === 'commandcode' ? ' active' : '') + '" data-pane="commandcode">Command Code</button>' +
      '<button class="pane-btn' + (modelsPane === 'opendesign' ? ' active' : '') + '" data-pane="opendesign">Open-Design</button>' +
      '</div>' +
      '<label class="m-pane-label"><span class="sr-only">Price list</span>' +
      '<select class="field-select m-pane-select" id="models-pane-select">' + paneNames.map(function (p) {
        return '<option value="' + p[0] + '"' + (modelsPane === p[0] ? ' selected' : '') + '>' + escapeHtml(p[1]) + '</option>';
      }).join('') + '</select></label>' +
      '<label class="m-search"><span class="sr-only">Search models</span>' +
      '<input type="search" class="field-input" id="models-search" placeholder="Search models by name or id" ' +
      'autocomplete="off" value="' + escapeHtml(modelsQuery) + '"></label>' +
      '<button type="button" class="m-legend-toggle" id="models-legend-toggle" aria-expanded="' + (modelsLegendOpen ? 'true' : 'false') +
      '" aria-controls="models-legend">What do the prices mean?</button>' +
      '<p class="models-legend muted' + (modelsLegendOpen ? ' is-open' : '') + '" id="models-legend">' +
      '<span class="dp-tag oc">OC</span> OpenCode Go · ' +
      '<span class="dp-tag cc">CC</span> Command Code · <span class="dp-tag od">OD</span> Open-Design · ' +
      'prices are USD per 1M tokens · <span class="np">not offered</span> = that provider does not serve the model · ' +
      '<span class="np">no price</span> = served but not priced yet</p>' +
      '<div id="models-body">' + modelsBodyHTML(d) + '</div>';
    viewEl.innerHTML = html;
    wireModelsView(d);
  }

  // openDesignPaneHtml renders the Open-Design tab: the Coding Plan models
  // with their Go-plan membership, credit multiplier and GoProxy's list price.
  function openDesignPaneHtml(d, all, rows, noMatch) {
    if (!hasODAccount(d)) {
      return '<div class="empty-state"><div class="empty-icon">' + icon('tag', 28) + '</div>' +
        '<h3>No Open-Design account yet</h3>' +
        '<p>Add an Open-Design account in Accounts to see the models your Go plan includes here.</p></div>';
    }
    if (!all.length) {
      return '<div class="empty-state"><div class="empty-icon">' + icon('tag', 28) + '</div>' +
        '<h3>Open-Design catalog not loaded</h3>' +
        '<p>The model list is fetched from Open-Design hourly. Refresh the catalog to load it now.</p></div>';
    }
    if (!rows.length) return noMatch;
    var html = '<div class="price-table-wrap"><table class="price-table m-cards">' +
      '<thead><tr>' +
      '<th>Model</th>' +
      '<th class="num">Input $/1M</th>' +
      '<th class="num">Output $/1M</th>' +
      '<th class="num">Cache $/1M</th>' +
      '<th class="num" title="Share of the list price that counts against your plan">Plan share</th>' +
      '<th class="oc-col">Show in opencode</th>' +
      '<th class="m-toggle-cell"><span class="sr-only">Details</span></th>' +
      '</tr></thead><tbody>';
    rows.forEach(function (row) {
      var e = row.members.od.entry || {};
      var p = row.members.od.price;
      var odName = e.name || row.members.od.id;
      var plan = e.inGoPlan
        ? '<span class="tier-chip plan-badge">In your Go plan</span>'
        : '<span class="tier-chip chip-muted" title="Not in the Coding Plan list">not in Go plan</span>';
      var mult = '×' + (e.multiplier || 1);
      var why = 'GoProxy has no price for this model yet';
      var cell = function (k) { return p ? priceHtml(p[k], why) : noPriceHtml(why); };
      var key = 'md|od|' + row.key;
      html += '<tr class="od-row m-card' + cardOpenClass(key) + '">' +
        '<td class="m-title"><div class="pm-cell"><div><div class="pm-name">' + escapeHtml(odName) + '</div>' +
        '<div class="pm-id">' + escapeHtml(row.members.od.id) + '</div></div>' +
        '<div class="pm-chips">' + plan + rowFacts(row) + '</div></div></td>' +
        '<td class="num" data-label="Input $/1M" data-prio="1">' + cell('input') + '</td>' +
        '<td class="num" data-label="Output $/1M" data-prio="2">' + cell('output') + '</td>' +
        '<td class="num" data-label="Cache $/1M" data-prio="3">' + cell('cacheRead') + '</td>' +
        '<td class="num" data-label="Plan share" data-prio="more">' + escapeHtml(mult) + '</td>' +
        ocCellHtml(row) + cardToggleCell(key) +
        '</tr>';
    });
    html += '</tbody></table></div>';
    return html;
  }

  // modelRowHtml renders one table row for the active pane.
  function modelRowHtml(row, d) {
    var d2 = d || state.data;
    var mem = row.members;
    var isBest = modelsPane === 'best';
    var isCc = modelsPane === 'commandcode';
    // The detail dialog is OpenCode/Command Code only: the id it receives
    // follows the pane (a Command Code pane passes the slug).
    var clickable = modelsPane !== 'opendesign' && !!(mem.oc || mem.cc);
    var rowModel = isCc ? mem.cc.slug : (modelsPane === 'opencode' ? mem.oc.id : row.model);
    var hintModel = isCc ? mem.cc.slug : (mem.oc ? mem.oc.id : row.model);
    var hasPrice = isBest ? row.anyPrice : !!(isCc ? (mem.cc && mem.cc.price) : (mem.oc && mem.oc.price));
    var hint = configHintFor(hintModel, d2);

    var badge = '';
    if (isBest && row.shared && row.winner) {
      badge = '<span class="winner-' + row.winner + '">' + PROV_TAG[row.winner] + '</span>';
    }
    var tierCount = (mem.oc && d2.modelCatalog && d2.modelCatalog[mem.oc.id])
      ? (d2.modelCatalog[mem.oc.id].tiers || []).length : 0;
    var tiersChip = (tierCount > 1) ? '<span class="tier-chip">' + tierCount + ' tiers</span>' : '';

    var cardKey = 'md|' + modelsPane + '|' + row.key;
    var html = '<tr class="m-card' + cardOpenClass(cardKey) + '"' + (clickable ? ' data-model="' + escapeHtml(rowModel) + '" data-pane="' + modelsPane + '"' : '') + '>' +
      '<td class="m-title"><div class="pm-cell">' +
      '<div><div class="pm-name">' + escapeHtml(rowName(row)) + '</div>' +
      '<div class="pm-id">' + escapeHtml(row.model) + '</div></div>' +
      badge + tiersChip + rowFacts(row) + '</div></td>';

    var priceCols = { input: 'Input $/1M', output: 'Output $/1M', cacheRead: 'Cache $/1M' };
    ['input', 'output', 'cacheRead'].forEach(function (key, i) {
      var attr = ' data-label="' + priceCols[key] + '" data-prio="' + (i + 1) + '"';
      if (isBest) {
        html += '<td class="num"' + attr + '>' + multiCell(row, key) + '</td>';
      } else if (isCc) {
        var peak = key === 'input' ? (mem.cc.entry && mem.cc.entry.peakInput || 0)
          : key === 'output' ? (mem.cc.entry && mem.cc.entry.peakOutput || 0) : 0;
        var why = 'No public price for this model';
        var v = mem.cc.price ? priceHtml(mem.cc.price[key], why) : noPriceHtml(why);
        html += '<td class="num"' + attr + '>' + singleCell(v, peak) + '</td>';
      } else {
        var ov = mem.oc.price ? priceHtml(mem.oc.price[key], 'No public price for this model') : noPriceHtml('No public price for this model');
        html += '<td class="num"' + attr + '>' + ov + '</td>';
      }
    });

    if (isBest) {
      html += '<td class="num" data-label="Monthly" data-prio="more">' + multiCell(row, 'u') + '</td>';
    } else if (isCc) {
      var mv = (mem.cc.entry && mem.cc.entry.monthly) || 0;
      html += '<td class="num" data-label="Monthly" data-prio="more">' + (mv > 0 ? escapeHtml(fmtPrice(mv)) : noPriceHtml('No monthly allowance')) + '</td>';
    } else {
      var uv = (mem.oc.price && mem.oc.price.u) || 0;
      html += '<td class="num" data-label="Monthly" data-prio="more">' + (uv > 0 ? escapeHtml(fmtPrice(uv)) : noPriceHtml('No monthly allowance')) + '</td>';
    }

    var hintText = hasPrice ? hint : hint + ' · no public pricing';
    html += '<td class="hint-cell" data-label="Routing" data-prio="more">' + escapeHtml(hintText) + '</td>';
    html += ocCellHtml(row) + cardToggleCell(cardKey);
    html += '</tr>';
    return html;
  }

  // wireModelsView binds the pane toggle, the phone pane select and search,
  // the refresh button and the row clicks.
  function wireModelsView(d) {
    $$('.pane-toggle[data-role="models-pane"] .pane-btn').forEach(function (btn) {
      btn.addEventListener('click', function () {
        modelsPane = btn.getAttribute('data-pane');
        renderView();
      });
    });
    var paneSel = $('#models-pane-select');
    if (paneSel) paneSel.addEventListener('change', function () {
      modelsPane = paneSel.value;
      renderView();
    });
    var search = $('#models-search');
    if (search) search.addEventListener('input', function () {
      modelsQuery = search.value;
      var body = $('#models-body');
      if (body) body.innerHTML = modelsBodyHTML(d || state.data);
      wireModelRows();
    });
    var legendBtn = $('#models-legend-toggle');
    if (legendBtn) legendBtn.addEventListener('click', function () {
      modelsLegendOpen = !modelsLegendOpen;
      legendBtn.setAttribute('aria-expanded', modelsLegendOpen ? 'true' : 'false');
      var lg = $('#models-legend');
      if (lg) lg.classList.toggle('is-open', modelsLegendOpen);
    });

    var refresh = $('#models-refresh');
    if (refresh) refresh.addEventListener('click', function () {
      refresh.classList.add('is-loading');
      refresh.disabled = true;
      api.post('/api/actions/refresh-models').then(function (res) {
        var summary = catalogRefreshSummary(res);
        return state.refresh().then(function () { toast(summary, 'success'); });
      }).catch(function (err) {
        toast('Catalog refresh failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      }).finally(function () {
        refresh.classList.remove('is-loading');
        refresh.disabled = false;
      });
    });

    wireModelRows();
  }

  // wireModelRows binds the row clicks (detail dialog) and the Show-in-opencode
  // boxes of the list. Called again after the list is redrawn by a search.
  function wireModelRows() {
    $$('#view .price-table tbody tr[data-model]').forEach(function (row) {
      row.addEventListener('click', function () {
        openModelDetail(row.getAttribute('data-model'), row.getAttribute('data-pane'));
      });
    });

    // The Show-in-opencode cell never opens the model detail dialog.
    $$('#view .oc-col').forEach(function (cell) {
      cell.addEventListener('click', function (e) { e.stopPropagation(); });
    });
    $$('#view .oc-toggle').forEach(function (box) {
      box.addEventListener('change', function () {
        toggleOcModels(JSON.parse(box.getAttribute('data-ids') || '[]'), box.checked);
      });
    });
  }

  // ------------------------------------------------------------------
  // opencode: Show in opencode, approve view, sign-in toast
  // ------------------------------------------------------------------
  // ocRowIds: the ids opencode would see for a Models row: the OpenCode id, the
  // Command Code id (commandcode/<slug>) and the Open-Design id (open-design/<id>).
  function ocRowIds(row) {
    var m = row.members;
    var ids = [];
    if (m.oc) ids.push(m.oc.id);
    if (m.cc) ids.push('commandcode/' + m.cc.slug);
    if (m.od) ids.push('open-design/' + m.od.id);
    return ids;
  }

  // ocAllIds: every id opencode could be offered, in catalog order.
  function ocAllIds() {
    var d = state.data || {};
    var ids = [];
    (d.models || []).forEach(function (m) { if (String(m).indexOf('embed') < 0) ids.push(m); });
    (d.commandCatalog || []).forEach(function (e) { if (e && e.slug) ids.push('commandcode/' + e.slug); });
    (d.openDesignModels || []).forEach(function (e) { if (e && e.id) ids.push('open-design/' + e.id); });
    return ids;
  }

  // ocShown: whether opencode is offered this id. Until the owner first chooses
  // (modelsSet false) every model is offered.
  function ocShown(id) {
    var oc = state.opencode || {};
    if (!oc.modelsSet) return true;
    return (oc.models || []).indexOf(id) >= 0;
  }

  function ocCellHtml(row) {
    var ids = ocRowIds(row);
    var on = ids.length > 0 && ids.every(ocShown);
    return '<td class="num oc-col" data-label="Show in opencode" data-prio="more"><label class="oc-check"><input type="checkbox" class="oc-toggle"' +
      (on ? ' checked' : '') + ' data-ids="' + escapeHtml(JSON.stringify(ids)) +
      '" aria-label="Show in opencode"></label></td>';
  }

  // toggleOcModels saves the Show-in-opencode list. The first change writes the
  // full list of offered ids with modelsSet true.
  function toggleOcModels(ids, on) {
    var oc = state.opencode || {};
    var current = ocAllIds().filter(ocShown);
    var next;
    if (on) {
      next = current.concat(ids.filter(function (i) { return current.indexOf(i) < 0; }));
    } else {
      next = current.filter(function (i) { return ids.indexOf(i) < 0; });
    }
    api.put('/api/settings', {
      opencode: {
        publicURL: oc.publicURL || '',
        providerID: oc.providerID || '',
        workspaceName: oc.workspaceName || '',
        models: next,
        modelsSet: true
      }
    }).then(function () {
      return state.refresh();
    }).then(function () {
      toast('Saved', 'success');
    }).catch(function (err) {
      toast('Save failed: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      state.refreshQuiet();
    });
  }

  // wireOpencodeCard binds the Settings → opencode card: save, the by-hand
  // command (with Copy) and the pending sign-in count.
  function wireOpencodeCard(saveSettings) {
    var save = $('#set-oc-save');
    if (save) save.addEventListener('click', function () {
      var cur = state.opencode || {};
      saveSettings({
        opencode: {
          publicURL: $('#set-oc-url').value.trim(),
          providerID: $('#set-oc-provider').value.trim(),
          workspaceName: $('#set-oc-workspace').value.trim(),
          models: cur.models || [],
          modelsSet: !!cur.modelsSet,
          headerTimeoutSec: parseInt($('#set-oc-wait').value, 10)
        }
      });
    });

    var cmd = $('#set-oc-command');
    if (cmd) api.get('/api/opencode/connect', { quiet: true }).then(function (res) {
      if (!$('#set-oc-command')) return;
      cmd.textContent = (res && res.command) || 'Not available';
      var copy = $('#set-oc-copy');
      if (copy && res && res.command) copy.disabled = false;
    }).catch(function () {
      if ($('#set-oc-command')) $('#set-oc-command').textContent = 'Not available';
    });
    var copyBtn = $('#set-oc-copy');
    if (copyBtn) copyBtn.addEventListener('click', function () {
      copyText($('#set-oc-command').textContent).then(function () {
        toast('Copied', 'success');
      }).catch(function () {
        toast('Copy failed', 'error');
      });
    });

    var pendingLink = $('#set-oc-pending');
    if (pendingLink) api.get('/api/opencode/signins', { quiet: true }).then(function (res) {
      var n = ((res && res.pending) || []).length;
      if ($('#set-oc-pending')) $('#set-oc-pending').textContent = n ? 'Review sign-ins (' + n + ' waiting)' : 'Review sign-ins (none waiting)';
    }).catch(function () {});
  }

  // signinToast: a new opencode sign-in waits for approval (SSE event).
  function signinToast(ev) {
    var el = document.createElement('div');
    el.className = 'toast toast-info';
    var href = '#opencode-approve?code=' + encodeURIComponent(ev.userCode || '');
    el.innerHTML = icon('bolt', 16) + '<span>opencode on ' + escapeHtml(ev.ip || 'another PC') +
      ' wants to sign in</span> <a class="toast-link" href="' + escapeHtml(href) + '">Review</a>';
    toastStack.appendChild(el);
    setTimeout(function () {
      el.classList.add('toast-out');
      setTimeout(function () { el.remove(); }, 250);
    }, 12000);
    if (CURRENT_VIEW === 'opencode-approve') renderView(false);
  }

  // signinCodeFromHash reads ?code=XXXX-XXXX from #opencode-approve?code=...
  function signinCodeFromHash() {
    var q = location.hash.split('?')[1] || '';
    var m = /(?:^|&)code=([^&]*)/.exec(q);
    return m ? decodeURIComponent(m[1]).trim().toUpperCase() : '';
  }

  // Approval outcome kept across the re-renders that follow the approve call,
  // so the success message stays on screen after the sign-in leaves the list.
  var approvedNotice = null;

  // renderApproveView: the approve view (#opencode-approve?code=XXXX-XXXX).
  function renderApproveView() {
    var code = signinCodeFromHash();
    var titleEl = $('#topbar-title');
    if (titleEl) titleEl.textContent = 'Approve opencode sign-in';
    viewEl.innerHTML = '<div class="view-header"><div><h2>Approve opencode sign-in</h2>' +
      '<p class="view-sub">Another PC running opencode asks to use GoProxy. Approve only a PC you set up yourself.</p>' +
      '</div></div><div id="oc-approve-list"><div class="setting-sub">Loading\u2026</div></div>';
    api.get('/api/opencode/signins').then(function (res) {
      paintApprove(res || {}, code);
    }).catch(function () {
      var list = $('#oc-approve-list');
      if (list) list.innerHTML = '<div class="error-state"><p>Could not load the sign-ins. Check the connection and try again.</p></div>';
    });
  }

  function paintApprove(res, code) {
    var list = $('#oc-approve-list');
    if (!list) return;
    var pending = res.pending || [];
    var users = res.users || [];
    var html = '';
    if (approvedNotice && approvedNotice.code !== code) approvedNotice = null;
    if (approvedNotice && !pending.some(function (p) { return p.userCode === approvedNotice.code; })) {
      html += '<div class="setting-note oc-approved">' + escapeHtml(approvedNotice.text) + '</div>';
    }
    // The first approval turns on API-key auth for the proxy. Without a proxy
    // token the UI may not know yet, so the note shows whenever there are no
    // API users and no token is known to be set.
    var st = state.data && state.data.settings;
    var tokenSet = !!(st && st.proxyTokenSet);
    if (!users.length && !tokenSet) {
      html += '<div class="setting-note oc-first-user-note">Approving creates the first API user. From then on, every client must send a key; clients that send none will be refused.</div>';
    }
    if (!pending.length) {
      html += '<div class="empty-state"><div class="empty-icon">' + icon('users', 28) + '</div>' +
        '<h3>No sign-ins are waiting</h3>' +
        '<p>On the other PC, run the connect command from Settings &rarr; opencode. It then shows up here.</p></div>';
      // Right after approving this code it is no longer pending; the success
      // note above already says so, so don't also call it expired.
      if (code && !(approvedNotice && approvedNotice.code === code)) {
        html += '<p class="setting-note">The code ' + escapeHtml(code) + ' is not waiting. It may have expired (10 minutes) or been used already.</p>';
      }
      list.innerHTML = html;
      return;
    }
    pending.forEach(function (p) {
      var newName = 'opencode on ' + (p.ip || 'unknown address');
      var exists = users.filter(function (u) { return u.name === newName; })[0];
      var opts = users.map(function (u) {
        return '<option value="' + escapeHtml(u.id) + '"' + (exists && exists.id === u.id ? ' selected' : '') + '>' + escapeHtml(u.name) + '</option>';
      });
      opts.push('<option value="__new__"' + (exists ? '' : ' selected') + '>New user: ' + escapeHtml(newName) + '</option>');
      html += '<div class="settings-card oc-pending' + (p.userCode === code ? ' oc-pending-match' : '') +
        '" data-code="' + escapeHtml(p.userCode) + '" data-ip="' + escapeHtml(p.ip || '') + '">' +
        '<h3>Code <span class="oc-code">' + escapeHtml(p.userCode) + '</span></h3>' +
        '<div class="dl-row"><span class="dl-label">Address</span><span class="dl-value mono">' + escapeHtml(p.ip || 'unknown') + '</span></div>' +
        '<div class="dl-row"><span class="dl-label">Client</span><span class="dl-value">' + escapeHtml(p.userAgent || 'unknown') + '</span></div>' +
        '<div class="dl-row"><span class="dl-label">Waiting</span><span class="dl-value">' + escapeHtml(timeAgo(p.created) || 'just now') + '</span></div>' +
        '<div class="setting-row"><div class="setting-label">Use this for</div>' +
        '<div class="setting-control"><div class="select-wrap"><select class="field-select oc-user" aria-label="Use this for">' +
        opts.join('') + '</select></div></div></div>' +
        '<div class="oc-actions"><button class="btn btn-primary btn-sm oc-approve">' + icon('check', 13) + ' Approve</button>' +
        '<button class="btn btn-secondary btn-sm oc-deny">Deny</button></div>' +
        '<div class="setting-note oc-result" hidden></div></div>';
    });
    list.innerHTML = html;

    $$('.oc-pending', list).forEach(function (card) {
      var userCode = card.getAttribute('data-code');
      var ip = card.getAttribute('data-ip') || 'unknown address';
      var result = $('.oc-result', card);
      $('.oc-approve', card).addEventListener('click', function () {
        var pick = $('.oc-user', card).value;
        var body = { userCode: userCode };
        if (pick === '__new__') body.newUserName = 'opencode on ' + ip;
        else body.userID = pick;
        var text = 'Approved. opencode on that PC is now signed in to GoProxy.';
        api.post('/api/opencode/signins/approve', body).then(function () {
          approvedNotice = { code: userCode, text: text };
          toast(text, 'success');
          state.refreshQuiet();
          renderApproveView();
        }).catch(function (err) {
          result.textContent = (err && err.data && err.data.error) || 'Approve failed';
          result.hidden = false;
        });
      });
      $('.oc-deny', card).addEventListener('click', function () {
        api.post('/api/opencode/signins/deny', { userCode: userCode }).then(function () {
          toast('Sign-in denied', 'info');
          renderApproveView();
        }).catch(function (err) {
          result.textContent = (err && err.data && err.data.error) || 'Deny failed';
          result.hidden = false;
        });
      });
    });
  }

  // fmtCtx renders a token count as 1M / 1.5M / 200K (one decimal max).
  function fmtCtx(n) {
    n = Number(n) || 0;
    if (n <= 0) return '\u2014';
    if (n >= 1000000) {
      var m = Math.round((n / 1000000) * 10) / 10;
      return m + 'M';
    }
    if (n >= 1000) return Math.round(n / 1000) + 'K';
    return String(n);
  }

  // openModelDetail renders the model detail dialog: one tab per provider when
  // the model exists on both sides (their configuration differs), each tab a
  // complete property sheet — scoped id, protocol, input context, max output,
  // vision, pricing, routing and copyable configuration (WEB_UI_SPEC §6.6).
  function openModelDetail(model, pane) {
    var d = state.data || {};
    var proxyPort = (d.settings && d.settings.proxyPort) || 4880;
    var isCcPane = pane === 'commandcode';

    var entry = ccEntryFor(model);
    var ocCandidate = (d.modelCatalog && d.modelCatalog[model]) ? model : null;
    var ocId = null;
    var ccSlug = null;
    if (isCcPane) {
      ccSlug = entry ? entry.slug : null;
      ocId = openModelForCommand(model) || ocCandidate;
    } else {
      ocId = ocCandidate || openModelForCommand(model) || model;
      ccSlug = ccSlugForOpen(model) || (entry ? entry.slug : null);
    }
    var ocInfo = (ocId && d.modelCatalog) ? d.modelCatalog[ocId] : null;
    var hasCc = !!ccSlug;
    var hasOc = !!ocId && (!!ocInfo || !hasCc);
    if (!hasCc && !hasOc) { ocId = model; hasOc = true; }

    var displayName = (entry && entry.name) || (ocInfo && ocInfo.displayName) ||
      modelDisplayName(ocId || model) || model;

    var tokenSet = !!(d.settings && d.settings.proxyTokenSet);
    var openaiBase = 'http://127.0.0.1:' + proxyPort + '/v1';
    var authText = tokenSet ? 'Bearer <your proxy token>' : 'Bearer any-value (no proxy token set)';
    var copyBtn = function (text) {
      return '<button class="btn btn-ghost btn-sm dl-copy-btn" type="button" data-copy-text="' +
        escapeHtml(text) + '">' + icon('copy', 12) + ' Copy</button>';
    };
    var blockBtn = '<button class="btn btn-ghost btn-sm dl-copy-btn" type="button">' +
      icon('copy', 12) + ' Copy</button>';

    // paneHtml builds the complete property sheet for one provider.
    function paneHtml(kind) {
      var isCc = kind === 'cc';
      var scopedId = isCc ? ('commandcode/' + ccSlug) : ('opencode-go/' + ocId);
      var providerKey = isCc ? 'commandcode' : 'opencode-go';
      var proto = isCc ? 'chat' : modelProtocol(ocId);
      var endpointPath = proto === 'responses' ? 'responses' : proto === 'messages' ? 'messages' : 'chat/completions';
      var upstream = isCc
        ? 'https://api.commandcode.ai/alpha/generate'
        : (modelEndpoint(ocId, proto) || '\u2014');
      var ctx = isCc ? (entry && entry.contextWindow) : (ocInfo && ocInfo.contextWindow);
      var vision = isCc ? !!(entry && entry.vision) : !!(ocInfo && ocInfo.vision);
      var maxOut = isCc ? (entry && entry.maxOutput) : 0;
      var sdk = isCc ? null : modelSdkPackage(ocId);
      var routing = routingForModel(scopedId, d);
      var serving = servingAccountFor(scopedId, d);
      var price = isCc ? ccPriceFor(ccSlug) : openPriceFor(ocId);
      var tiers = isCc ? [] : ((ocInfo && ocInfo.tiers) || []);

      var p = '';
      // Properties: ids, protocol, limits and vision in one place.
      p += '<div class="dl-section"><div class="dl-section-label">Properties</div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Provider</span><span class="dl-value">' +
        (isCc ? 'Command Code' : 'OpenCode Go') + '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Model id</span>' +
        '<span class="dl-value mono">' + escapeHtml(scopedId) + ' ' + copyBtn(scopedId) + '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Protocol</span><span class="dl-value">' +
        escapeHtml(proto) + (sdk ? ' <span class="tier-chip chip-muted">' + escapeHtml(sdk) + '</span>' : '') +
        '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Input context</span><span class="dl-value">' +
        (ctx ? fmtCtx(ctx) + ' tokens' : '\u2014') + '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Max output</span><span class="dl-value">' +
        (maxOut ? fmtCtx(maxOut) + ' tokens (proxy default)' : 'client sets max_tokens') + '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Vision</span><span class="dl-value">' +
        (vision ? 'yes \u2014 accepts image input' : 'no') + '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Upstream</span>' +
        '<span class="dl-value mono dl-endpoint">' + escapeHtml(upstream) + '</span></div></div>';

      // Pricing.
      p += '<div class="dl-section"><div class="dl-section-label">Pricing</div>';
      if (tiers && tiers.length) {
        p += '<div class="detail-tier-table">';
        tiers.forEach(function (t) {
          var label = t.label || 'Default';
          var isPeak = label.toLowerCase() === 'peak';
          var peakNote = isPeak
            ? ' \u00b7 peak hours 01:00\u201304:00 &amp; 06:00\u201310:00 UTC' : '';
          p += '<div class="detail-tier">' +
            '<div class="dt-head"><span class="dt-label">' + escapeHtml(label) + '</span>' +
            '<span class="dt-price">in ' + fmtPrice(t.in) + ' / out ' + fmtPrice(t.out) + '</span></div>' +
            ((t.cacheRead > 0 || t.cacheWrite > 0)
              ? '<div class="dt-sub">cache read ' + fmtPrice(t.cacheRead) + ' \u00b7 cache write ' + fmtPrice(t.cacheWrite) + ' / 1M</div>' : '') +
            (peakNote ? '<div class="dt-sub">' + peakNote + '</div>' : '') +
            '</div>';
        });
        p += '</div>';
        var u = (tiers[0] && tiers[0].u) || 0;
        p += '<div class="dl-row dl-em-row dl-em-divider">' +
          '<span class="dl-label">Monthly usage allowance</span>' +
          '<span class="dl-value dl-em">' + fmtPrice(u) + '</span></div>';
      } else if (price) {
        p += '<div class="dl-row"><span class="dl-label">Input</span><span class="dl-value">' + fmtPrice(price.input) + '</span></div>' +
          '<div class="dl-row"><span class="dl-label">Output</span><span class="dl-value">' + fmtPrice(price.output) + '</span></div>' +
          '<div class="dl-row"><span class="dl-label">Cache read</span><span class="dl-value">' + fmtPrice(price.cacheRead) + '</span></div>' +
          '<div class="dl-row"><span class="dl-label">Cache write</span><span class="dl-value">' + fmtPrice(price.cacheWrite) + '</span></div>' +
          '<div class="dl-row dl-em-row dl-em-divider">' +
          '<span class="dl-label">Monthly usage allowance</span>' +
          '<span class="dl-value dl-em">' + fmtPrice(price.u) + '</span></div>';
      } else {
        p += '<div class="dl-note">No documented public pricing.</div>';
      }
      p += '</div>';

      // Configuration: copy-ready snippets for opencode and any
      // OpenAI-compatible agent, using the provider-scoped id.
      var providerBase = 'http://127.0.0.1:' + proxyPort + (isCc ? '/commandcode/v1' : '/opencode-go/v1');
      var opencodeCfg = '{\n  "provider": {\n    "' + providerKey + '": {\n      "options": {\n        "baseURL": "' + providerBase + '"\n      }\n    }\n  }\n}';
      var payload = proto === 'responses'
        ? '{"model":"' + scopedId + '","input":"hi","stream":true}'
        : proto === 'messages'
          ? '{"model":"' + scopedId + '","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}'
          : '{"model":"' + scopedId + '","messages":[{"role":"user","content":"hi"}],"stream":true}';
      var authHeader = proto === 'messages'
        ? '  -H "x-api-key: $GOPROXY_TOKEN" \\\n  -H "anthropic-version: 2023-06-01" \\'
        : '  -H "Authorization: Bearer $GOPROXY_TOKEN" \\';
      var curlCfg = '# Base URL: ' + openaiBase + '   (Authorization: ' + authText + ')\n' +
        'curl ' + openaiBase + '/' + endpointPath + ' \\\n' +
        '  -H "Content-Type: application/json" \\\n' +
        authHeader + '\n' +
        "  -d '" + payload + "'";
      p += '<div class="dl-section"><div class="dl-section-label">Configuration</div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Base URL</span>' +
        '<span class="dl-value mono">' + escapeHtml(openaiBase) + ' ' + copyBtn(openaiBase) + '</span></div>' +
        '<div class="dl-row row-flat"><span class="dl-label">API key</span><span class="dl-value">' +
        escapeHtml(tokenSet ? 'Your proxy token (set in Settings)' : 'Any value \u2014 no proxy token is set') + '</span></div>' +
        '<div class="dl-section-label dl-label-gap">opencode</div>' +
        '<div class="code-block-wrap">' + blockBtn + '<pre class="code-block">' + escapeHtml(opencodeCfg) + '</pre></div>' +
        '<div class="dl-note">Pick <code class="inline-code">' + escapeHtml(scopedId) + '</code> in opencode.</div>' +
        '<div class="dl-section-label dl-label-gap">Any OpenAI-compatible agent</div>' +
        '<div class="code-block-wrap">' + blockBtn + '<pre class="code-block">' + escapeHtml(curlCfg) + '</pre></div></div>';

      // Routing (per scoped id, so each provider tab is precise).
      p += '<div class="dl-section"><div class="dl-section-label">Routing</div>' +
        '<div class="dl-row row-flat"><span class="dl-label">Route</span>' +
        '<span class="dl-value">' + escapeHtml(routing.label) + '</span></div>' +
        (serving ? '<div class="dl-row row-flat"><span class="dl-label">Currently served by</span>' +
          '<span class="dl-value">' + escapeHtml(serving) + '</span></div>' : '') + '</div>';
      return p;
    }

    var showTabs = hasOc && hasCc;
    var holder = document.createElement('div');
    holder.className = 'detail-dlg';
    var html = '<div class="dl-title-row">' +
      '<span class="dl-model-name">' + escapeHtml(displayName) + '</span>' +
      '<span class="dl-model-id">' + escapeHtml(showTabs ? model + ' \u00b7 both providers'
        : (hasCc ? ('commandcode/' + ccSlug) : ('opencode-go/' + ocId))) + '</span></div>';
    if (showTabs) {
      var active = isCcPane ? 'cc' : 'oc';
      html += '<div class="dl-tabs" role="tablist">' +
        '<button class="dl-tab' + (active === 'oc' ? ' active' : '') + '" type="button" data-tab="oc">OpenCode Go</button>' +
        '<button class="dl-tab' + (active === 'cc' ? ' active' : '') + '" type="button" data-tab="cc">Command Code</button>' +
        '</div>' +
        '<div class="dl-pane" data-pane="oc"' + (active === 'oc' ? '' : ' hidden') + '>' + paneHtml('oc') + '</div>' +
        '<div class="dl-pane" data-pane="cc"' + (active === 'cc' ? '' : ' hidden') + '>' + paneHtml('cc') + '</div>';
    } else {
      html += paneHtml(hasCc ? 'cc' : 'oc');
    }

    holder.innerHTML = html;
    // Tab switching between the two provider property sheets.
    $$('.dl-tab', holder).forEach(function (tab) {
      tab.addEventListener('click', function () {
        var target = tab.getAttribute('data-tab');
        $$('.dl-tab', holder).forEach(function (t) { t.classList.toggle('active', t === tab); });
        $$('.dl-pane', holder).forEach(function (pn) {
          pn.hidden = pn.getAttribute('data-pane') !== target;
        });
      });
    });
    // Wire copy buttons: data-copy-text for value rows, or the sibling <pre>
    // for code blocks.
    $$('.dl-copy-btn', holder).forEach(function (btn) {
      btn.addEventListener('click', function () {
        var text = btn.getAttribute('data-copy-text');
        if (text === null) {
          var pre = btn.parentElement ? btn.parentElement.querySelector('pre.code-block') : null;
          text = pre ? pre.textContent : '';
        }
        copyText(text).then(function () {
          toast('Copied to clipboard', 'success');
        }).catch(function () {
          toast('Copy failed', 'error');
        });
      });
    });
    openModal(displayName, holder, { width: '620px' });
  }

  // ------------------------------------------------------------------
  // Statistics: summary cards, activity chart, sessions / models / users.
  // Data: GET /api/stats (aggregates) + GET /api/stats/series (chart), both
  // for the selected window and user. Refreshed every 5 s while visible;
  // sections are patched only when their HTML changes (no flicker).
  // ------------------------------------------------------------------

  var statsState = {
    hours: 24,
    userId: '',
    metric: 'tokens',
    // Last active, newest first, until the user picks another sort.
    sort: { key: 'lastSeen', dir: -1 },
    data: null,
    series: null,
    error: '',
    timer: null,
    providers: null,
    // Last-seen display name per user id, so the selected user stays in the
    // <select> (and keeps its name) even when a window has no traffic for them.
    userNames: {},
    // The Sessions card has its own period (minutes; 0 = all history).
    sessMinutes: 30,
    sessions: null,
    inflight: null,
    inflightKey: ""
  };

  // Phone layout (M2): tables with class m-cards become one card per row.
  // isPhone matches the CSS breakpoint in mobile.css. cardOpenState keeps
  // which cards are open (by key), so a live redraw does not close them.
  var phoneMQ = window.matchMedia ? window.matchMedia('(max-width: 720px), (max-height: 500px) and (pointer: coarse)') : null;
  var cardOpenState = {};
  function isPhone() { return !!(phoneMQ && phoneMQ.matches); }

  // ---- Phone disclosure (M3) ----
  // On phones the cards of Settings and the Remote PC page open and close on a
  // tap (discloseSections). On desktop nothing changes: no button, no hidden
  // part. phoneOpen keeps each section's state by scope and key, so a redraw
  // or a live update keeps what is open.
  var phoneOpen = {};
  var PHONE_OPEN_AT_FIRST = { 'pc:overview': true, 'pc:opencode': true };

  function slugOf(text) {
    return String(text).toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
  }

  // discloseSections turns each card (.settings-card, .machine-section) under
  // root into a section: its header keeps the title and any actions; the rest
  // moves into .sec-body, hidden while closed. values maps a key to the short
  // text shown on the closed row. Does nothing on desktop; idempotent.
  function discloseSections(root, scope, values) {
    if (!isPhone() || !root) return;
    var secs = [].slice.call(root.querySelectorAll('.machine-section, .settings-card'));
    if (root.matches && root.matches('.machine-section, .settings-card')) secs.unshift(root);
    secs.forEach(function (sec) {
      if (sec.querySelector(':scope > .sec-body') || sec.querySelector(':scope > .kill-switch')) return;
      if (sec.closest('#mach-job-holder')) return; // what runs now is always open
      var header = sec.querySelector(':scope > .card-header') || sec.querySelector(':scope > h3');
      var h3 = header && (header.tagName === 'H3' ? header : header.querySelector('h3'));
      if (!h3) return;
      var key = scope + ':' + slugOf(h3.textContent);
      var open = phoneOpen[key] !== undefined ? !!phoneOpen[key] : !!PHONE_OPEN_AT_FIRST[key];
      var bodyId = 'sec-' + key.replace(/[^a-zA-Z0-9]+/g, '-');
      var body = document.createElement('div');
      body.className = 'sec-body';
      body.id = bodyId;
      [].slice.call(sec.childNodes).forEach(function (n) { if (n !== header) body.appendChild(n); });
      sec.appendChild(body);
      sec.setAttribute('data-sec', key);
      var btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'disc-btn';
      btn.setAttribute('data-disc', key);
      btn.setAttribute('aria-controls', bodyId);
      btn.setAttribute('aria-expanded', open ? 'true' : 'false');
      while (h3.firstChild) btn.appendChild(h3.firstChild);
      var val = document.createElement('span');
      val.className = 'disc-val';
      val.textContent = (values && values[key]) || '';
      btn.appendChild(val);
      var chev = document.createElement('span');
      chev.className = 'disc-chev';
      chev.setAttribute('aria-hidden', 'true');
      chev.innerHTML = icon('chevron-down', 16);
      btn.appendChild(chev);
      h3.classList.add('disc-h');
      h3.appendChild(btn);
      if (!open) body.hidden = true;
    });
  }

  // setDiscValue sets the short text of a closed Settings row (for example
  // "2 keys" once the MCP keys have loaded).
  function setDiscValue(key, text) {
    var v = viewEl.querySelector('.disc-btn[data-disc="' + key + '"] .disc-val');
    if (v) v.textContent = text;
  }

  // A tap on a section header opens or closes it (phones only).
  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('.disc-btn');
    if (!btn || !isPhone()) return;
    var key = btn.getAttribute('data-disc');
    var open = btn.getAttribute('aria-expanded') !== 'true';
    phoneOpen[key] = open;
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    var body = document.getElementById(btn.getAttribute('aria-controls'));
    if (body) body.hidden = !open;
  });

  // Crossing the breakpoint (rotating a tablet) redraws the pages that differ.
  if (phoneMQ) {
    var onPhoneChange = function () {
      if (CURRENT_VIEW === 'settings' || CURRENT_VIEW === 'machines') renderView(false);
    };
    if (phoneMQ.addEventListener) phoneMQ.addEventListener('change', onPhoneChange);
    else if (phoneMQ.addListener) phoneMQ.addListener(onPhoneChange);
  }

  // cardToggleCell is the Details button of a card (shown on phones only).
  function cardToggleCell(key) {
    var open = !!cardOpenState[key];
    return '<td class="m-toggle-cell"><button type="button" class="m-toggle" data-m-toggle="' + escapeHtml(key) +
      '" aria-expanded="' + (open ? 'true' : 'false') + '" aria-label="' + (open ? 'Hide details' : 'Show details') + '">' +
      icon('chevron-down', 18) + '</button></td>';
  }

  // cardOpenClass is the class of a card row that is open.
  function cardOpenClass(key) { return cardOpenState[key] ? ' is-open' : ''; }

  // cardTapToggle opens or closes a phone card when it is tapped outside its
  // title and controls (the title keeps the row's own action). Returns true
  // when it handled the tap.
  function cardTapToggle(e) {
    if (!isPhone() || !e.target.closest) return false;
    var tr = e.target.closest('tr.m-card');
    if (!tr) return false;
    var btn = e.target.closest('.m-toggle');
    if (!btn && e.target.closest('.m-title,button,a,input,select,textarea,label,.oc-col')) return false;
    var tb = btn || tr.querySelector('.m-toggle');
    if (!tb) return false;
    var key = tb.getAttribute('data-m-toggle');
    var open = !cardOpenState[key];
    cardOpenState[key] = open;
    tr.classList.toggle('is-open', open);
    tb.setAttribute('aria-expanded', open ? 'true' : 'false');
    tb.setAttribute('aria-label', open ? 'Hide details' : 'Show details');
    return true;
  }

  // SESSION_PERIODS are the Sessions card's windows.
  var SESSION_PERIODS = [
    { v: 30, label: '30m' }, { v: 60, label: '1h' }, { v: 120, label: '2h' }, { v: 360, label: '6h' },
    { v: 1440, label: '24h' }, { v: 10080, label: '7d' }, { v: 0, label: 'All' }
  ];

  // STATS_METRICS are the activity chart's views. Layers stack bottom-up;
  // token layers are disjoint (new input + cached input + output).
  var STATS_METRICS = {
    tokens: {
      label: 'Tokens',
      layers: [
        { key: 'cached', label: 'Cached input', cls: 'bar-cached', sw: 'sw-cached' },
        { key: 'freshInput', label: 'New input', cls: 'bar-fresh', sw: 'sw-fresh' },
        { key: 'output', label: 'Output', cls: 'bar-out', sw: 'sw-out' }
      ],
      format: function (v) { return FMT.compact(Math.round(v)); }
    },
    output: {
      label: 'Output',
      layers: [{ key: 'output', label: 'Output tokens', cls: 'bar-out', sw: 'sw-out' }],
      format: function (v) { return FMT.compact(Math.round(v)); }
    },
    requests: {
      label: 'Requests',
      layers: [
        { key: 'ok', label: 'Succeeded', cls: 'bar-ok', sw: 'sw-ok' },
        { key: 'errors', label: 'Failed', cls: 'bar-err', sw: 'sw-err' }
      ],
      integer: true,
      format: function (v) { return String(Math.round(v)); }
    },
    speed: {
      label: 'Speed',
      layers: [{ key: 'tps', label: 'Speed', cls: 'bar-speed', sw: 'sw-speed' }],
      format: FMT.speed
    }
  };

  function stopStatsRefresh() {
    if (statsState.timer) {
      clearInterval(statsState.timer);
      statsState.timer = null;
    }
  }

  function statsQuery() {
    var q = { hours: statsState.hours };
    if (statsState.userId) q.userId = statsState.userId;
    return q;
  }

  function sessionsQuery() {
    var q = statsState.sessMinutes > 0 ? { minutes: statsState.sessMinutes } : { hours: 0 };
    if (statsState.userId) q.userId = statsState.userId;
    return q;
  }

  function providersQuery() {
    return statsState.userId ? { userId: statsState.userId } : {};
  }

  function statsFetchKey() {
    return JSON.stringify([statsQuery(), sessionsQuery(), providersQuery()]);
  }

  // fetchStats loads the aggregates and the chart series for the current
  // window/user. A fetch for the same query is shared; a reply for a query
  // that is no longer selected is dropped (it never overwrites newer data).
  function fetchStats() {
    var q = statsQuery(), key = statsFetchKey();
    if (statsState.inflight && statsState.inflightKey === key) return statsState.inflight;
    var current = function () { return key === statsFetchKey(); };
    var p = Promise.all([
      api.get('/api/stats', { query: q }),
      api.get('/api/stats/series', { query: q }),
      api.get('/api/stats/providers', { query: providersQuery() }).catch(function () { return null; }),
      api.get('/api/stats', { query: sessionsQuery() })
    ]).then(function (r) {
      if (!current()) return statsState.data;
      statsState.data = (r[0] && r[0].stats) || null;
      noteErrorsCleared(r[0]);
      ((statsState.data && statsState.data.users) || []).forEach(function (u) {
        statsState.userNames[u.userId] = u.userName || u.userId;
      });
      statsState.series = (r[1] && r[1].series) || null;
      if (r[2]) statsState.providers = r[2];
      statsState.sessions = (r[3] && r[3].stats) || null;
      statsState.error = '';
      return statsState.data;
    }, function (e) {
      if (current()) statsState.error = (e && e.message) || 'request failed';
      throw e;
    });
    statsState.inflight = p;
    statsState.inflightKey = key;
    var clear = function () { if (statsState.inflight === p) statsState.inflight = null; };
    p.then(clear, clear);
    return p;
  }

  // refreshStats fetches and repaints. On failure without data it shows the
  // error state once; the 5 s timer retries (no tight retry loop).
  function refreshStats() {
    return fetchStats().then(function () {
      if (CURRENT_VIEW !== 'statistics') return;
      if (!patchStatistics(false)) renderStatisticsView(null, true);
    }).catch(function () {
      if (CURRENT_VIEW === 'statistics' && !statsState.data) renderStatisticsView(null, true);
    });
  }

  function startStatsRefresh() {
    stopStatsRefresh();
    statsState.timer = setInterval(function () {
      if (document.hidden || CURRENT_VIEW !== 'statistics') return;
      refreshStats();
    }, 5000);
  }

  function fmtSpeed(tps, samples) {
    return FMT.speed(samples > 0 ? tps : 0);
  }

  function fmtWait(ms, samples) {
    return ms > 0 ? FMT.latency(ms) : (samples === 0 ? '—' : FMT.latency(ms));
  }

  function fmtDay(iso) {
    var d = new Date(iso);
    return isNaN(d.getTime()) ? '' : d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' });
  }

  // lastActive: "5 min ago" within a day, else a short date and time.
  function lastActive(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return '';
    if (Date.now() - d.getTime() < 24 * 3600 * 1000) return timeAgo(iso);
    return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) + ', ' +
      d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
  }

  function cachePct(cached, input) {
    return input > 0 ? Math.round(cached / input * 100) + '%' : '—';
  }

  // tokenBarSVG is a small stacked bar (cached / new input / output) sized by
  // SVG attributes (CSP: no inline style).
  function tokenBarSVG(cached, fresh, out, width, cacheWrite) {
    var w = width || 80, total = cached + fresh + out + (cacheWrite || 0);
    var html = '<svg class="mini-bar" width="' + w + '" height="8" viewBox="0 0 ' + w + ' 8" aria-hidden="true">' +
      '<rect x="0" y="0" width="' + w + '" height="8" rx="2" class="mini-bar-bg"/>';
    if (total > 0) {
      var x = 0;
      [[cached, 'bar-cached'], [cacheWrite || 0, 'bar-cachewrite'], [fresh, 'bar-fresh'], [out, 'bar-out']].forEach(function (p) {
        var bw = p[0] / total * w;
        if (bw <= 0) return;
        html += '<rect x="' + x.toFixed(2) + '" y="0" width="' + Math.max(bw, 1).toFixed(2) + '" height="8" class="' + p[1] + '"/>';
        x += bw;
      });
    }
    return html + '</svg>';
  }

  function tokenTitle(o) {
    return 'New input ' + FMT.compact(o.freshInput || 0) + ' · Cached input ' + FMT.compact(o.cacheReadTokens || 0) +
      ' · Output ' + FMT.compact(o.tokensOut || 0);
  }

  function statsSubtitle(s) {
    var parts = ['Updates live'];
    if (statsState.hours === 0 && s && s.oldestRecord) parts.push('all kept history, since ' + fmtDay(s.oldestRecord));
    return parts.join(' · ');
  }

  function statsSegmented() {
    var opts = [{ v: 1, label: '1h' }, { v: 24, label: '24h' }, { v: 168, label: '7d' }, { v: 0, label: 'All' }];
    return '<div class="segmented" role="group" aria-label="Time window">' + opts.map(function (o) {
      return '<button class="seg-btn' + (o.v === statsState.hours ? ' active' : '') + '" data-stats-hours="' + o.v + '">' +
        escapeHtml(o.label) + '</button>';
    }).join('') + '</div>';
  }

  function statsUserSelectHTML(s) {
    var users = (s && s.users) || [];
    if (users.length < 2 && !statsState.userId) return '';
    var list = users.map(function (u) { return { id: u.userId, name: u.userName || u.userId }; });
    if (statsState.userId && !list.some(function (u) { return u.id === statsState.userId; })) {
      list.push({ id: statsState.userId, name: statsState.userNames[statsState.userId] || statsState.userId });
    }
    return '<select class="field-select stats-user" id="stats-user" aria-label="User">' +
      '<option value="">All users</option>' + list.map(function (u) {
        return '<option value="' + escapeHtml(u.id) + '"' + (u.id === statsState.userId ? ' selected' : '') + '>' +
          escapeHtml(u.name) + '</option>';
      }).join('') + '</select>';
  }

  // renderStatisticsView draws the page from cached data; unless noFetch it
  // also fetches fresh numbers at once (returning to the page never shows
  // old data for long).
  function renderStatisticsView(_d, noFetch) {
    var s = statsState.data;
    var html = '<div class="view-header stats-header">' +
      '<div class="stats-title"><h2>Statistics</h2><p class="view-sub" id="stats-sub">' + escapeHtml(statsSubtitle(s)) + '</p></div>' +
      '<div class="view-actions stats-actions"><span id="stats-user-wrap">' + statsUserSelectHTML(s) + '</span>' +
      '<span id="stats-window">' + statsSegmented() + '</span></div></div>';
    if (!s) {
      html += statsState.error
        ? '<div class="empty-state"><h3>Could not load statistics</h3><p class="muted">' + escapeHtml(statsState.error) + '</p></div>'
        : '<div class="empty-state"><div class="empty-icon">' + icon('chart', 28) + '</div><h3>Loading statistics…</h3></div>';
      viewEl.innerHTML = html;
      startStatsRefresh();
      if (!noFetch) refreshStats();
      return;
    }
    html += '<div id="stats-kpi"></div><div id="stats-providers"></div>' +
      '<div class="card stats-card"><div class="card-header"><h3>' + icon('chart', 16) + ' Activity</h3>' +
      '<span id="stats-metric"></span></div>' +
      '<div id="stats-chart" class="stats-chart"></div><div id="stats-legend" class="chart-legend"></div></div>' +
      '<div id="stats-sessions"></div><div id="stats-models"></div><div id="stats-users"></div>';
    viewEl.innerHTML = html;
    patchStatistics(true);
    startStatsRefresh();
    if (!noFetch) refreshStats();
  }

  // setSection replaces a section when its HTML changed. A live redraw does
  // not take a select or text field away while it is in use, and it keeps the
  // focus on a card's Details button.
  function setSection(el, html, force) {
    if (!el) return;
    if (force || el._fp !== html) {
      var a = document.activeElement;
      var inside = !!(a && el.contains(a));
      if (!force && inside && /^(SELECT|INPUT|TEXTAREA)$/.test(a.tagName)) return;
      var keep = inside && a.getAttribute ? a.getAttribute('data-m-toggle') : null;
      el._fp = html;
      el.innerHTML = html;
      if (keep) {
        var nodes = el.querySelectorAll('[data-m-toggle]');
        for (var i = 0; i < nodes.length; i++) {
          if (nodes[i].getAttribute('data-m-toggle') === keep) { nodes[i].focus({ preventScroll: true }); break; }
        }
      }
    }
  }

  // patchStatistics updates every section in place from the cached data.
  function patchStatistics(force) {
    var s = statsState.data;
    if (!s || CURRENT_VIEW !== 'statistics') return false;
    var kpi = $('#stats-kpi', viewEl);
    if (!kpi) return false;
    var sub = $('#stats-sub', viewEl);
    if (sub) sub.textContent = statsSubtitle(s);
    setSection($('#stats-user-wrap', viewEl), statsUserSelectHTML(s), force);
    setSection($('#stats-window', viewEl), statsSegmented(), force);
    setSection(kpi, statsKpiHTML(s), force);
    setSection($('#stats-providers', viewEl), statsProvidersHTML(statsState.providers), force);
    setSection($('#stats-metric', viewEl), statsMetricSwitch(), force);
    setSection($('#stats-sessions', viewEl), statsSessionsHTML(statsState.sessions), force);
    setSection($('#stats-models', viewEl), statsModelsHTML(s), force);
    setSection($('#stats-users', viewEl), statsUsersHTML(s), force);
    drawStatsChart(force);
    return true;
  }

  function kpiCard(o) {
    return '<div class="kpi-card ' + o.tint + (o.click ? ' kpi-click' : '') + '"' +
      (o.click ? ' data-stats-kpi="' + o.click + '" role="button" tabindex="0"' : '') +
      (o.title ? ' title="' + escapeHtml(o.title) + '"' : '') + '>' +
      '<div class="kpi-icon">' + icon(o.icon, 18) + '</div>' +
      '<div class="kpi-val">' + escapeHtml(o.value) + '</div>' +
      '<div class="kpi-label">' + escapeHtml(o.label) + '</div>' +
      '<div class="kpi-sub">' + o.sub + '</div></div>';
  }

  function statsKpiHTML(s) {
    var measured = s.measuredSince ? 'measured since ' + fmtDay(s.measuredSince) : 'not measured yet (new requests only)';
    var since = clearedSince(statsState.hours), nFailed = s.errorRequests || 0;
    var failedSub = nFailed > 0
      ? (since ? since.slice(1) + ' \u00b7 ' : '') + 'click to see and clear'
      : (since ? 'none' + since + ' \u00b7 click to see cleared' : 'none in this period');
    // Same formula as the Sessions/Models/Users tables: cache reads ÷ all input.
    var hit = cachePct(s.cacheReadTokens || 0, s.totalTokensIn || 0);
    return '<div class="kpi-grid">' + [
      kpiCard({ tint: 'kpi-blue', icon: 'bolt', label: 'Requests', value: String(s.totalRequests || 0),
        sub: 'click for the request log', click: 'requests', title: 'Click for the request log' }),
      kpiCard({ tint: nFailed > 0 ? 'kpi-red' : 'kpi-teal', icon: 'alert', label: 'Failed', value: String(nFailed),
        sub: escapeHtml(failedSub), click: 'errors', title: 'Failed requests (status not 2xx/3xx). Click to see them and clear the count.' }),
      kpiCard({ tint: 'kpi-teal', icon: 'chart', label: 'Tokens', value: FMT.compact(s.totalTokens || 0),
        sub: '<span class="kpi-split">' + tokenBarSVG(s.cacheReadTokens || 0, s.freshInputTokens || 0, s.totalTokensOut || 0, 120) +
          '<span>' + escapeHtml('New ' + FMT.compact(s.freshInputTokens || 0) + ' \u00b7 Cached ' + FMT.compact(s.cacheReadTokens || 0) +
          ' \u00b7 Out ' + FMT.compact(s.totalTokensOut || 0)) + '</span></span>',
        title: tokenTitle({ freshInput: s.freshInputTokens, cacheReadTokens: s.cacheReadTokens, tokensOut: s.totalTokensOut }) }),
      kpiCard({ tint: 'kpi-teal', icon: 'tag', label: 'Cache hit', value: hit,
        sub: escapeHtml(FMT.compact(s.cacheReadTokens || 0) + ' of ' + FMT.compact(s.totalTokensIn || 0) + ' input'),
        title: 'Share of input tokens read from the provider\'s prompt cache' }),
      kpiCard({ tint: 'kpi-blue', icon: 'bolt', label: 'Speed', value: fmtSpeed(s.speedTps, s.speedSamples),
        sub: escapeHtml(s.speedSamples > 0 ? 'while writing · ' + s.speedSamples + ' replies' : measured),
        title: 'Output tokens per second after the first token (streamed replies, ' + measured + ')' }),
      kpiCard({ tint: 'kpi-amber', icon: 'clock', label: 'First token', value: fmtWait(s.firstTokenMs || 0, s.speedSamples),
        sub: 'typical wait before the reply starts',
        title: 'Median time until the first token, pause hours excluded (' + measured + ')' }),
      kpiCard({ tint: 'kpi-amber', icon: 'tag', label: 'Est. cost', value: FMT.money(s.estimatedCost || 0),
        sub: 'estimate from model prices',
        title: 'Estimated from the per-model price table; not your provider bill' })
    ].join('') + '</div>';
  }

  // ---- Provider limits: GoProxy's own count of each account's requests in
  // the provider's limit windows (5-hour, 7-day, ...), next to what the
  // provider last reported. For checking the provider's numbers by hand.
  function plWhen(iso) {
    var d = new Date(iso);
    if (isNaN(d.getTime())) return '';
    var hm = d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
    return d.toDateString() === new Date().toDateString() ? hm
      : d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) + ', ' + hm;
  }

  function plDuration(sec) {
    if (sec % 86400 === 0) return (sec / 86400) + (sec === 86400 ? ' day' : ' days');
    if (sec % 3600 === 0) return (sec / 3600) + (sec === 3600 ? ' hour' : ' hours');
    return Math.round(sec / 60) + ' min';
  }

  function plMoney(v) {
    v = Number(v) || 0;
    if (v === 0) return '$0.00';
    if (v < 0.01) return '$' + v.toFixed(4);
    return '$' + (v >= 100 ? v.toFixed(0) : v.toFixed(2));
  }

  function plCredits(v) { return Math.round(Number(v) || 0).toLocaleString(); }

  function plPeriodHTML(w) {
    if (w.sliding) return escapeHtml('last ' + plDuration(w.seconds)) +
      (w.resetsAt ? '<div class="st-sub">provider resets ' + escapeHtml(plWhen(w.resetsAt)) + '</div>' : '');
    return escapeHtml('since ' + plWhen(w.start)) + '<div class="st-sub">resets ' + escapeHtml(plWhen(w.resetsAt)) + '</div>';
  }

  function plProvider(p) {
    if (!p) return '<span class="muted">—</span>';
    var txt = p.unit === 'credits'
      ? plCredits(p.used) + ' of ' + plCredits(p.limit) + ' credits (' + Math.round(p.percent || 0) + '%)'
      : plMoney(p.used) + ' of ' + plMoney(p.limit) + ' (' + Math.round(p.percent || 0) + '%)';
    return escapeHtml(txt) + plBarHTML(p.percent) + (p.readAt ? '<div class="st-sub">read ' + escapeHtml(timeAgo(p.readAt)) + '</div>' : '');
  }

  // plBarHTML is the used-share bar of a provider window (phones only, see
  // mobile.css). The width is an SVG attribute, so CSP is not involved.
  function plBarHTML(pct) {
    var v = Math.max(0, Math.min(100, Number(pct) || 0));
    return '<svg class="pl-bar' + (v >= 90 ? ' is-high' : '') + '" viewBox="0 0 100 8" preserveAspectRatio="none" aria-hidden="true">' +
      '<rect class="pl-bar-bg" x="0" y="0" width="100" height="8"/><rect class="pl-bar-fill" x="0" y="0" width="' + v.toFixed(1) + '" height="8"/></svg>';
  }

  // plCreditsCompare: GoProxy's charge in the provider's credits and how far
  // it is from what the provider reports for the same window.
  function plCreditsCompare(w) {
    if (!w.goproxyCredits && !(w.provider && w.provider.unit === 'credits')) return '';
    var html = '';
    var used = w.provider && w.provider.unit === 'credits' ? Number(w.provider.used) || 0 : 0;
    if (used > 0) {
      var diff = ((Number(w.goproxyCredits) || 0) - used) / used * 100; // the field is left out when it is 0
      html += '<div class="st-sub' + (Math.abs(diff) > 5 ? ' st-bad' : '') + '" title="GoProxy vs what the provider reports for this window">' +
        (diff >= 0 ? '+' : '') + diff.toFixed(1) + '% vs provider</div>';
    }
    return html;
  }

  // plUsageHTML is GoProxy's usage in one window: Open-Design in credits
  // (with the gap to the provider), other providers in USD with the share of
  // the provider's limit.
  function plUsageHTML(isOD, w, g) {
    if (isOD) {
      return '<strong>\u2248 ' + escapeHtml(plCredits(w.goproxyCredits)) + ' credits</strong>' + plCreditsCompare(w);
    }
    var lim = w.provider && w.provider.unit === 'usd' ? Number(w.provider.limit) || 0 : 0;
    return '<strong>\u2248 ' + escapeHtml(plMoney(g.charged)) + '</strong>' +
      (lim > 0 ? ' \u00b7 ' + Math.round((g.charged || 0) / lim * 100) + '% of ' + escapeHtml(plMoney(lim)) : '');
  }

  function plTokCell(k, v) {
    return '<span><i class="pl-tok-k">' + escapeHtml(k) + '</i>' + escapeHtml(FMT.compact(v || 0)) + '</span>';
  }

  function statsProvidersHTML(pd) {
    var accts = ((pd && pd.accounts) || []).filter(function (a) { return a.windows && a.windows.length; });
    var html = '<div class="card stats-card"><div class="card-header"><h3>' + icon('clock', 16) + ' Provider limits</h3>' +
      '<span class="muted pl-note">GoProxy’s own count of the requests in each provider window</span>' +
      (pd && pd.userFiltered ? '<span class="muted pl-note">Provider figures are for the whole account</span>' : '') + '</div>';
    if (!accts.length) return html + '<div class="stat-empty">No provider accounts</div></div>';
    accts.forEach(function (a) {
      var prov = providerLabel(a.provider);
      html += '<div class="pl-account"><div class="pl-head"><strong>' + escapeHtml(a.name || a.id) + '</strong> ' +
        '<span class="badge ' + prov.cls + '">' + escapeHtml(prov.label) + '</span>' +
        (a.tier ? ' <span class="muted">' + escapeHtml(a.tier) + '</span>' : '') + '</div>' +
        '<div class="price-table-wrap"><table class="price-table stats-table pl-table m-cards"><thead><tr>' +
        '<th>Window</th><th data-prio="3">Period</th><th class="num" data-prio="2">Requests</th><th>Tokens</th>' +
        '<th title="GoProxy’s estimate of what the window used">GoProxy usage</th>' +
        '<th data-prio="1">Provider reports</th><th></th><th class="m-toggle-cell"><span class="sr-only">Details</span></th></tr></thead><tbody>';
      a.windows.forEach(function (w) {
        var g = w.goproxy || {};
        var isOD = a.provider === 'open-design';
        var key = 'pl|' + a.id + '|' + w.label;
        html += '<tr class="m-card' + cardOpenClass(key) + '"><td class="m-title"><strong>' + escapeHtml(w.label) + '</strong></td>' +
          '<td class="pl-period" data-label="Period" data-prio="3">' + plPeriodHTML(w) + '</td>' +
          '<td class="num" data-label="Requests" data-prio="2">' + (g.requests || 0) + (g.errors ? '<div class="st-sub st-bad">' + g.errors + ' failed</div>' : '') + '</td>' +
          '<td class="pl-tokcell" data-label="Tokens" data-prio="more"><div class="pl-tok">' +
            tokenBarSVG(g.cached || 0, g.freshInput || 0, g.output || 0, 120, g.cacheWrite || 0) +
            '<div class="pl-tok-grid">' + plTokCell('Input', g.freshInput) + plTokCell('Cache read', g.cached) +
            plTokCell('Cache write', g.cacheWrite) + plTokCell('Output', g.output) + '</div></div></td>' +
          '<td data-label="GoProxy usage" data-prio="more">' + plUsageHTML(isOD, w, g) +
            ((isOD && g.listUsd > 0) || Math.abs((g.listUsd || 0) - (g.charged || 0)) > 0.005 ? '<div class="st-sub">list price ' + escapeHtml(plMoney(g.listUsd)) + '</div>' : '') +
            (g.unpriced ? '<div class="st-sub">+' + g.unpriced + ' without a price</div>' : '') + '</td>' +
          '<td data-label="Provider reports" data-prio="1">' + plProvider(w.provider) + '</td>' +
          '<td data-prio="more"><button class="btn btn-secondary btn-sm" data-pl-acct="' + escapeHtml(a.id) + '" data-pl-from="' +
            escapeHtml(w.start) + '" data-pl-label="' + escapeHtml((a.name || a.id) + ' · ' + w.label) + '">Requests</button></td>' +
          cardToggleCell(key) + '</tr>';
      });
      html += '</tbody></table></div></div>';
    });
    return html + '<p class="muted pl-foot">Open-Design: 1 credit = $0.0001. Plan credits = list price \u00d7 the model\u2019s plan share, with Open-Design\u2019s published prices, rounded up per request as Open-Design does. ' +
      'DeepSeek peak hours double OpenCode Go and Command Code prices. Prices are GoProxy’s estimate.</p></div>';
  }

  // openWindowRequests lists every request of the account since from, with
  // a CSV download for comparing against the provider's own records.
  function openWindowRequests(acct, from, label) {
    var to = new Date().toISOString().replace(/\.\d+Z$/, 'Z');
    var fromISO = new Date(from).toISOString().replace(/\.\d+Z$/, 'Z');
    var q = '?account=' + encodeURIComponent(acct) + '&from=' + encodeURIComponent(fromISO) + '&to=' + encodeURIComponent(to);
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading…</div>';
    openModal(label, holder, { width: '900px' });
    api.get('/api/stats/providers/requests' + q).then(function (res) {
      var rows = (res && res.requests) || [];
      var sum = rows.reduce(function (s, r) {
        s.charged += r.charged || 0; s.credits += r.credits || 0; s.list += r.listUsd || 0; s.fresh += r.freshInput || 0; s.cached += r.cached || 0; s.out += r.output || 0;
        return s;
      }, { charged: 0, credits: 0, list: 0, fresh: 0, cached: 0, out: 0 });
      var charge = function (r) { return r.credits ? plCredits(r.credits) + ' credits' : plMoney(r.charged); };
      var shown = rows.slice(0, 500);
      var html = '<div class="pl-dlg-head"><span>' + rows.length + ' requests · charged <strong>' + escapeHtml(charge(sum)) +
        '</strong> · list ' + escapeHtml(plMoney(sum.list)) + ' · new ' + escapeHtml(FMT.compact(sum.fresh)) +
        ' · cached ' + escapeHtml(FMT.compact(sum.cached)) + ' · output ' + escapeHtml(FMT.compact(sum.out)) +
        '</span><button class="btn btn-primary btn-sm" data-pl-csv>Download CSV</button></div>';
      if (!rows.length) {
        holder.innerHTML = html + '<div class="dlg-empty">No requests in this window</div>';
      } else {
        html += '<div class="price-table-wrap pl-dlg-table"><table class="price-table stats-table"><thead><tr><th>Time</th><th>Model</th><th>Session</th>' +
          '<th class="num">New in</th><th class="num">Cached</th><th class="num">Output</th><th class="num">List price</th><th class="num">Charged</th><th class="num">Status</th></tr></thead><tbody>' +
          shown.map(function (r) {
            return '<tr><td>' + escapeHtml(plWhen(r.time)) + '</td><td>' + escapeHtml(state.bareModel(r.model)) + '</td>' +
              '<td class="mono" data-label="Session">' + escapeHtml(r.session ? '…' + r.session.slice(-6) : '—') + '</td>' +
              '<td class="num" data-label="New in">' + escapeHtml(FMT.compact(r.freshInput || 0)) + '</td><td class="num" data-label="Cached">' + escapeHtml(FMT.compact(r.cached || 0)) + '</td>' +
              '<td class="num" data-label="Output">' + escapeHtml(FMT.compact(r.output || 0)) + '</td><td class="num" data-label="List price">' + escapeHtml(r.priced ? plMoney(r.listUsd) : '—') + '</td>' +
              '<td class="num" data-label="Charged">' + escapeHtml(r.priced ? charge(r) : 'no price') + '</td>' +
              '<td class="num' + (r.status >= 400 || r.status < 200 ? ' st-bad' : '') + '" data-label="Status">' + r.status + '</td></tr>';
          }).join('') + '</tbody></table></div>' +
          (rows.length > shown.length ? '<p class="muted">Showing the newest ' + shown.length + '; the CSV has all ' + rows.length + '.</p>' : '');
        holder.innerHTML = html;
      }
      var btn = holder.querySelector('[data-pl-csv]');
      if (btn) btn.addEventListener('click', function () {
        exportDownload('/api/stats/providers/requests' + q + '&format=csv', 'goproxy-' + acct + '-' + fromISO.slice(0, 16).replace(/-/g, '').replace('T', '-').replace(':', '') + '.csv', btn);
      });
    }).catch(function (e) {
      holder.innerHTML = '<div class="dlg-empty">Failed to load: ' + escapeHtml((e && e.message) || 'error') + '</div>';
    });
  }

  function statsMetricSwitch() {
    return '<div class="segmented segmented-sm" role="group" aria-label="Chart">' + Object.keys(STATS_METRICS).map(function (k) {
      return '<button class="seg-btn' + (k === statsState.metric ? ' active' : '') + '" data-stats-metric="' + k + '">' +
        escapeHtml(STATS_METRICS[k].label) + '</button>';
    }).join('') + '</div>';
  }

  // chartBuckets maps API buckets to StackedBars input.
  function chartBuckets(series) {
    return ((series && series.buckets) || []).map(function (b) {
      return { t: new Date(b.time).getTime(), freshInput: b.freshInput || 0, cached: b.cached || 0,
        output: b.output || 0, ok: Math.max(0, (b.requests || 0) - (b.errors || 0)), errors: b.errors || 0, tps: b.tps || 0 };
    });
  }

  function chartTimeFormat(bucketSeconds) {
    if (bucketSeconds >= 86400) return function (d) { return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' }); };
    if (bucketSeconds >= 6 * 3600) return function (d) {
      return d.toLocaleDateString(undefined, { weekday: 'short' }) + ' ' + d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
    };
    return function (d) { return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' }); };
  }

  // renderBarsInto draws series into box with the given metric; returns the
  // legend HTML (with window totals per layer).
  function renderBarsInto(box, series, metricKey, force) {
    var m = STATS_METRICS[metricKey] || STATS_METRICS.tokens;
    var buckets = chartBuckets(series);
    var width = Math.max(240, (box.clientWidth || 900) - 4);
    var fp = metricKey + '|' + width + '|' + JSON.stringify(series || null);
    if (!force && box._fp === fp) return null;
    box._fp = fp;
    box.innerHTML = '';
    var any = buckets.some(function (b) { return m.layers.some(function (l) { return b[l.key] > 0; }); });
    if (!any) {
      box.innerHTML = '<div class="stat-empty">' + (metricKey === 'speed'
        ? 'No measured replies in this period yet'
        : 'No requests in this period') + '</div>';
    } else {
      var bs = (series && series.bucketSeconds) || 0;
      box.appendChild(StackedBars(buckets, { width: width, height: 230, layers: m.layers, format: m.format,
        timeFormat: chartTimeFormat(bs), bucketMs: bs * 1000, integer: !!m.integer, labelWidth: isPhone() ? 84 : 0 }));
    }
    return m.layers.slice().reverse().map(function (l) {
      var total = 0;
      if (metricKey !== 'speed') buckets.forEach(function (b) { total += b[l.key] || 0; });
      return '<span><i class="sw ' + l.sw + '"></i>' + escapeHtml(l.label) +
        (metricKey !== 'speed' ? ' <strong>' + escapeHtml(m.format(total)) + '</strong>' : '') + '</span>';
    }).join('');
  }

  function drawStatsChart(force) {
    var box = $('#stats-chart', viewEl);
    if (!box) return;
    var legend = renderBarsInto(box, statsState.series, statsState.metric, force);
    if (legend !== null) setSection($('#stats-legend', viewEl), legend, true);
  }

  function sortRows(rows, key, dir) {
    var val = {
      name: function (r) { return (r.name || r.model || '').toLowerCase(); },
      lastSeen: function (r) { return new Date(r.lastSeen).getTime() || 0; },
      requests: function (r) { return r.requests || 0; },
      tokens: function (r) { return r.tokens || 0; },
      cache: function (r) { return r.tokensIn > 0 ? (r.cacheReadTokens || 0) / r.tokensIn : -1; },
      speed: function (r) { return r.speedSamples > 0 ? r.tps : -1; },
      cost: function (r) { return r.estimatedCost || 0; }
    }[key] || function (r) { return r.tokens || 0; };
    return rows.slice().sort(function (a, b) {
      var x = val(a), y = val(b);
      return (x < y ? -1 : x > y ? 1 : 0) * dir;
    });
  }

  function sortHeader(label, key, num) {
    var on = statsState.sort.key === key;
    return '<th class="' + (num ? 'num ' : '') + 'sortable' + (on ? ' sorted' : '') + '" data-stats-sort="' + key + '" tabindex="0" role="button">' +
      escapeHtml(label) + (on ? (statsState.sort.dir < 0 ? ' ↓' : ' ↑') : '') + '</th>';
  }

  // sessionsSortHTML is the "Sort by" select of the Sessions card on phones:
  // the same keys as the column headers, with the direction as a button.
  function sessionsSortHTML() {
    var keys = [['name', 'Session'], ['lastSeen', 'Last active'], ['requests', 'Requests'], ['tokens', 'Tokens'],
      ['cache', 'Cache'], ['speed', 'Speed'], ['cost', 'Est. cost']];
    return '<div class="m-sort"><label class="m-sort-label" for="stats-sort-key">Sort by</label>' +
      '<select class="field-select" id="stats-sort-key">' + keys.map(function (k) {
        return '<option value="' + k[0] + '"' + (k[0] === statsState.sort.key ? ' selected' : '') + '>' + escapeHtml(k[1]) + '</option>';
      }).join('') + '</select>' +
      '<button type="button" class="btn btn-secondary m-sort-dir" data-stats-sort-dir="1">' +
      (statsState.sort.dir < 0 ? 'Descending ↓' : 'Ascending ↑') + '</button></div>';
  }

  var SESSIONS_SHOWN = 50;

  function sessionsPeriodHTML() {
    return '<div class="segmented segmented-sm" role="group" aria-label="Sessions period">' + SESSION_PERIODS.map(function (o) {
      return '<button class="seg-btn' + (o.v === statsState.sessMinutes ? ' active' : '') + '" data-stats-sess-min="' + o.v + '">' +
        escapeHtml(o.label) + '</button>';
    }).join('') + '</div>';
  }

  function statsSessionsHTML(sd) {
    var all = sd ? Object.keys(sd.perSession || {}).map(function (k) { return sd.perSession[k]; }) : [];
    // The card shows the top SESSIONS_SHOWN. Sorted by Last active, that is the
    // most recently active ones; with any other sort it stays the biggest by
    // tokens, as before.
    var pickKey = statsState.sort.key === 'lastSeen' ? 'lastSeen' : 'tokens';
    var top = sortRows(all, pickKey, -1).slice(0, SESSIONS_SHOWN);
    var rows = sortRows(top, statsState.sort.key, statsState.sort.dir);
    var html = '<div class="card stats-card"><div class="card-header"><h3>' + icon('users', 16) + ' Sessions</h3>' +
      '<div class="sess-head-right"><span class="stat-count">' + (all.length > SESSIONS_SHOWN ? 'top ' + SESSIONS_SHOWN + ' of ' + all.length : String(all.length)) + '</span>' +
      sessionsPeriodHTML() + '</div></div>';
    if (!sd) return html + '<div class="stat-empty">Loading…</div></div>';
    if (!rows.length) return html + '<div class="stat-empty">No sessions in this period</div></div>';
    if (isPhone()) html += sessionsSortHTML();
    html += '<div class="price-table-wrap"><table class="price-table stats-table m-cards"><thead><tr>' +
      sortHeader('Session', 'name') + sortHeader('Last active', 'lastSeen') + sortHeader('Requests', 'requests', true) +
      sortHeader('Tokens', 'tokens', true) + sortHeader('Cache', 'cache', true) + sortHeader('Speed', 'speed', true) +
      sortHeader('Est. cost', 'cost', true) + '<th class="m-toggle-cell"><span class="sr-only">Details</span></th></tr></thead><tbody>';
    rows.forEach(function (r) {
      var meta = [];
      if (r.model) meta.push(state.bareModel(r.model));
      if (r.subagents) meta.push(r.subagents + (r.subagents === 1 ? ' subagent' : ' subagents'));
      if (r.errorRequests) meta.push(r.errorRequests + ' failed');
      if (!r.id) meta = ['requests without an opencode session (incl. history before session tracking)'];
      var key = 'ss|' + (r.id || '-');
      html += '<tr class="clickable m-card' + cardOpenClass(key) + '" data-stats-session="' + escapeHtml(r.id || '-') + '" tabindex="0" role="button" title="Show this session’s activity">' +
        '<td class="st-session m-title"><div class="st-name">' + escapeHtml(r.name || 'Session') + '</div>' +
        '<div class="st-sub">' + escapeHtml(meta.join(' · ')) + '</div></td>' +
        '<td data-label="Last active" data-prio="1">' + escapeHtml(lastActive(r.lastSeen)) + '</td>' +
        '<td class="num" data-label="Requests" data-prio="3">' + (r.requests || 0) + '</td>' +
        '<td class="num" data-label="Tokens" data-prio="2" title="' + escapeHtml(tokenTitle(r)) + '"><span class="st-tok">' +
        tokenBarSVG(r.cacheReadTokens || 0, r.freshInput || 0, r.tokensOut || 0) + ' ' + escapeHtml(FMT.compact(r.tokens || 0)) + '</span></td>' +
        '<td class="num" data-label="Cache" data-prio="more">' + cachePct(r.cacheReadTokens || 0, r.tokensIn || 0) + '</td>' +
        '<td class="num" data-label="Speed" data-prio="more">' + fmtSpeed(r.tps, r.speedSamples) + '</td>' +
        '<td class="num" data-label="Est. cost" data-prio="4">' + escapeHtml(FMT.money(r.estimatedCost || 0)) + '</td>' +
        cardToggleCell(key) + '</tr>';
    });
    return html + '</tbody></table></div></div>';
  }

  function statsModelsHTML(s) {
    var rows = Object.keys(s.perModel || {}).map(function (k) { return s.perModel[k]; })
      .sort(function (a, b) { return (b.tokens || 0) - (a.tokens || 0); });
    var html = '<div class="card stats-card"><div class="card-header"><h3>' + icon('tag', 16) + ' Models</h3>' +
      '<span class="stat-count">' + rows.length + '</span></div>';
    if (!rows.length) return html + '<div class="stat-empty">No model traffic in this period</div></div>';
    html += '<div class="price-table-wrap"><table class="price-table stats-table m-cards"><thead><tr>' +
      '<th>Model</th><th class="num">Requests</th><th class="num">Tokens</th><th class="num">Cache</th>' +
      '<th class="num">Speed</th><th class="num">First token</th><th class="num">Failed</th><th class="num">Est. cost</th>' +
      '<th class="m-toggle-cell"><span class="sr-only">Details</span></th></tr></thead><tbody>';
    rows.forEach(function (m) {
      var prov = providerLabel(m.provider);
      var key = 'sm|' + m.model;
      html += '<tr class="m-card' + cardOpenClass(key) + '"><td class="st-session m-title"><div class="st-name">' + escapeHtml(state.bareModel(m.model)) + '</div>' +
        '<div class="st-sub"><span class="badge ' + prov.cls + '">' + escapeHtml(prov.label) + '</span></div></td>' +
        '<td class="num" data-label="Requests" data-prio="2">' + (m.requests || 0) + '</td>' +
        '<td class="num" data-label="Tokens" data-prio="1" title="' + escapeHtml(tokenTitle(m)) + '"><span class="st-tok">' +
        tokenBarSVG(m.cacheReadTokens || 0, m.freshInput || 0, m.tokensOut || 0) + ' ' + escapeHtml(FMT.compact(m.tokens || 0)) + '</span></td>' +
        '<td class="num" data-label="Cache" data-prio="4">' + cachePct(m.cacheReadTokens || 0, m.tokensIn || 0) + '</td>' +
        '<td class="num" data-label="Speed" data-prio="more">' + fmtSpeed(m.tps, m.speedSamples) + '</td>' +
        '<td class="num" data-label="First token" data-prio="more">' + fmtWait(m.firstTokenMs || 0, m.speedSamples) + '</td>' +
        '<td class="num' + (m.errorRequests ? ' st-bad' : '') + '" data-label="Failed" data-prio="more">' +
        (m.errorRequests ? '<button class="btn-link" data-stats-failed-model="' + escapeHtml(m.model) + '" title="Show these failed requests">' +
          m.errorRequests + '</button>' : '0') + '</td>' +
        '<td class="num" data-label="Est. cost" data-prio="3">' + escapeHtml(FMT.money(m.estimatedCost || 0)) + '</td>' +
        cardToggleCell(key) + '</tr>';
    });
    return html + '</tbody></table></div></div>';
  }

  function statsUsersHTML(s) {
    if (statsState.userId || !s.users || s.users.length < 2) return '';
    var rows = Object.keys(s.perUser || {}).map(function (k) { return s.perUser[k]; })
      .sort(function (a, b) { return (b.tokens || 0) - (a.tokens || 0); });
    var html = '<div class="card stats-card"><div class="card-header"><h3>' + icon('users', 16) + ' Users</h3>' +
      '<span class="stat-count">' + rows.length + '</span></div>' +
      '<div class="price-table-wrap"><table class="price-table stats-table m-cards"><thead><tr>' +
      '<th>User</th><th class="num">Requests</th><th class="num">Tokens</th><th class="num">Cache</th>' +
      '<th class="num">Speed</th><th class="num">Est. cost</th><th class="num">Budget</th>' +
      '<th class="m-toggle-cell"><span class="sr-only">Details</span></th></tr></thead><tbody>';
    rows.forEach(function (u) {
      var key = 'us|' + u.userId;
      html += '<tr class="clickable m-card' + cardOpenClass(key) + '" data-stats-user="' + escapeHtml(u.userId) + '" tabindex="0" role="button" title="Show only this user">' +
        '<td class="st-session m-title"><div class="st-name">' + escapeHtml(u.userName || u.userId) + '</div></td>' +
        '<td class="num" data-label="Requests" data-prio="2">' + (u.requests || 0) + '</td>' +
        '<td class="num" data-label="Tokens" data-prio="1" title="' + escapeHtml(tokenTitle(u)) + '"><span class="st-tok">' +
        tokenBarSVG(u.cacheReadTokens || 0, u.freshInput || 0, u.tokensOut || 0) + ' ' + escapeHtml(FMT.compact(u.tokens || 0)) + '</span></td>' +
        '<td class="num" data-label="Cache" data-prio="4">' + cachePct(u.cacheReadTokens || 0, u.tokensIn || 0) + '</td>' +
        '<td class="num" data-label="Speed" data-prio="more">' + fmtSpeed(u.tps, u.speedSamples) + '</td>' +
        '<td class="num" data-label="Est. cost" data-prio="3">' + escapeHtml(FMT.money(u.estimatedCost || 0)) + '</td>' +
        '<td class="num" data-label="Budget" data-prio="more">' + (u.monthlyBudget > 0 ? escapeHtml(FMT.money(u.monthlyBudget)) + '/mo' : '—') + '</td>' +
        cardToggleCell(key) + '</tr>';
    });
    return html + '</tbody></table></div></div>';
  }

  // openSessionStats shows one session's numbers and its activity chart.
  function openSessionStats(id) {
    var s = statsState.sessions;
    var key = id === '-' ? '' : id;
    var r = s && s.perSession && s.perSession[key];
    if (!r) return;
    var holder = document.createElement('div');
    holder.className = 'chart-dlg';
    var cell = function (label, value, sub) {
      return '<div class="sd-cell"><div class="sd-label">' + escapeHtml(label) + '</div><div class="sd-val">' + escapeHtml(value) +
        '</div>' + (sub ? '<div class="sd-sub">' + escapeHtml(sub) + '</div>' : '') + '</div>';
    };
    var grid = document.createElement('div');
    grid.className = 'sd-grid';
    grid.innerHTML =
      cell('Requests', String(r.requests || 0), r.errorRequests ? r.errorRequests + ' failed' : 'no failures') +
      cell('Tokens', FMT.compact(r.tokens || 0), 'output ' + FMT.compact(r.tokensOut || 0)) +
      cell('Cache hit', cachePct(r.cacheReadTokens || 0, r.tokensIn || 0), FMT.compact(r.cacheReadTokens || 0) + ' cached') +
      cell('Speed', fmtSpeed(r.tps, r.speedSamples), r.speedSamples ? r.speedSamples + ' replies measured' : 'not measured') +
      cell('First token', fmtWait(r.firstTokenMs || 0, r.speedSamples), 'typical wait') +
      cell('Est. cost', FMT.money(r.estimatedCost || 0), '');
    holder.appendChild(grid);
    var meta = document.createElement('div');
    meta.className = 'sd-meta';
    meta.textContent = [r.model ? state.bareModel(r.model) : '', r.subagents ? r.subagents + (r.subagents === 1 ? ' subagent included' : ' subagents included') : '',
      'active ' + new Date(r.firstSeen).toLocaleString() + ' \u2192 ' +
        (new Date(r.firstSeen).toDateString() === new Date(r.lastSeen).toDateString()
          ? new Date(r.lastSeen).toLocaleTimeString() : new Date(r.lastSeen).toLocaleString())]
      .filter(Boolean).join(' \u00b7 ');
    holder.appendChild(meta);
    var head = document.createElement('div');
    head.className = 'chart-windows';
    head.innerHTML = statsMetricSwitch().replace(/data-stats-metric/g, 'data-dlg-metric');
    holder.appendChild(dlgSection('Activity'));
    holder.appendChild(head);
    var box = document.createElement('div');
    box.className = 'stats-chart';
    box.innerHTML = '<div class="dlg-empty">Loading…</div>';
    holder.appendChild(box);
    var legend = document.createElement('div');
    legend.className = 'chart-legend';
    holder.appendChild(legend);
    var link = null;
    if (key && Date.now() - new Date(r.lastSeen).getTime() < 25 * 3600 * 1000) {
      link = document.createElement('a');
      link.href = '#/sessions';
      link.className = 'btn btn-secondary btn-sm stats-dlg-link';
      link.textContent = 'Open in Sessions';
      holder.appendChild(link);
    }
    var dlg = openModal(r.name || 'Session', holder, { width: '760px' });
    if (link) link.addEventListener('click', function () { dlg.close(); });
    var metric = statsState.metric, series = null;
    function draw() {
      var lg = renderBarsInto(box, series, metric, true);
      legend.innerHTML = lg || '';
      $$('[data-dlg-metric]', head).forEach(function (b) { b.classList.toggle('active', b.getAttribute('data-dlg-metric') === metric); });
    }
    head.addEventListener('click', function (e) {
      var b = e.target.closest('[data-dlg-metric]');
      if (!b) return;
      metric = b.getAttribute('data-dlg-metric');
      draw();
    });
    var q = statsQuery();
    q.sessionId = key || '-';
    if (key) { // a session's chart covers its own active time
      q.from = new Date(r.firstSeen).toISOString().replace(/\.\d+Z$/, 'Z');
      q.to = new Date(new Date(r.lastSeen).getTime() + 60000).toISOString().replace(/\.\d+Z$/, 'Z');
    }
    api.get('/api/stats/series', { query: q }).then(function (res) {
      series = res && res.series;
      draw();
    }).catch(function () { box.innerHTML = '<div class="dlg-empty">Failed to load the chart</div>'; });
  }

  function setStatsWindow(hours) {
    statsState.hours = hours;
    setSection($('#stats-window', viewEl), statsSegmented(), true);
    refreshStats();
  }

  function setStatsUser(userId) {
    statsState.userId = userId || '';
    refreshStats();
  }

  function setSessionsPeriod(minutes) {
    statsState.sessMinutes = minutes;
    statsState.sessions = null;
    setSection($('#stats-sessions', viewEl), statsSessionsHTML(null), true);
    refreshStats();
  }

  // Phone cards (statistics, models): a tap outside a card's title opens or
  // closes its details. Capture phase, so the row's own click does not run.
  document.addEventListener('click', function (e) {
    if (cardTapToggle(e)) e.stopPropagation();
  }, true);

  document.addEventListener('click', function (e) {
    if (CURRENT_VIEW !== 'statistics' || !e.target.closest) return;
    var t;
    if ((t = e.target.closest('[data-stats-sort-dir]'))) {
      statsState.sort = { key: statsState.sort.key, dir: -statsState.sort.dir };
      setSection($('#stats-sessions', viewEl), statsSessionsHTML(statsState.sessions), true);
      var dirBtn = $('[data-stats-sort-dir]', viewEl);
      if (dirBtn) dirBtn.focus();
      return;
    }
    if ((t = e.target.closest('[data-stats-hours]'))) return setStatsWindow(Number(t.getAttribute('data-stats-hours')));
    if ((t = e.target.closest('[data-stats-metric]'))) {
      statsState.metric = t.getAttribute('data-stats-metric');
      setSection($('#stats-metric', viewEl), statsMetricSwitch(), true);
      return drawStatsChart(true);
    }
    if ((t = e.target.closest('[data-stats-sort]'))) {
      var key = t.getAttribute('data-stats-sort');
      statsState.sort = { key: key, dir: statsState.sort.key === key ? -statsState.sort.dir : (key === 'name' ? 1 : -1) };
      return setSection($('#stats-sessions', viewEl), statsSessionsHTML(statsState.sessions), true);
    }
    if ((t = e.target.closest('[data-stats-sess-min]'))) return setSessionsPeriod(Number(t.getAttribute('data-stats-sess-min')));
    if ((t = e.target.closest('[data-stats-failed-model]'))) return openFailedDialog(t.getAttribute('data-stats-failed-model'));
    if ((t = e.target.closest('[data-pl-acct]'))) return openWindowRequests(t.getAttribute('data-pl-acct'), t.getAttribute('data-pl-from'), t.getAttribute('data-pl-label'));
    if ((t = e.target.closest('[data-stats-session]'))) return openSessionStats(t.getAttribute('data-stats-session'));
    if ((t = e.target.closest('[data-stats-user]'))) return setStatsUser(t.getAttribute('data-stats-user'));
    if ((t = e.target.closest('[data-stats-kpi]'))) {
      if (t.getAttribute('data-stats-kpi') === 'errors') {
        e.stopPropagation();
        return openFailedDialog('');
      }
      return openRequestLog('Request log', null, 'No requests yet');
    }
  });

  document.addEventListener('change', function (e) {
    if (CURRENT_VIEW === 'statistics' && e.target && e.target.id === 'stats-user') setStatsUser(e.target.value);
    if (CURRENT_VIEW === 'statistics' && e.target && e.target.id === 'stats-sort-key') {
      statsState.sort = { key: e.target.value, dir: statsState.sort.dir };
      setSection($('#stats-sessions', viewEl), statsSessionsHTML(statsState.sessions), true);
    }
  });

  var statsResizeTimer = null;
  window.addEventListener('resize', function () {
    if (CURRENT_VIEW !== 'statistics') return;
    clearTimeout(statsResizeTimer);
    statsResizeTimer = setTimeout(function () { drawStatsChart(false); }, 200);
  });

  // providerLabel maps a provider string to {label, badge class}.
  function providerLabel(p) {
    if (p === 'commandcode') return { label: 'Command Code', cls: 'badge-indigo' };
    if (p === 'open-design') return { label: 'Open-Design', cls: 'badge-deepPurple' };
    if (p === 'opencode') return { label: 'OpenCode Go', cls: 'badge-teal' };
    return { label: '—', cls: 'badge-grey' };
  }

  function noteErrorsCleared(res) {
    if (res && typeof res.errorsClearedAt === 'string') errorsCleared.at = res.errorsClearedAt;
  }
  // clearedClock formats the mark as HH:MM, with the day when not today.
  function clearedClock(iso) {
    var d = new Date(iso);
    if (!isFinite(d.getTime())) return '';
    var pad = function (n) { return n < 10 ? '0' + n : String(n); };
    var hm = pad(d.getHours()) + ':' + pad(d.getMinutes());
    return d.toDateString() === new Date().toDateString() ? hm : fmtDay(iso) + ' ' + hm;
  }
  // clearedSince is " since HH:MM" when errors were cleared within the last
  // hours (0 = any time), else ''.
  function clearedSince(hours) {
    var t = errorsCleared.at ? new Date(errorsCleared.at).getTime() : NaN;
    if (!isFinite(t) || (hours > 0 && t < Date.now() - hours * 3600e3)) return '';
    return ' since ' + clearedClock(errorsCleared.at);
  }
  // setErrorsCleared posts the mark (body null = now, {until: ''} = remove)
  // and refreshes what counts failures.
  function setErrorsCleared(body) {
    return api.post('/api/actions/clear-errors', body).then(function (res) {
      errorsCleared.previous = body ? null : ((res && res.previous) || '');
      noteErrorsCleared(res);
      statsState.inflight = null;
      if (CURRENT_VIEW === 'statistics') refreshStats();
      fetchToday();
      return res;
    });
  }

  // openFailedDialog lists every failed request of the page window (and
  // user), or only one model's, grouped by status and error at the top.
  // "Clear errors" marks every failure until now as seen (nothing is
  // deleted); "Show cleared" lists them again and "Undo clear" counts them
  // again.
  // hours set (the dashboard tile) means that window over all users;
  // otherwise the Statistics window and user.
  function openFailedDialog(model, hours) {
    var showCleared = false;
    var fromStats = hours == null;
    if (fromStats) hours = statsState.hours;
    var holder = document.createElement('div');
    openModal(model ? 'Failed · ' + state.bareModel(model) : 'Failed requests', holder, { width: '820px' });
    holder.addEventListener('click', function (e) {
      var b = e.target.closest && e.target.closest('[data-fl]');
      if (!b) return;
      var act = b.getAttribute('data-fl');
      if (act === 'show' || act === 'hide') { showCleared = act === 'show'; load(); return; }
      b.disabled = true;
      setErrorsCleared(act === 'clear' ? null : { until: errorsCleared.previous || '' }).then(function () {
        toast(act === 'clear' ? 'Errors cleared' : 'Cleared errors are counted again', 'success');
        showCleared = false;
        load();
      }).catch(function (err) {
        b.disabled = false;
        toast('Could not change: ' + ((err && err.data && err.data.error) || 'error'), 'error');
      });
    });
    load();

    function load() {
      var q = { hours: hours, limit: 500 };
      if (fromStats && statsState.userId) q.userId = statsState.userId;
      if (model) q.model = model;
      if (showCleared) q.cleared = 1;
      holder.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
      api.get('/api/stats/failed', { query: q }).then(function (res) {
        var rows = (res && res.failed) || [], groups = (res && res.groups) || [], total = (res && res.total) || 0;
        var cleared = (res && res.clearedCount) || 0;
        noteErrorsCleared(res);
        holder.innerHTML = failedHeadHTML(total, cleared, rows.length) + (total ? failedBodyHTML(groups, rows) : '');
      }).catch(function (e) {
        holder.innerHTML = '<div class="dlg-empty">Failed to load: ' + escapeHtml((e && e.message) || 'error') + '</div>';
      });
    }

    // failedHeadHTML is the count line with the clear/show/undo buttons.
    function failedHeadHTML(total, cleared, listed) {
      var at = errorsCleared.at, open = showCleared ? total - cleared : total;
      var since = clearedSince(hours);
      var btns = '';
      if (open > 0) {
        btns += '<button class="btn btn-sm" data-fl="clear" title="Mark every failure until now as seen (all models). Nothing is deleted.">' +
          icon('check', 14) + ' Clear errors</button>';
      }
      if (cleared > 0) {
        btns += showCleared
          ? '<button class="btn btn-ghost btn-sm" data-fl="hide">Hide cleared</button>'
          : '<button class="btn btn-ghost btn-sm" data-fl="show">Show cleared (' + cleared + ')</button>';
      }
      if (at) btns += '<button class="btn btn-ghost btn-sm" data-fl="undo" title="Count the cleared failures again">Undo clear</button>';
      var text = open
        ? open + ' failed' + since
        : 'No failed requests' + (since || ' in this period');
      if (showCleared && cleared) text += ' · ' + cleared + ' cleared, shown dimmed';
      if (listed < total) text += ' · newest ' + listed + ' listed';
      return '<div class="pl-dlg-head fl-head"><span>' + escapeHtml(text) + '</span>' +
        (btns ? '<span class="fl-actions">' + btns + '</span>' : '') + '</div>';
    }
  }

  document.addEventListener('click', function (e) {
    if (e.target.closest && e.target.closest('[data-dash-failed]')) {
      e.preventDefault();
      openFailedDialog('', 24);
    }
  });

  // failedBodyHTML is the failure groups and the rows (cleared ones dimmed).
  function failedBodyHTML(groups, rows) {
    var html = '<div class="fl-groups">' + groups.map(function (g) {
      return '<div class="fl-group"><span class="badge badge-red">' + escapeHtml(String(g.status)) + '</span>' +
        '<span class="fl-err-text">' + escapeHtml(g.error || '(no message)') + '</span><strong>' + g.count + '</strong></div>';
    }).join('') + '</div>';
    return html + '<div class="price-table-wrap fl-list"><table class="price-table stats-table"><thead><tr>' +
      '<th>Time</th><th>Model</th><th>Account</th><th>Status</th><th>Error</th></tr></thead><tbody>' +
      rows.map(function (r) {
        return '<tr' + (r.cleared ? ' class="fl-cleared" title="Cleared"' : '') + '><td>' + escapeHtml(lastActive(r.time)) + '</td>' +
          '<td>' + escapeHtml(state.bareModel(r.model)) + '</td>' +
          '<td data-label="Account">' + escapeHtml(r.account || '—') + '</td>' +
          '<td class="' + (r.cleared ? '' : 'st-bad') + '" data-label="Status">' + escapeHtml(String(r.status)) + '</td>' +
          '<td class="fl-err" data-label="Error">' + escapeHtml(r.error || '—') + '</td></tr>';
      }).join('') + '</tbody></table></div>';
  }

  // openSessionTimeline shows one session's request timeline: context growth,
  // cache %, first token, pauses, guard cuts and the compaction saving.
  function openSessionTimeline(sessionId) {
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
    openModal('Session timeline \u00b7 ' + sessionId.slice(0, 12), holder, { width: '820px' });
    api.get('/api/sessions/' + encodeURIComponent(sessionId) + '/timeline', { quiet: true }).then(function (res) {
      var pts = (res && res.timeline) || [];
      var summary = '<div class="tl-summary">' +
        '<span><strong>Context now</strong> ' + FMT.compact(res.contextEnd || 0) + ' tokens</span>' +
        '<span><strong>Pauses</strong> ' + FMT.latency(res.totalPausedMs || 0) + '</span>' +
        '<span><strong>Avg first token</strong> ' + FMT.latency(res.avgFirstTokenMs || 0) + '</span>' +
        (res.estimatedCompactionSavingMs > 0 ? '<span title="First-token time spent on the tokens above that size, at 13 s per 100K">' +
          '<strong>Compacting at ' + FMT.compact(res.compactAtTokens) + ' would save</strong> ~' +
          FMT.latency(res.estimatedCompactionSavingMs) + '</span>' : '') + '</div>';
      if (!pts.length) {
        holder.innerHTML = summary + '<div class="dlg-empty">No requests recorded for this session.</div>';
        return;
      }
      var rows = pts.map(function (pt) {
        // A subagent has its own context and is not in the numbers above.
        var sub = pt.sessionId !== sessionId ? ' <span class="badge badge-grey">subagent</span>' : '';
        return '<tr><td>' + escapeHtml(new Date(pt.time).toLocaleTimeString()) + '</td>' +
          '<td>' + escapeHtml(state.bareModel(pt.model || '')) + sub + '</td>' +
          '<td class="num">' + FMT.compact(pt.contextTokens || pt.inputTokens || 0) + '</td>' +
          '<td class="num">' + Math.round(pt.cachePercent || 0) + '%</td>' +
          '<td class="num">' + FMT.latency(pt.firstTokenMs || 0) + '</td>' +
          '<td class="num">' + (pt.pausedMs ? FMT.latency(pt.pausedMs) : '\u2014') + '</td>' +
          '<td>' + (pt.guardCut ? 'cut ' + (pt.guardDroppedMsgs || 0) + ' msgs' : '\u2014') + '</td></tr>';
      }).join('');
      holder.innerHTML = summary + '<div class="price-table-wrap"><table class="price-table stats-table"><thead><tr>' +
        '<th>Time</th><th>Model</th><th class="num">Context</th><th class="num">Cache</th>' +
        '<th class="num">First token</th><th class="num">Paused</th><th>Guard</th></tr></thead><tbody>' +
        rows + '</tbody></table></div>';
    }).catch(function (e) {
      holder.innerHTML = '<div class="dlg-empty">Failed to load timeline: ' +
        escapeHtml((e && e.data && e.data.error) || (e && e.message) || 'error') + '</div>';
    });
  }

  // openRequestLog fetches the last 200 requests and renders them in a dialog,
  // optionally filtered by filterFn.
  function openRequestLog(title, filterFn, emptyMsg) {
    var holder = document.createElement('div');
    var pick = function (id, label, all, list) {
      return '<select class="field-select" id="' + id + '" aria-label="' + label + '"><option value="">' + all + '</option>' +
        (list || []).map(function (x) {
          return '<option value="' + escapeHtml(x.id) + '">' + escapeHtml(x.name || x.id) + '</option>';
        }).join('') + '</select>';
    };
    var data = state.data || {};
    holder.innerHTML = '<div class="log-filters">' +
      '<label><input type="checkbox" id="rl-failed"> Failed only</label>' +
      '<input class="field-input" id="rl-model" placeholder="Model" aria-label="Model">' +
      pick('rl-account', 'Account', 'All accounts', data.accounts) +
      '<input class="field-input" id="rl-session" placeholder="Session name or id" aria-label="Session name or id">' +
      pick('rl-user', 'User', 'All users', data.users) +
      '<label>Before <input class="field-input" id="rl-before" type="datetime-local"></label>' +
      '</div><div class="log-results"><div class="dlg-empty">Loading\u2026</div></div>';
    openModal(title, holder, { width: '760px' });
    var results = $('.log-results', holder);
    var fetchLog = function () {
      var q = { n: 200 };
      if ($('#rl-failed', holder).checked) q.failed = '1';
      var model = $('#rl-model', holder).value.trim();
      if (model) q.model = model;
      var acct = $('#rl-account', holder).value;
      if (acct) q.account = acct;
      var session = $('#rl-session', holder).value.trim();
      if (session) q.session = session;
      var user = $('#rl-user', holder).value;
      if (user) q.user = user;
      var before = $('#rl-before', holder).value;
      if (before) q.before = new Date(before).toISOString();
      results.innerHTML = '<div class="dlg-empty">Loading\u2026</div>';
      api.get('/api/requests', { query: q }).then(function (res) {
        var reqs = (res && res.requests) || [];
        if (filterFn) reqs = reqs.filter(filterFn);
        results.innerHTML = '';
        if (!reqs.length) {
          results.innerHTML = '<div class="dlg-empty">' + escapeHtml(emptyMsg || 'No requests') + '</div>';
          return;
        }
        reqs.forEach(function (r) { results.appendChild(requestLogRow(r)); });
      }).catch(function (e) {
        results.innerHTML = '<div class="dlg-empty">Failed to load: ' +
          escapeHtml((e && e.message) || 'error') + '</div>';
      });
    };
    holder.querySelectorAll('input, select').forEach(function (inp) {
      inp.addEventListener('change', fetchLog);
    });
    fetchLog();
  }

  // dlgSection renders a small uppercase section heading inside a dialog.
  function dlgSection(title) {
    var el = document.createElement('div');
    el.className = 'dlg-section';
    el.textContent = title;
    return el;
  }

  // dlgInfoRow renders one label + value line inside a dialog.
  function dlgInfoRow(label, value, hint) {
    var row = document.createElement('div');
    row.className = 'dlg-row';
    row.innerHTML = '<span class="dlg-model">' + escapeHtml(label) + '</span>' +
      '<span class="dlg-meta">' + escapeHtml(value) + (hint ? ' \u00b7 ' + escapeHtml(hint) : '') + '</span>';
    return row;
  }

  // ------------------------------------------------------------------
  document.addEventListener('DOMContentLoaded', boot);
})();
