// GoProxy web UI — fetch wrapper (Bearer session) + SSE EventSource (ticket).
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
  // Called when an API call comes back 403 "password change required" (the
  // session was created with a first-run or default password).
  api.onPasswordChangeRequired = function () {};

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
      if (typeof body === 'string' || body instanceof FormData) {
        init.body = body; // for a form the browser sets the content type
      } else {
        init.headers['Content-Type'] = 'application/json';
        init.body = JSON.stringify(body);
      }
    }
    return fetch(url, init).then(function (res) {
      if (res.status === 401) {
        // Login/logout handle their own 401s; the global handler is for
        // authenticated calls whose session expired mid-session. The body is
        // kept on the error: some 401s explain what is missing (for example
        // "password required" before a re-check).
        return res.text().then(function (text) {
          var body401 = null;
          if (text) { try { body401 = JSON.parse(text); } catch (e) { body401 = null; } }
          if (!opts || !opts.quiet) api.onUnauthorized();
          var e401 = new Error('unauthorized');
          e401.status = 401; // lets the catch below distinguish auth errors
          e401.data = body401;
          throw e401;
        });
      }
      // Try JSON; fall back to raw text for non-JSON responses.
      return res.text().then(function (text) {
        var data = null;
        if (text) {
          try { data = JSON.parse(text); } catch (e) { data = text; }
        }
        if (res.status === 403 && data && data.error === 'password change required') {
          api.onPasswordChangeRequired();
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

  // sse — EventSource cannot set headers, so the stream is opened with a
  // single-use ticket (POST /api/auth/sse-ticket, 60 s lifetime) in ?ticket=.
  // The browser re-uses the URL when it auto-reconnects, and a ticket works
  // once, so a stream that ends CLOSED (its reconnect was refused) gets a
  // fresh ticket here. The returned handle has close() and a readyState-like
  // getter, which state.js uses in place of a raw EventSource.
  api.sse = {
    connect: function (path, onEvent, onStateChange) {
      if (!session()) return null;
      var closed = false;
      var es = null;
      var timer = null;
      var names = ['state', 'request.done', 'quota.updated', 'account.state', 'route.changed',
        'config.changed', 'models.refreshed', 'all.limited', 'cache.blocked', 'opencode.signin.pending', 'machine.updated', 'machine.job', 'group.changed', 'request.active', 'session.waiting', 'notification'];

      function schedule(ms) {
        if (closed) return;
        if (timer) clearTimeout(timer);
        timer = setTimeout(open, ms);
      }

      function wire(src) {
        src.onopen = function () {
          if (onStateChange) onStateChange(src.readyState);
        };
        src.onerror = function () {
          if (onStateChange) onStateChange(src.readyState);
          if (src.readyState === EventSource.CLOSED && !closed) {
            // Refused (expired or used ticket): mint a new one.
            src.close();
            es = null;
            schedule(1000);
          }
        };
        src.onmessage = function (e) {
          if (onEvent) onEvent('message', e.data);
        };
        names.forEach(function (name) {
          src.addEventListener(name, function (e) { if (onEvent) onEvent(name, e.data); });
        });
      }

      function open() {
        if (closed) return;
        api.post('/api/auth/sse-ticket', {}, { quiet: true }).then(function (res) {
          if (closed) return;
          if (!res || !res.ticket) throw new Error('no stream ticket');
          es = new EventSource(buildURL(path, { ticket: res.ticket }));
          wire(es);
        }).catch(function () {
          if (closed) return;
          if (onStateChange) onStateChange(EventSource.CLOSED);
          schedule(3000);
        });
      }

      open();
      return {
        close: function () {
          closed = true;
          if (timer) clearTimeout(timer);
          if (es) es.close();
          es = null;
        },
        get readyState() {
          return es ? es.readyState : EventSource.CONNECTING;
        }
      };
    }
  };

  window.api = api;
})();
