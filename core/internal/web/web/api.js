// GoProxy web UI — fetch wrapper (Bearer session) + SSE EventSource.
// Every /api/* call carries the session; 401 globally re-logs-in, network
// failures surface the "core unreachable" state without dropping last data.
(function () {
  'use strict';

  var SESSION_KEY = 'goproxy.session';

  var api = {
    // session helpers (single source of truth for localStorage)
    getSession: function () { return localStorage.getItem(SESSION_KEY) || ''; },
    setSession: function (tok) { localStorage.setItem(SESSION_KEY, tok); },
    clearSession: function () { localStorage.removeItem(SESSION_KEY); }
  };

  // onUnauthorized is wired by app.js at boot; onUnreachable too.
  api.onUnauthorized = function () {};
  api.onUnreachable = function () {};

  function session() { return api.getSession(); }

  // buildURL appends a query string.
  function buildURL(path, query) {
    if (!query) return path;
    var qs = Object.keys(query)
      .filter(function (k) { return query[k] !== undefined && query[k] !== null && query[k] !== ''; })
      .map(function (k) { return encodeURIComponent(k) + '=' + encodeURIComponent(query[k]); })
      .join('&');
    return qs ? path + '?' + qs : path;
  }

  function request(method, path, body, query, opts) {
    var url = buildURL(path, query);
    var init = {
      method: method,
      headers: {}
    };
    var tok = session();
    if (tok) init.headers['Authorization'] = 'Bearer ' + tok;
    if (body !== undefined && body !== null) {
      if (typeof body === 'string') {
        init.body = body;
      } else {
        init.headers['Content-Type'] = 'application/json';
        init.body = JSON.stringify(body);
      }
    }
    return fetch(url, init).then(function (res) {
      if (res.status === 401) {
        // Login/logout handle their own 401s; the global handler is for
        // authenticated calls whose session expired mid-session.
        if (!opts || !opts.quiet) api.onUnauthorized();
        var e401 = new Error('unauthorized');
        e401.status = 401; // lets the catch below distinguish auth errors
        throw e401;
      }
      // Try JSON; fall back to raw text for non-JSON responses.
      return res.text().then(function (text) {
        var data = null;
        if (text) {
          try { data = JSON.parse(text); } catch (e) { data = text; }
        }
        if (!res.ok) {
          var err = new Error('request failed: ' + res.status);
          err.status = res.status;
          err.data = data;
          throw err;
        }
        return data;
      });
    }).catch(function (err) {
      if (err && err.status === 401) throw err; // already handled
      if (!opts || !opts.quiet) {
        if (!err || !err.status) api.onUnreachable();
      }
      throw err;
    });
  }

  // probeSession checks the current session server-side. Resolves true/false;
  // a network failure resolves false with unreachable=true so callers can tell
  // "core down" from "token dead".
  api.probeSession = function () {
    var tok = session();
    if (!tok) return Promise.resolve({ valid: false, unreachable: false });
    return fetch('/api/auth/session', { headers: { 'Authorization': 'Bearer ' + tok } })
      .then(function (res) {
        if (res.status === 401) return { valid: false, unreachable: false };
        return res.json().then(function (j) { return { valid: !!(j && j.valid), unreachable: false }; })
          .catch(function () { return { valid: false, unreachable: false }; });
      })
      .catch(function () { return { valid: false, unreachable: true }; });
  };

  api.get = function (path, opts) {
    return request('GET', path, undefined, opts && opts.query, opts);
  };
  api.post = function (path, body, opts) {
    return request('POST', path, body || {}, opts && opts.query, opts);
  };
  api.put = function (path, body, opts) {
    return request('PUT', path, body || {}, opts && opts.query, opts);
  };
  api.patch = function (path, body, opts) {
    return request('PATCH', path, body || {}, opts && opts.query, opts);
  };
  api.del = function (path, opts) {
    return request('DELETE', path, undefined, opts && opts.query, opts);
  };

  // text(path) — raw response text (metrics etc.).
  api.text = function (path, opts) {
    var url = buildURL(path, opts && opts.query);
    var init = { headers: {} };
    var tok = session();
    if (tok) init.headers['Authorization'] = 'Bearer ' + tok;
    return fetch(url, init).then(function (res) {
      if (res.status === 401) {
        api.onUnauthorized();
        var e401 = new Error('unauthorized');
        e401.status = 401;
        throw e401;
      }
      return res.text();
    }).catch(function (err) {
      if (err && err.status === 401) throw err;
      if (!err || !err.status) api.onUnreachable();
      throw err;
    });
  };

  // sse — EventSource can't set headers, so the session rides in ?token=.
  // Auto-reconnect is built into EventSource; readyState changes are what
  // the live pill reflects.
  api.sse = {
    connect: function (path, onEvent, onStateChange) {
      var tok = session();
      if (!tok) return null;
      var url = buildURL(path, { token: tok });
      var es = new EventSource(url);
      es.onopen = function () {
        if (onStateChange) onStateChange(es.readyState);
      };
      es.onerror = function () {
        if (onStateChange) onStateChange(es.readyState);
      };
      es.onmessage = function (e) {
        if (onEvent) onEvent('message', e.data);
      };
      // event: <name> frames are delivered to addEventListener handlers.
      if (onEvent) {
        es.addEventListener('state', function (e) { onEvent('state', e.data); });
        es.addEventListener('request.done', function (e) { onEvent('request.done', e.data); });
        es.addEventListener('quota.updated', function (e) { onEvent('quota.updated', e.data); });
        es.addEventListener('account.state', function (e) { onEvent('account.state', e.data); });
        es.addEventListener('route.changed', function (e) { onEvent('route.changed', e.data); });
        es.addEventListener('config.changed', function (e) { onEvent('config.changed', e.data); });
        es.addEventListener('models.refreshed', function (e) { onEvent('models.refreshed', e.data); });
        es.addEventListener('all.limited', function (e) { onEvent('all.limited', e.data); });
        es.addEventListener('cache.blocked', function (e) { onEvent('cache.blocked', e.data); });
      }
      return es;
    }
  };

  window.api = api;
})();
