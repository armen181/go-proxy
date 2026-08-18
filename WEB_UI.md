# GoProxy — Web UI (Flutter web served by the Go daemon): Deep Investigation

> How to turn the GoProxy desktop app into a **browser web UI served by the
> Go daemon** as a single binary, what breaks, and the recommended path.
> Companion to FEATURES.md / IMPLEMENTATION_PLAN.md.

---

## 1. The goal

Today: `goproxy_app` (Flutter desktop) spawns `goproxyd` (Go core) as a
sidecar and talks to it over `127.0.0.1:4881`.

Target: `goproxyd` (Go core) also **serves a static Flutter-web build** on its
admin port. Open the browser to `http://127.0.0.1:4881/` → the UI loads.
Same origin (daemon serves both the web app and `/api/*`), so:

- No CORS needed (same-origin requests bypass CORS).
- One process, one port, one binary.
- UI RAM is temporary (released when the tab closes); the daemon stays ~14 MB.

---

## 2. Flutter web build output

`flutter build web` → `build/web/` (release: minified + tree-shaken):

| File/dir | Purpose | Size (typical release) |
|---|---|---|
| `index.html` | bootstrap page | ~1 KB |
| `flutter_bootstrap.js` | entry loader | ~10 KB |
| `main.dart.js` | compiled app (dart2js) | 1.5–3 MB |
| `assets/` | `AssetManifest.json`, fonts, app assets | 1–2 MB |
| `canvaskit/` | CanvasKit renderer: `canvaskit.js` + `canvaskit.wasm` | ~2 MB |

Optional `--wasm` → `main.dart.wasm` + `main.dart.mjs`.

**MIME types:** Go's `http.FileServer` sets correct types out of the box
(`.js` → `text/javascript`, `.wasm` → `application/wasm`, `.html`, fonts, …).

**Cache headers** (Flutter official guidance):
- Assets (images/fonts/svg/css): `Cache-Control: max-age=3600`
- Scripts (`mjs|js|wasm|json`): `max-age=0` (so no stale code after deploy)
- `index.html`: `no-cache`

---

## 3. Serving from Go with `embed`

```go
//go:embed all:web
var webFS embed.FS

func spaHandler() http.Handler {
	sub, _ := fs.Sub(webFS, "web")
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(sub, p); err == nil {
			fileServer.ServeHTTP(w, r) // real file → correct MIME
			return
		}
		// SPA fallback: unknown route → index.html (Flutter router)
		index, _ := fs.ReadFile(sub, "index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(index)
	})
}
```

Key points:
- `//go:embed all:web` (the `all:` prefix includes dotfiles — safest for a
  build dir).
- `fs.Sub` strips the `build/` prefix.
- The SPA fallback must only serve `index.html` for paths that **don't
  resolve to a real file** — otherwise real assets get served as `text/html`
  (the classic "Failed to load module script… MIME type text/html" bug).
- `http.FileServer` **streams** embedded files (32 KB buffers) — heap impact
  is negligible per request. The cost is the **binary grows by the build
  size (~5–10 MB)** — the price of single-binary.
- **Gzip is NOT automatic** — `main.dart.js`/`canvaskit.wasm` (~2 MB each)
  transfer uncompressed unless you add a gzip middleware (worth it).

---

## 4. What breaks on Flutter web (and the fix)

Flutter's web FAQ: **"Can I use dart:io with a web app? No."** Browser apps
can't spawn processes, access the filesystem, or set arbitrary headers.

