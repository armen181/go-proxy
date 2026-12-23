// The Models page: every model once, by family, the most used first, with what
// each provider offers and the account that is next. The server joins the lists
// (GET /api/models); this file only draws them. Loaded after app.js.
(function () {
  'use strict';
  var $ = ui.$, escapeHtml = ui.escapeHtml;

  var PROV = {
    opencode: { name: 'OpenCode Go', cls: 'oc' },
    commandcode: { name: 'Command Code', cls: 'cc' },
    'open-design': { name: 'Open-Design', cls: 'od' }
  };
  var MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

  // ---- the list, shared with the Routing page ----
  var list = { data: null, error: '', loading: null, again: false };

  // load gets the list. A call while one is running makes it run once more, so
  // that the last change is always in it.
  list.load = function () {
    if (list.loading) { list.again = true; return list.loading; }
    list.loading = api.get('/api/models', { quiet: true }).then(function (res) {
      list.data = res;
      list.error = '';
    }).catch(function (err) {
      list.error = (err && err.data && err.data.error) || 'GoProxy did not answer';
    }).then(function () {
      list.loading = null;
      if (list.again) { list.again = false; return list.load(); }
    });
    return list.loading;
  };
  list.all = function () {
    return ((list.data && list.data.families) || []).reduce(function (out, f) { return out.concat(f.models); }, []);
  };
  // find gives the model that a client means by any of its names.
  list.find = function (id) {
    var want = normalizeModel(id);
    return list.all().filter(function (m) {
      return m.key === want || normalizeModel(m.id) === want || m.offers.some(function (o) { return normalizeModel(o.id) === want; });
    })[0] || null;
  };
  window.modelList = list;

  // ---- the page ----
  var query = '';
  var showAll = false;

  ui.registerView('models', function () {
    var view = $('#view');
    if (!$('#md-list')) {
      view.innerHTML = '<div class="view-header"><div><h2>Models</h2><p class="view-sub" id="md-sub"></p></div>' +
        '<div class="view-actions"><button class="btn btn-secondary" id="md-refresh"><span>' + icon('refresh', 15) + '</span> Refresh lists</button></div></div>' +
        '<label class="md-search"><span class="sr-only">Search all models</span><input type="search" class="field-input" id="md-search" ' +
        'placeholder="Search all models" autocomplete="off" value="' + escapeHtml(query) + '"></label>' +
        '<div id="md-list"></div>';
      wire();
    }
    paint();
    list.load().then(paint);
  });

  // The next account changes with the quotas; not more often than every 10 s.
  var loadedAt = 0;
  ui.onLive('models', function () {
    if (Date.now() - loadedAt < 10000) return;
    loadedAt = Date.now();
    list.load().then(paint);
  });

  function shown(m) {
    var q = query.trim().toLowerCase();
    if (!q) return showAll || m.popular;
    return [m.name, m.id, m.family].concat(m.offers.map(function (o) { return o.id; })).join(' ').toLowerCase().indexOf(q) >= 0;
  }

  function paint() {
    var box = $('#md-list');
    if (!box) return;
    if (!list.data) {
      ui.patch(box, list.error
        ? '<div class="error-state"><h3>The models could not be loaded</h3><p>' + escapeHtml(list.error) + '</p><button class="btn btn-secondary" data-act="reload">Try again</button></div>'
        : '<p class="muted">Loading\u2026</p>');
      return;
    }
    var all = list.all();
    ui.patch($('#md-sub'), 'What each provider offers, in USD per 1M tokens as GoProxy counts it, and which account is next. Most used in the last ' + list.data.days + ' days first.');
    if (!all.length) {
      ui.patch(box, '<div class="empty-state"><div class="empty-icon">' + icon('tag', 28) + '</div><h3>No models yet</h3>' +
        '<p>Add an account first, then press Refresh lists.</p></div>');
      return;
    }
    var count = 0;
    var html = list.data.families.map(function (f) {
      var models = f.models.filter(shown);
      count += models.length;
      if (!models.length) return '';
      return '<section class="md-family"><h3>' + escapeHtml(f.name) +
        (f.requests ? ' <span class="muted">' + plural(f.requests, 'request') + '</span>' : '') + '</h3>' +
        '<div class="md-rows">' + models.map(rowHTML).join('') + '</div></section>';
    }).join('');
    if (query.trim()) {
      if (!count) html = '<div class="empty-state"><h3>No model matches \u201c' + escapeHtml(query.trim()) + '\u201d</h3></div>';
    } else if (showAll || count < all.length) {
      html += '<div class="md-more"><button class="btn btn-secondary" data-act="all" data-f="all" aria-expanded="' + showAll + '">' +
        (showAll ? 'Show only the most used' : 'Show all ' + all.length + ' models') + '</button></div>';
    }
    ui.patch(box, html);
  }

  function rowHTML(m) {
    var facts = [];
    if (m.context) facts.push(ui.fmtCtx(m.context) + ' context');
    if (m.maxOutput) facts.push(ui.fmtCtx(m.maxOutput) + ' output');
    if (m.vision) facts.push('images');
    if (m.requests) facts.push(plural(m.requests, 'request'));
    var star = m.pinned ? 'Do not keep ' + m.name + ' on top' : 'Always show ' + m.name + ' first';
    return '<div class="md-row" data-key="' + escapeHtml(m.key) + '">' +
      '<button class="icon-btn md-pin' + (m.pinned ? ' is-on' : '') + '" data-act="pin" data-f="pin-' + escapeHtml(m.key) + '" aria-pressed="' + m.pinned +
      '" aria-label="' + escapeHtml(star) + '" title="' + escapeHtml(star) + '">' + icon('star', 17) + '</button>' +
      '<div class="md-model"><button class="md-name" data-act="open" data-f="open-' + escapeHtml(m.key) + '">' + escapeHtml(m.name) + '</button>' +
      '<span class="md-id">' + escapeHtml(m.id) + '</span><span class="md-facts">' + escapeHtml(facts.join(' \u00b7 ')) + '</span></div>' +
      '<div class="md-offers">' + m.offers.map(offerHTML).join('') + '</div>' +
      '<div class="md-next">' + nextHTML(m) + '</div></div>';
  }

  function offerHTML(o) {
    var notes = [];
    if (o.build) notes.push('build of ' + buildDate(o.build));
    if (o.price && o.price.peakInput) notes.push('peak hours ' + inOut(o.price.peakInput, o.price.peakOutput));
    return '<div class="md-offer' + (o.usable ? '' : ' is-off') + '">' + provTag(o.provider) +
      '<span class="md-price">' + priceText(o) + '</span>' +
      (o.cheapest ? '<span class="badge badge-green">cheapest</span>' : '') +
      (o.usable ? '' : '<span class="md-why">' + escapeHtml(o.why) + '</span>') +
      (o.usable && notes.length ? '<span class="md-note">' + escapeHtml(notes.join(' \u00b7 ')) + '</span>' : '') + '</div>';
  }

  function nextHTML(m) {
    if (!m.next) return '<span class="md-none">No account can serve it now</span><span class="md-note">' + escapeHtml(m.unavailable || '') + '</span>';
    return '<span class="md-acct">' + icon('route', 14) + ' ' + escapeHtml(m.next.accountName) + '</span>' +
      '<span class="md-note">' + escapeHtml(m.because || '') + '</span>';
  }

  function provTag(p) {
    var v = PROV[p] || { name: p, cls: '' };
    return '<span class="prov-tag ' + v.cls + '">' + escapeHtml(v.name) + '</span>';
  }
  function priceText(o) {
    if (o.free) return 'free';
    return o.price ? escapeHtml(inOut(o.price.input, o.price.output)) : '<span class="muted">no price published</span>';
  }
  function inOut(input, output) { return FMT.price(input) + ' in \u00b7 ' + FMT.price(output) + ' out'; }
  function buildDate(b) { return (MONTHS[parseInt(b.slice(0, 2), 10) - 1] || '') + ' ' + parseInt(b.slice(2), 10); }
  function plural(n, word) { return n + ' ' + word + (n === 1 ? '' : 's'); }

  function wire() {
    $('#md-search').addEventListener('input', function () { query = this.value; paint(); });
    $('#md-refresh').addEventListener('click', function () {
      var btn = this;
      btn.classList.add('is-loading');
      btn.disabled = true;
      api.post('/api/actions/refresh-models').then(function (res) {
        ui.toast(ui.catalogRefreshSummary(res), 'success');
        state.refreshQuiet();
        return list.load().then(paint);
      }).catch(function (err) {
        ui.toast('The lists were not refreshed: ' + ui.errText(err), 'error');
      }).then(function () {
        btn.classList.remove('is-loading');
        btn.disabled = false;
      });
    });
    $('#md-list').addEventListener('click', function (e) {
      var btn = e.target.closest('[data-act]');
      var row = e.target.closest('.md-row');
      var m = row && list.all().filter(function (x) { return x.key === row.getAttribute('data-key'); })[0];
      switch (btn && btn.getAttribute('data-act')) {
        case 'all': showAll = !showAll; paint(); return;
        case 'reload': list.load().then(paint); return;
        case 'pin': pin(m); return;
      }
      // A click anywhere else in the row opens the details, unless it ended a
      // text selection (copying the id).
      if (m && !String(window.getSelection())) openDetails(m);
    });
  }

  function pin(m) {
    api.put('/api/models/pin', { model: m.id, pinned: !m.pinned }).then(function () {
      ui.toast(m.pinned ? m.name + ' is no longer kept on top' : m.name + ' is always shown first', 'success');
      return list.load().then(paint);
    }).catch(function (err) { ui.toast('Not saved: ' + ui.errText(err), 'error'); });
  }

  // ---- details ----
  function openDetails(m) {
    var holder = document.createElement('div');
    holder.className = 'detail-dlg';
    var base = proxyBase();
    var curl = 'curl ' + base + '/chat/completions \\\n  -H "Authorization: Bearer $GOPROXY_KEY" \\\n  -H "Content-Type: application/json" \\\n' +
      '  -d \'{"model":"' + m.id + '","messages":[{"role":"user","content":"hi"}]}\'';
    holder.innerHTML =
      '<div class="dl-section"><div class="dl-section-label">Next request</div><p class="md-dnext">' +
      (m.next ? 'Goes to <strong>' + escapeHtml(m.next.accountName) + '</strong>, because ' + escapeHtml(m.because) + '.'
        : 'No account can serve it now: ' + escapeHtml(m.unavailable || '')) +
      '</p><a class="routing-link" href="#/routing?model=' + encodeURIComponent(m.id) + '" data-act="route">Every account in order, and why \u2192</a></div>' +
      '<div class="dl-section"><div class="dl-section-label">Use it</div>' +
      line('Model', '<code>' + escapeHtml(m.id) + '</code>', m.id) + line('Base URL', '<code>' + escapeHtml(base) + '</code>', base) +
      '<div class="code-block-wrap"><button class="btn btn-ghost btn-sm dl-copy-btn" data-copy="' + escapeHtml(curl) + '">' + icon('copy', 12) + ' Copy</button>' +
      '<pre class="code-block">' + escapeHtml(curl) + '</pre></div>' +
      '<label class="toggle-row"><input type="checkbox" id="md-oc"' + (m.inOpencode ? ' checked' : '') + '> Show in opencode</label></div>' +
      m.offers.map(function (o) { return offerSection(o); }).join('');
    var dlg = ui.openModal(m.name, holder, { width: '620px' });
    holder.addEventListener('click', function (e) {
      var copy = e.target.closest('[data-copy]');
      if (copy) ui.copy(copy.getAttribute('data-copy'));
      if (e.target.closest('[data-act="route"]')) dlg.close();
    });
    $('#md-oc', holder).addEventListener('change', function () { showInOpencode(m, this); });
  }

  function line(label, value, copy) {
    return '<div class="dl-row row-flat"><span class="dl-label">' + escapeHtml(label) + '</span><span class="dl-value">' + value +
      (copy ? ' <button class="btn btn-ghost btn-sm" data-copy="' + escapeHtml(copy) + '" aria-label="Copy ' + escapeHtml(label) + '">' + icon('copy', 12) + '</button>' : '') +
      '</span></div>';
  }

  function offerSection(o) {
    var p = o.price;
    var html = '<div class="dl-section"><div class="dl-section-label">' + escapeHtml((PROV[o.provider] || {}).name || o.provider) + '</div>';
    if (!o.usable) html += '<p class="dl-note">Not used: ' + escapeHtml(o.why) + '.</p>';
    html += line('Only this provider first', '<code>' + escapeHtml(o.id) + '</code>', o.id);
    html += line('Price', priceText(o) + (o.cheapest ? ' <span class="badge badge-green">cheapest</span>' : ''));
    if (p && !o.free) {
      if (p.cacheRead || p.cacheWrite) html += line('Cached input', escapeHtml(FMT.price(p.cacheRead) + ' read' + (p.cacheWrite ? ' \u00b7 ' + FMT.price(p.cacheWrite) + ' write' : '')));
      if (p.peakInput) html += line('In peak hours', escapeHtml(inOut(p.peakInput, p.peakOutput)));
      (p.long || []).forEach(function (l) { html += line('Over ' + ui.fmtCtx(l.over) + ' tokens', escapeHtml(inOut(l.input, l.output))); });
    }
    if (o.monthlyUsd) html += line('Your plan allows', escapeHtml(FMT.price(o.monthlyUsd)) + ' a month for this model');
    var plans = Object.keys(o.plans || {});
    if (plans.length) {
      html += line('Allowed a month', escapeHtml(plans.sort(function (a, b) { return o.plans[a] - o.plans[b]; }).map(function (k) {
        return FMT.price(o.plans[k]) + ' (' + k.split('-').map(function (w) { return w.charAt(0).toUpperCase() + w.slice(1); }).join(' ') + ')';
      }).join(' \u00b7 ')));
    }
    if (o.planShare) html += line('Counts against the plan', Math.round(o.planShare * 100) + '% of the price');
    html += line('Context', o.context ? ui.fmtCtx(o.context) + ' tokens' : 'not published');
    html += line('Longest answer', o.maxOutput ? ui.fmtCtx(o.maxOutput) + ' tokens' : 'not published');
    html += line('Reads images', o.vision ? 'yes' : 'no');
    if (o.build) html += line('Build', 'of ' + buildDate(o.build));
    return html + '</div>';
  }

  // proxyBase is the address clients use: the published one when it is set,
  // else this page's host, where the proxy listens on its own port.
  function proxyBase() {
    var s = (state.data && state.data.settings) || {};
    var pub = (state.opencode || {}).publicURL;
    if (pub) return pub.replace(/\/+$/, '') + '/v1';
    var bind = s.proxyBind || '127.0.0.1';
    var host = bind === '127.0.0.1' || bind === 'localhost' || bind === '::1' ? '127.0.0.1' : location.hostname;
    return 'http://' + host + ':' + (s.proxyPort || 4880) + '/v1';
  }

  // showInOpencode adds or removes the model's ids in the list opencode gets.
  // Until the first choice opencode gets every model, so that list is written.
  function showInOpencode(m, box) {
    var oc = state.opencode || {};
    var on = box.checked;
    var ids = oc.modelsSet ? (oc.models || []) : list.all().reduce(function (out, x) { return out.concat(x.opencodeIds); }, []);
    ids = ids.filter(function (id) { return m.opencodeIds.indexOf(id) < 0; });
    if (on) ids = ids.concat(m.opencodeIds);
    var next = { publicURL: oc.publicURL || '', providerID: oc.providerID || '', workspaceName: oc.workspaceName || '', models: ids, modelsSet: true };
    api.put('/api/settings', { opencode: next }).then(function () {
      ui.toast(on ? 'opencode shows ' + m.name : 'opencode no longer shows ' + m.name, 'success');
      return state.refresh().then(function () { return list.load(); }).then(paint);
    }).catch(function (err) {
      box.checked = !on;
      ui.toast('Not saved: ' + ui.errText(err), 'error');
    });
  }
})();
