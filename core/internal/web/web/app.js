// Placeholder for the phase 2 web app. Once the real UI lands this file will
// grow into the SPA entry point; for now it proves same-origin + auth wiring.
(function () {
  'use strict';

  var output = document.getElementById('output');
  var btn = document.getElementById('fetch-state');
  var session = localStorage.getItem('goproxy.session') || '';

  function log(msg) {
    var line = document.createTextNode(msg + '\n');
    output.appendChild(line);
    output.scrollTop = output.scrollHeight;
  }

  function request(path) {
    var headers = {};
    if (session) {
      headers.Authorization = 'Bearer ' + session;
    }
    return fetch(path, { headers: headers });
  }

  btn.addEventListener('click', function () {
    request('/api/state').then(function (res) {
      return res.text().then(function (text) {
        log('GET /api/state -> ' + res.status + ' ' + res.statusText);
        log(text.slice(0, 400));
      });
    }).catch(function (err) {
      log('GET /api/state -> error: ' + err);
    });
  });

  // On load: prove same-origin + auth wiring (401 without a session, 200 with).
  request('/api/state').then(function (res) {
    if (res.status === 401) {
      log('on load: /api/state -> 401 (no session; auth wiring works)');
    } else if (res.ok) {
      log('on load: /api/state -> 200 (authorized)');
    } else {
      log('on load: /api/state -> ' + res.status);
    }
  }).catch(function (err) {
    log('on load: /api/state -> error: ' + err);
  });
})();
