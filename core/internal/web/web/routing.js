// The Routing page: which account answers the next request and why, the user's
// order, and the exceptions for single models. The router itself gives the
// answers (GET /api/routing/preview). Loaded after models.js.
(function () {
  'use strict';
  var $ = ui.$, escapeHtml = ui.escapeHtml;

  var PROV = { opencode: 'OpenCode Go', commandcode: 'Command Code', 'open-design': 'Open-Design' };
  // How the state of an account in the preview is shown.
  var STATES = {
    next: ['next', 'green'], ready: ['ready', 'green'], over: ['nearly used up', 'amber'], unread: ['quota unknown', 'amber'],
    waiting: ['waiting', 'amber'], off: ['turned off', 'grey'], bad_key: ['key refused', 'red'], no_model: ['no such model', 'grey'], not_used: ['not used', 'grey']
  };

  var model = '';       // the model "Who is next?" answers for
  var preview = null;   // the router's answer for it
  var previewErr = '';

  function routing() { return (state.data && state.data.routing) || {}; }
  function settings() { return (state.data && state.data.settings) || {}; }
  function accounts() {
    var all = (state.data && state.data.accounts) || [];
    var order = routing().order || [];
    var at = function (a) { var i = order.indexOf(a.id); return i < 0 ? order.length : i; };
    return all.slice().sort(function (a, b) { return at(a) - at(b); });
  }
  function accountName(id) {
    var a = state.accountById(id);
    return a ? (a.name || a.id) : 'an account that no longer exists';
  }
  function provName(p) { return PROV[p || 'opencode'] || p; }
  function modelName(id) {
    var m = modelList.find(id);
    return m ? m.name : bareModel(id);
  }

  ui.registerView('routing', function () {
    var asked = /[?&]model=([^&]*)/.exec(location.hash);
    if (asked) {
      model = decodeURIComponent(asked[1]);
      // Used once: a later visit starts with the most used model again.
      history.replaceState(null, '', '#/routing');
    }
    if (!$('#rt-next')) {
      $('#view').innerHTML = '<div class="view-header"><div><h2>Routing</h2>' +
        '<p class="view-sub">Which account answers a request, and what happens when it is out of quota</p></div>' +
        '<div class="view-actions" id="rt-pause"></div></div><div class="rt-page">' +
        '<section class="rt-card" id="rt-next"><h3>' + icon('route', 16) + ' Who is next?</h3>' +
        '<label class="rt-ask"><span>A request for</span> <select class="field-select" id="rt-model"></select></label>' +
        '<div id="rt-answer" aria-live="polite"></div></section>' +
        '<section class="rt-card" id="rt-order"></section>' +
        '<section class="rt-card" id="rt-rules"></section>' +
        '<section class="rt-card" id="rt-limits"></section></div>';
      wire();
    }
    paint();
    modelList.load().then(function () {
      if (!$('#rt-next')) return;
      paint();
      ask();
    });
    if (model) ask();
  });
  // Quotas change while the page is open: ask the router again.
  ui.onLive('routing', function () { ask(); });

  // ask gets the router's answer for the chosen model.
  var asking = 0;
  function ask() {
    if (!model) return;
    var n = ++asking;
    api.get('/api/routing/preview', { query: { model: model }, quiet: true }).then(function (res) {
      if (n !== asking) return;
      preview = res;
      previewErr = '';
      paintAnswer();
    }).catch(function (err) {
      if (n !== asking) return;
      previewErr = ui.errText(err);
      paintAnswer();
    });
  }

  function paint() {
    paintModels();
    paintAnswer();
    ui.patch($('#rt-pause'), pauseHTML());
    ui.patch($('#rt-order'), orderHTML());
    ui.patch($('#rt-rules'), rulesHTML());
    ui.patch($('#rt-limits'), limitsHTML());
    fillSlider();
  }

  // ---- who is next ----
  function paintModels() {
    var all = modelList.all();
    if (!model && all.length) {
      model = all.slice().sort(function (a, b) { return b.requests - a.requests; })[0].id;
    }
    ui.patch($('#rt-model'), modelOptions(model));
  }

  // modelOptions are the choices of a model list, by family.
  function modelOptions(selected) {
    var found = false;
    var html = ((modelList.data && modelList.data.families) || []).map(function (f) {
      return '<optgroup label="' + escapeHtml(f.name) + '">' + f.models.map(function (m) {
        var on = m.id === selected;
        found = found || on;
        return '<option value="' + escapeHtml(m.id) + '"' + (on ? ' selected' : '') + '>' + escapeHtml(m.name) + '</option>';
      }).join('') + '</optgroup>';
    }).join('');
    if (selected && !found) html = '<option value="' + escapeHtml(selected) + '" selected>' + escapeHtml(selected) + '</option>' + html;
    return html;
  }

  function paintAnswer() {
    var box = $('#rt-answer');
    if (!box) return;
    if (previewErr) { ui.patch(box, '<p class="setting-note">Could not ask the router: ' + escapeHtml(previewErr) + '</p>'); return; }
    if (!preview) { ui.patch(box, '<p class="muted">' + (accounts().length ? 'Loading\u2026' : 'Add an account first.') + '</p>'); return; }
    var p = preview;
    var html;
    if (p.paused) html = '<p class="rt-line">Nobody: routing is paused, and requests are refused.</p>';
    else if (p.next) {
      html = '<p class="rt-line">goes to <strong>' + escapeHtml(p.next.accountName) + '</strong> <span class="muted">(' + escapeHtml(provName(p.next.provider)) + ')</span>' +
        (p.because ? ', because ' + escapeHtml(p.because) : '') + '.</p>';
    } else html = '<p class="rt-line">Nobody can serve it now. ' + escapeHtml((p.error && p.error.message) || '') + '</p>';
    var place = function (a) {
      var st = STATES[a.state] || [a.state, 'grey'];
      return '<li class="rt-place' + (a.place ? '' : ' is-out') + '"><span class="rt-num">' + (a.place || '\u2013') + '</span>' +
        '<span class="rt-who"><b>' + escapeHtml(a.name) + '</b> <span class="muted">' + escapeHtml(provName(a.provider)) + '</span></span>' +
        '<span class="badge badge-' + st[1] + '">' + escapeHtml(st[0]) + '</span><span class="rt-why">' + (a.because === st[0] ? '' : escapeHtml(a.because)) + '</span></li>';
    };
    if ((p.accounts || []).length > 1) html += '<ol class="rt-places">' + p.accounts.map(place).join('') + '</ol>';
    html += '<p class="setting-note">This is for a new conversation. A running one stays on its account while that can serve: ' +
      'another account would have to read the whole conversation again.</p>';
    ui.patch(box, html);
  }

  // ---- pause ----
  function pauseHTML() {
    var on = !!routing().paused;
    return '<label class="pause-toggle" title="Refuse all requests until you turn it on again"><span class="pause-label">' + (on ? 'Paused: all requests are refused' : 'Pause') + '</span>' +
      '<span class="switch"><input type="checkbox" data-act="pause" data-f="pause"' + (on ? ' checked' : '') + '><span class="track"></span></span></label>';
  }

  // ---- my order ----
  function orderHTML() {
    var exact = !!settings().exactAccountOrder;
    var first = routing().preferred || '';
    var list = accounts();
    var choice = function (v, title, text) {
      return '<label class="rt-choice"><input type="radio" name="rt-exact" data-f="exact-' + v + '" value="' + v + '"' + (exact === (v === 'exact') ? ' checked' : '') + '>' +
        '<span><b>' + title + '</b><span class="setting-sub">' + text + '</span></span></label>';
    };
    var html = '<h3>' + icon('layers', 16) + ' My order</h3>' +
      choice('soon', 'Use up what expires first (recommended)', 'Your order says which provider goes first. Of a provider\u2019s accounts, the one whose quota resets first is used first, because what is left of it is lost then.') +
      choice('exact', 'Exactly my order', 'Always the first account in the list that has quota.');
    if (!list.length) return html + '<p class="setting-note">You have no account yet. <a href="#/accounts">Add one</a>.</p>';
    return html + '<ol class="rt-list">' + list.map(function (a, i) {
      var id = escapeHtml(a.id);
      var name = escapeHtml(a.name || a.id);
      var isFirst = a.id === first;
      return '<li class="rt-acct' + (a.enabled ? '' : ' is-out') + '" data-id="' + id + '"><span class="rt-num">' + (i + 1) + '</span>' +
        '<span class="rt-who"><b>' + name + '</b> <span class="muted">' + escapeHtml(provName(a.provider)) + (a.enabled ? '' : ', turned off') + '</span></span>' +
        '<button class="btn btn-ghost btn-sm rt-first' + (isFirst ? ' is-on' : '') + '" data-act="first" data-f="first-' + id + '" aria-pressed="' + isFirst + '" title="' +
        (isFirst ? 'Go back to the order' : 'Goes before all others, for every model without an exception') + '">' + icon('star', 13) + ' ' + (isFirst ? 'Used first' : 'Use first') + '</button>' +
        '<button class="icon-btn" data-act="up" data-f="up-' + id + '" aria-label="Move ' + name + ' up"' + (i ? '' : ' disabled') + '>' + icon('chevron-up', 16) + '</button>' +
        '<button class="icon-btn" data-act="down" data-f="down-' + id + '" aria-label="Move ' + name + ' down"' + (i < list.length - 1 ? '' : ' disabled') + '>' + icon('chevron-down', 16) + '</button></li>';
    }).join('') + '</ol>';
  }

  // ---- exceptions ----
  // chainText says what a rule does: "Work, then Home, then your other accounts".
  function chainText(rule) {
    var names = (rule.chain || []).map(accountName);
    return names.join(', then ') + (rule.useOthers ? ', then your other accounts' : '. When these are out, requests wait or stop');
  }
  function ruleTitle(rule) { return rule.model === '*' ? 'All other models' : modelName(rule.model); }

  function rulesHTML() {
    var rules = (routing().rules || []).slice().sort(function (a, b) {
      return (a.model === '*') - (b.model === '*') || (ruleTitle(a) < ruleTitle(b) ? -1 : 1);
    });
    var groups = ((state.data && state.data.groups) || []).filter(function (g) { return g.enabled; });
    var html = '<h3>' + icon('tag', 16) + ' Exceptions for a model <button class="btn btn-secondary btn-sm rt-add" data-act="add" data-f="add">' + icon('plus', 13) + ' Add</button></h3>';
    if (!rules.length && !groups.length) html += '<p class="setting-note">None: every model uses your order. Add one to say which accounts a model uses.</p>';
    rules.forEach(function (r) {
      var id = escapeHtml(r.model);
      var name = escapeHtml(ruleTitle(r));
      html += '<div class="rt-rule" data-model="' + id + '"><span class="rt-who"><b>' + name + '</b><span class="setting-sub">' + escapeHtml(chainText(r)) + '.</span></span>' +
        '<button class="icon-btn" data-act="edit" data-f="edit-' + id + '" aria-label="Change the exception for ' + name + '">' + icon('edit', 16) + '</button>' +
        '<button class="icon-btn" data-act="remove" data-f="remove-' + id + '" aria-label="Remove the exception for ' + name + '">' + icon('trash', 16) + '</button></div>';
    });
    groups.forEach(function (g) {
      var models = (g.models || []).map(modelName);
      html += '<div class="rt-rule"><span class="rt-who"><b>' + (models.length ? escapeHtml(models.join(', ')) : 'All models') + '</b><span class="setting-sub">Group \u201c' +
        escapeHtml(g.name) + '\u201d' + (g.paused ? ' (paused)' : '') + ': ' + escapeHtml((g.accounts || []).map(accountName).join(', ') || 'no accounts') +
        ', then the accounts outside of groups.</span></span><a class="btn btn-ghost btn-sm" href="#/accounts">Open Accounts</a></div>';
    });
    return html;
  }

  // openRule is the dialog for a new or an existing exception.
  function openRule(rule) {
    var st = { model: rule ? rule.model : '', chain: rule ? rule.chain.slice() : [], others: rule ? !!rule.useOthers : true };
    var holder = document.createElement('div');
    holder.className = 'rt-dialog';
    var dlg = ui.openModal(rule ? 'Exception for ' + ruleTitle(rule) : 'New exception', holder, {
      width: '500px',
      actions: [{ label: 'Cancel' }, { label: 'Save', variant: 'btn-primary', onClick: function () { save(); return false; } }]
    });

    function lacks(a) {
      var m = st.model && st.model !== '*' && modelList.find(st.model);
      return !!m && !m.offers.some(function (o) { return o.provider === (a.provider || 'opencode'); });
    }
    // sameModel tells whether an existing rule is the one that is edited here.
    function sameModel(r) {
      if (rule || st.model === '*' || r.model === '*') return r.model === st.model;
      return !!st.model && !!modelList.find(r.model) && modelList.find(r.model) === modelList.find(st.model);
    }
    function draw() {
      // The chosen accounts first, in their order.
      var rows = st.chain.map(function (id) { return state.accountById(id) || { id: id, name: accountName(id), gone: true }; })
        .concat(accounts().filter(function (a) { return st.chain.indexOf(a.id) < 0; }));
      ui.patch(holder,
        (rule ? '' : '<label class="field"><span class="field-label">Model</span><select class="field-select" id="rt-rule-model" data-f="model"><option value="">Choose\u2026</option>' +
          '<option value="*"' + (st.model === '*' ? ' selected' : '') + '>All models without their own exception</option>' + modelOptions(st.model === '*' ? '' : st.model) + '</select></label>') +
        '<div class="field"><span class="field-label">Use these accounts, top first</span><ol class="rt-list">' + rows.map(function (a) {
          var i = st.chain.indexOf(a.id);
          var id = escapeHtml(a.id);
          var note = a.gone ? '' : provName(a.provider) + (a.enabled ? '' : ', turned off') + (lacks(a) ? ', does not have this model' : '');
          return '<li class="rt-acct" data-id="' + id + '"><label class="rt-pick"><input type="checkbox" data-f="pick-' + id + '"' + (i >= 0 ? ' checked' : '') + '>' +
            '<span class="rt-num">' + (i >= 0 ? i + 1 : '') + '</span><span class="rt-who"><b>' + escapeHtml(a.name || a.id) + '</b> <span class="muted">' + escapeHtml(note) + '</span></span></label>' +
            (i >= 0 ? '<button class="icon-btn" data-move="-1" data-f="mup-' + id + '" aria-label="Up"' + (i ? '' : ' disabled') + '>' + icon('chevron-up', 16) + '</button>' +
              '<button class="icon-btn" data-move="1" data-f="mdown-' + id + '" aria-label="Down"' + (i < st.chain.length - 1 ? '' : ' disabled') + '>' + icon('chevron-down', 16) + '</button>' : '') + '</li>';
        }).join('') + '</ol></div>' +
        '<div class="field"><span class="field-label">When these are out of quota</span>' +
        '<label class="rt-choice"><input type="radio" name="rt-others" value="1" data-f="others"' + (st.others ? ' checked' : '') + '><span><b>Use my other accounts</b><span class="setting-sub">The work goes on, in your order.</span></span></label>' +
        '<label class="rt-choice"><input type="radio" name="rt-others" value="0" data-f="stop"' + (st.others ? '' : ' checked') + '><span><b>Stop</b><span class="setting-sub">Only these accounts may serve it. Requests wait for their quota, or are refused.</span></span></label></div>' +
        '<p class="setting-note" aria-live="polite">' + (st.chain.length
          ? escapeHtml((st.model ? ruleTitle(st) : 'This model') + ': ' + chainText({ chain: st.chain, useOthers: st.others })) + '.'
          : 'Choose at least one account.') +
          (!rule && (routing().rules || []).some(sameModel) ? ' This replaces the exception it has now.' : '') + '</p>');
    }
    holder.addEventListener('change', function (e) {
      var t = e.target;
      if (t.id === 'rt-rule-model') st.model = t.value;
      else if (t.name === 'rt-others') st.others = t.value === '1';
      else {
        var id = t.closest('li').getAttribute('data-id');
        st.chain = st.chain.filter(function (x) { return x !== id; });
        if (t.checked) st.chain.push(id);
      }
      draw();
    });
    holder.addEventListener('click', function (e) {
      var b = e.target.closest('[data-move]');
      if (!b) return;
      st.chain = moved(st.chain, b.closest('li').getAttribute('data-id'), Number(b.getAttribute('data-move')));
      draw();
    });
    function save() {
      if (!st.model) { ui.toast('Choose a model', 'error'); return; }
      if (!st.chain.length) { ui.toast('Choose at least one account', 'error'); return; }
      var next = (routing().rules || []).filter(function (r) { return !sameModel(r); });
      // Without the provider in front, the exception counts for every name of the model.
      next.push({ model: rule || st.model === '*' ? st.model : bareModel(st.model), chain: st.chain, useOthers: st.others });
      saveRules(next, 'Saved').then(dlg.close, function () {});
    }
    draw();
  }

  // moved gives the list with one entry moved up (-1) or down (1).
  function moved(ids, id, step) {
    var out = ids.slice();
    var i = out.indexOf(id);
    var j = i + step;
    if (i < 0 || j < 0 || j >= out.length) return out;
    out[i] = out[j];
    out[j] = id;
    return out;
  }

  // ---- when quota runs low ----
  function limitsHTML() {
    var s = settings();
    var pct = Math.round((s.switchThreshold != null ? s.switchThreshold : 0.8) * 100);
    var wait = typeof s.quotaWaitHours === 'number' ? s.quotaWaitHours : 12;
    return '<h3>' + icon('refresh', 16) + ' When quota runs low</h3>' +
      '<div class="slider-row"><div class="slider-head"><label class="th-label" for="rt-threshold">Change to another account at</label><span class="th-value" id="rt-threshold-val">' + pct + '%</span></div>' +
      '<input type="range" class="range" id="rt-threshold" data-f="threshold" min="0.50" max="1.00" step="0.01" value="' + pct / 100 + '"></div>' +
      '<p class="setting-note">Once one of its limits (5 hours, week or month) is used up to this point, an account gets no new conversations. It is used again when no other account is left.</p>' +
      '<div class="setting-row"><div class="setting-label">Other providers may help out<span class="setting-sub">For a model name that starts with a provider, such as commandcode/\u2026: when none of its accounts can serve, another provider that has the model answers.</span></div>' +
      '<div class="setting-control"><span class="switch"><input type="checkbox" data-act="cross" data-f="cross" aria-label="Other providers may help out"' + (s.crossProviderFailover ? ' checked' : '') + '><span class="track"></span></span></div></div>' +
      '<div class="setting-row"><div class="setting-label">When all accounts are out of quota<span class="setting-sub">opencode\u2019s reply waits until the first account is back, shows when, and then continues by itself. A longer wait is answered at once with the reset time.</span></div>' +
      '<div class="setting-control"><div class="select-wrap"><select class="field-select" id="rt-wait" data-f="wait">' + ui.quotaWaitOptions(wait) + '</select></div></div></div>';
  }
  function fillSlider() {
    var r = $('#rt-threshold');
    if (r) r.style.setProperty('--range-pct', ((parseFloat(r.value) - 0.5) / 0.5 * 100) + '%');
  }

  // ---- saving ----
  // after tells what was saved and shows the new answer; a failed save draws
  // the page as it was.
  function after(promise, done) {
    return promise.then(function () {
      if (done) ui.toast(done, 'success');
      return state.refresh();
    }).then(function () { paint(); ask(); }, function (err) {
      ui.toast('Not saved: ' + ui.errText(err), 'error');
      ['#rt-order', '#rt-limits', '#rt-pause'].forEach(function (sel) { var el = $(sel); if (el) el.__html = null; });
      paint();
      throw err;
    });
  }
  function saveRules(rules, done) { return after(api.put('/api/routing', { rules: rules, preferred: routing().preferred || '' }), done); }
  function saveSetting(change, done) { return after(api.put('/api/settings', change), done); }
  var ignore = function () {}; // the failure was shown

  function wire() {
    var view = $('.rt-page');
    $('#rt-pause').addEventListener('change', function (e) {
      after(api.post(e.target.checked ? '/api/actions/pause' : '/api/actions/resume'), e.target.checked ? 'Paused' : 'Requests are served again').catch(ignore);
    });
    view.addEventListener('input', function (e) {
      if (e.target.id !== 'rt-threshold') return;
      $('#rt-threshold-val').textContent = Math.round(e.target.value * 100) + '%';
      fillSlider();
    });
    view.addEventListener('change', function (e) {
      var t = e.target;
      if (t.id === 'rt-model') { model = t.value; ask(); }
      else if (t.name === 'rt-exact') saveSetting({ exactAccountOrder: t.value === 'exact' }, 'Saved').catch(ignore);
      else if (t.id === 'rt-threshold') saveSetting({ switchThreshold: parseFloat(t.value) }, 'Saved').catch(ignore);
      else if (t.id === 'rt-wait') saveSetting({ quotaWaitHours: parseInt(t.value, 10) }, 'Saved').catch(ignore);
      else if (t.getAttribute('data-act') === 'cross') saveSetting({ crossProviderFailover: t.checked }, 'Saved').catch(ignore);
    });
    view.addEventListener('click', function (e) {
      var b = e.target.closest('button[data-act]');
      if (!b) return;
      var acct = b.closest('.rt-acct');
      var id = acct && acct.getAttribute('data-id');
      var row = b.closest('.rt-rule');
      var rule = row && (routing().rules || []).filter(function (r) { return r.model === row.getAttribute('data-model'); })[0];
      var ids = accounts().map(function (a) { return a.id; });
      switch (b.getAttribute('data-act')) {
        case 'up': after(api.put('/api/accounts/order', { order: moved(ids, id, -1) })).catch(ignore); break;
        case 'down': after(api.put('/api/accounts/order', { order: moved(ids, id, 1) })).catch(ignore); break;
        case 'first':
          var clear = routing().preferred === id;
          after(api.put('/api/routing', { rules: routing().rules || [], preferred: clear ? '' : id }), clear ? 'Back to your order' : accountName(id) + ' is used first').catch(ignore);
          break;
        case 'add': openRule(null); break;
        case 'edit': openRule(rule); break;
        case 'remove':
          ui.confirm(ruleTitle(rule) + ' then uses your order, like every other model.', { title: 'Remove this exception?', confirmLabel: 'Remove' }).then(function (ok) {
            if (ok) saveRules(routing().rules.filter(function (r) { return r.model !== rule.model; }), 'Removed').catch(ignore);
          });
          break;
      }
    });
  }
})();