| Current GoProxy feature | On web | Fix |
|---|---|---|
| **Sidecar spawn** (`SidecarManager` → `Process.start`) | ❌ broken | Daemon runs standalone; the web UI connects to it. No spawn. |
| **Instance lock** (`instance_lock.dart` uses `dart:io` File) | ❌ broken | Drop it for web (single daemon anyway). |
| **Tray** (`tray_manager`) | ❌ broken | Move tray to the **Go daemon** (getlantern/systray, ~+10 MB, needs GTK) — or drop it. |
| **window_manager** | ❌ broken | Drop (browser owns the window). |
| **flutter_local_notifications** | ❌ broken | Use the **Web Notifications API** instead. |
| **REST (Dio)** | ✅ works | Same-origin, no CORS. |
| **SSE (`/api/events`)** | ✅ works | See §5 — use `?token=` (EventSource can't set headers). |
| **Chart popup, stats, users, settings UI** | ✅ works | Reuse as-is. |

---

## 5. SSE from a browser

`EventSource` (MDN):
- Persistent `text/event-stream`, unidirectional, auto-reconnects.
- **Cannot set request headers** — `Authorization: Bearer X` is impossible.
- The GoProxy admin API already accepts `?token=` in the query string
  (`admin.go` reads `r.URL.Query().Get("token")` first) → **works with zero
  server changes**: `new EventSource('/api/events?token=' + token)`.
- The existing SSE handler is already browser-correct: `text/event-stream`,
  `no-cache`, `keep-alive`, `X-Accel-Buffering: no`, 15s `: keepalive`.
- HTTP/1.1 caps SSE at 6 connections per browser+domain — fine for one tab.

---

## 6. Auth / CORS / CSRF

- **Same-origin (recommended):** daemon serves both the web app and `/api/*`
  on one port → **no CORS headers needed at all**.
- **Different-origin (dev):** if the app is served elsewhere, Go must send
  `Access-Control-Allow-Origin`, `-Headers` (Authorization, Content-Type),
  `-Methods` (GET/POST/PUT/DELETE/OPTIONS) and handle `OPTIONS` preflight.
- **CSRF:** the admin API is bearer-token gated (token never in a cookie, not
  readable by a malicious page). Residual risk: a malicious webpage opening
  `http://127.0.0.1:4881/...` — mitigate by rejecting requests whose
  `Origin` header isn't the loopback origin (browsers send `Origin` on
  cross-origin POSTs). The token check already blocks it.

---

## 7. Memory implications

| | Desktop app (current) | Daemon serving web |
|---|---|---|
| Daemon RSS | ~14 MB | ~16 MB (+2 for static serving + tray if moved) |
| UI RAM | 316 MB persistent process | 150–300 MB in browser tab, **released on tab close** |
| Binary size | core ~10 MB | +5–10 MB (embedded web build) |
| Per-request heap | — | negligible (streamed, 32 KB buffers) |

**Daemon stays RAM-lean; the UI becomes on-demand.**

---

## 8. Recommended implementation path

1. **Add web support to the Flutter app**
   - `flutter create --platforms=web .` (adds `web/`).
   - Gate the desktop-only code with `if (!kIsWeb)`: `SidecarManager`,
     `instance_lock`, `tray_controller`, `notifications`, `main.dart` shell.
   - Add a web entrypoint that connects to the daemon (token from a query
     param or a settings prompt; no stdin handoff).
2. **Daemon serves the static build**
   - `//go:embed all:web` + `spaHandler` (sketch in §3) on the admin port.
   - Gzip middleware for `main.dart.js` / `canvaskit.wasm`.
   - Cache headers per §2.
3. **SSE auth via `?token=`** — already supported; verify with a browser.
4. **(Optional) Tray in the daemon** — `getlantern/systray` (+~10 MB, GTK
   dependency, needs a display) if you want the tray back without the desktop
   app.
5. **Keep the desktop app** as an alternative target (both can coexist —
   same admin API).

---

## 9. Open questions / decisions

- **Keep the desktop app too?** (Recommended: yes — same API, both UIs work.)
- **Tray: drop it, or move to the daemon?** Moving to Go adds GTK + ~10 MB
  and breaks headless mode.
- **Notifications:** Web Notifications API (simple) vs none.
- **Auth for the web UI:** where does the browser get the admin token?
  Options: user enters it on first load (stored in localStorage), or the
  daemon serves the UI on a separate loopback port that trusts same-origin.
- **Gzip middleware:** worth it (saves ~4 MB per load on js+wasm).

---

*Research sources: Go embed docs, Flutter web build/FAQ docs, MDN EventSource,
go-embed-spa walkthroughs.*
