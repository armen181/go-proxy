// The Versions card in Settings: a newer GoProxy release, and the health of
// GoProxys on other computers (GET /api/about). Loaded after app.js.
(function () {
  'use strict';
  var $ = ui.$, escapeHtml = ui.escapeHtml;

  // newest is known after the first answer; app.js shows it in the top bar.
  var about = window.about = { newest: '', asked: false, load: load, wire: wire };

  function load() {
    return api.get('/api/about', { quiet: true }).then(function (d) {
      about.newest = d.newest || '';
      return d;
    });
  }

  // "26h3m0s" -> "26 h"; minutes only count below one hour.
  function uptime(s) {
    var m = /^(?:(\d+)h)?(?:(\d+)m)?/.exec(s || '');
    var h = +(m[1] || 0);
    return h >= 48 ? Math.floor(h / 24) + ' days' : h ? h + ' h' : (m[2] || 0) + ' min';
  }

  function otherRow(o, i) {
    var facts = o.online
      ? ['Version ' + o.version, (o.accounts || 0) + (o.accounts === 1 ? ' account' : ' accounts') + ' ready', 'running for ' + uptime(o.uptime)].join(' · ')
      : o.error.charAt(0).toUpperCase() + o.error.slice(1);
    return '<div class="check-row check-' + (o.online ? 'ok' : 'error') + '">' + icon(o.online ? 'check' : 'alert', 15) +
      '<div class="setting-label"><span class="sr-only">' + (o.online ? 'Online: ' : 'Problem: ') + '</span>' + escapeHtml(o.name) +
      '<span class="setting-sub">' + escapeHtml(facts) + '</span><span class="setting-sub mono">' + escapeHtml(o.address) + '</span></div>' +
      '<button class="icon-btn" data-about-remove="' + i + '" title="Remove" aria-label="Remove ' + escapeHtml(o.name) + '">' + icon('trash', 14) + '</button></div>';
  }

  function draw(d) {
    var others = d.others || [];
    return '<div class="dl-row"><span class="dl-label">This GoProxy</span><span class="dl-value mono">' + escapeHtml(d.version) + '</span></div>' +
      (d.newest ? '<div class="about-new">' + icon('download', 15) + '<div class="setting-label">Version ' + escapeHtml(d.newest) + ' is available' +
        '<span class="setting-sub">GoProxy never installs it by itself.</span></div>' +
        '<a class="btn btn-secondary btn-sm" href="' + escapeHtml(d.newestUrl) + '" target="_blank" rel="noopener noreferrer">What is new</a></div>' : '') +
      '<h4 class="about-h">Other GoProxys on your network</h4>' +
      (others.length ? others.map(otherRow).join('')
        : '<p class="setting-note">See here if a GoProxy on another computer runs, for example one on an Orange Pi. It is only read, and gets no key.</p>') +
      '<form class="about-add" id="about-add"><label>Name <input class="field-input" name="name" maxlength="40" required placeholder="Orange Pi" autocomplete="off"></label>' +
      '<label>Address <input class="field-input mono" name="address" required placeholder="192.168.1.20:4880" autocomplete="off" spellcheck="false"></label>' +
      '<button class="btn btn-secondary btn-sm" type="submit">Add</button></form>';
  }

  // wire fills the card. value sets the short text of the closed card (phone).
  function wire(value) {
    var box = $('#set-about');
    if (!box) return;
    var others = [];
    function show() {
      return load().then(function (d) {
        others = d.others || [];
        box.innerHTML = draw(d);
        var down = others.filter(function (o) { return !o.online; }).length;
        value(d.newest ? d.newest + ' available' : down ? down + ' not reachable' : d.version);
      }).catch(function () { box.innerHTML = '<p class="setting-note">GoProxy did not answer. Open Settings again.</p>'; });
    }
    function save(list, done) {
      return api.put('/api/settings', { otherGoProxies: list.map(function (o) { return { name: o.name, address: o.address }; }) })
        .then(function () { ui.toast(done, 'success'); return show(); });
    }
    box.addEventListener('submit', function (e) {
      e.preventDefault();
      var f = e.target, btn = f.querySelector('button');
      var address = f.address.value.trim().replace(/^https?:\/\//, '').replace(/\/+$/, '');
      if (!/:\d+$/.test(address)) address += ':4880';
      btn.disabled = true;
      save(others.concat({ name: f.elements.name.value.trim(), address: address }), 'Added').catch(function (err) {
        btn.disabled = false;
        ui.toast('Not added: ' + ui.errText(err), 'error');
      });
    });
    box.addEventListener('click', function (e) {
      var b = e.target.closest('[data-about-remove]');
      if (!b) return;
      b.disabled = true;
      var i = +b.getAttribute('data-about-remove');
      save(others.filter(function (_, n) { return n !== i; }), 'Removed').catch(function (err) {
        b.disabled = false;
        ui.toast('Not removed: ' + ui.errText(err), 'error');
      });
    });
    show();
  }
})();
