// Package web serves the embedded GoProxy web UI (SPA) on the admin port.
//
// The SPA handler serves real files from the embedded tree (with type-based
// cache headers) and falls back to index.html for unknown paths so client-side
// routing works. The Gzip middleware compresses compressible responses when
// the client asks for it, caching the compressed bytes per path so repeated
// requests are served straight from memory.
package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

//go:embed all:web
var webFS embed.FS

// Version is the build version (scripts/version.sh), set by the daemon. It is
// part of the cache-busting suffix (see assetVersion). When empty, no ?v= suffix is injected and
// the server's max-age=0 (js) / 3600 (css) headers apply.
var Version string

// assetVersion returns the cache-busting suffix for asset URLs (without the
// leading "?v=" — callers append it to the full query string). It is the build
// Version plus a hash of the embedded files: a rebuilt binary gets new asset
// URLs whenever the UI files change, even when Version did not change (a
// release build from a tag). Empty when Version is empty.
func assetVersion() string {
	if Version == "" {
		return ""
	}
	return Version + "." + embeddedHash()
}

var (
	embeddedHashOnce sync.Once
	embeddedHashVal  string
)

// embeddedHash is a short SHA-256 over the embedded web files (names and bytes).
func embeddedHash() string {
	embeddedHashOnce.Do(func() {
		h := sha256.New()
		_ = fs.WalkDir(webFS, "web", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, rerr := webFS.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			h.Write([]byte(p))
			h.Write([]byte{0})
			h.Write(b)
			h.Write([]byte{0})
			return nil
		})
		embeddedHashVal = hex.EncodeToString(h.Sum(nil))[:12]
	})
	return embeddedHashVal
}

// Handler returns the SPA handler for the embedded app.
func Handler() http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		// Cannot happen: the embed includes the "web" directory.
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	// Versioned index: read once, inject ?v= into asset URLs, serve the
	// rewritten copy on the SPA fallback path.
	ver := assetVersion()
	var indexPlain []byte
	if indexPlain, err = fs.ReadFile(sub, "index.html"); err != nil {
		panic(err)
	}
	indexServed := indexPlain
	if ver != "" {
		indexServed = injectAssetVersion(indexPlain, "?v="+ver)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Security headers on every UI response: no inline code, no framing
		// (clickjacking), no MIME sniffing, same-origin referrers only. The
		// UI loads only same-origin assets (styles.css / app.js) plus a data:
		// favicon, so a strict CSP applies.
		h := w.Header()
		h.Set("Content-Security-Policy",
			"default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; "+
				"connect-src 'self'; frame-ancestors 'none'; base-uri 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")

		// Path cleaning: trim the leading slash, clean, and map "" → index.
		name := path.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if name == "." || name == "" {
			name = "index.html"
		}
		// Guard against path traversal: a cleaned path that still starts with
		// ".." (or contains a "/../" segment) tried to escape the embed root.
		// ServeMux cleans "/../x" to "/x" before we ever see it, so this
		// catches the remaining raw forms (e.g. %2e%2e%2f).
		if strings.HasPrefix(name, "..") || strings.Contains(name, "/../") {
			http.NotFound(w, r)
			return
		}

		// Real file? Serve it with its natural MIME type and a type-based
		// cache policy. The existence check comes FIRST so the SPA fallback
		// below never mislabels a real file as text/html. The index page is
		// special-cased: it is served from indexServed (the cache-busted copy
		// when web.Version is set) so a rebuilt binary invalidates the
		// browser's cached styles/scripts.
		if name == "index.html" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = w.Write(indexServed)
			return
		}
		if info, err := fs.Stat(sub, name); err == nil && !info.IsDir() {
			w.Header().Set("Cache-Control", cacheControl(name))
			if path.Ext(name) == ".webmanifest" {
				// The W3C manifest type; net/http's built-in table does not know it.
				w.Header().Set("Content-Type", "application/manifest+json")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		// SPA fallback: serve index.html. The index page is revalidated
		// (no-cache) so a new app build is picked up; the client's own
		// localStorage session survives navigation.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(indexServed)
	})
}

// injectAssetVersion appends ver (a full query suffix like "?v=abc123") to the
// <link>/<script> asset URLs in index.html so a new build busts the browser
// cache. Only same-origin asset URLs (leading "/") are versioned: data: URIs,
// hash nav links (#/…) and already-versioned URLs are left alone.
func injectAssetVersion(index []byte, ver string) []byte {
	src := string(index)
	replace := func(attr string) {
		needle := attr + `="/`
		pos := 0
		for {
			idx := strings.Index(src[pos:], needle)
			if idx < 0 {
				return
			}
			idx += pos
			rest := src[idx+len(needle):]
			end := strings.IndexByte(rest, '"')
			if end < 0 {
				return
			}
			asset := rest[:end]
			// Skip data: URIs, hash links and already-versioned assets.
			if strings.HasPrefix(asset, "data:") || strings.HasPrefix(asset, "#") ||
				strings.Contains(asset, "?v=") {
				pos = idx + len(needle) + end
				continue
			}
			replacement := needle + asset + ver
			src = src[:idx] + replacement + src[idx+len(needle)+end:]
			pos = idx + len(replacement)
		}
	}
	replace("href")
	replace("src")
	return []byte(src)
}

// cacheControl maps a file name to its Cache-Control header. Assets are
// revalidated on every load (max-age=0): the UI is a local dashboard, and a
// cached stylesheet/script after an update is exactly the "why do I still see
// the old UI" failure this avoids.
func cacheControl(name string) string {
	switch path.Ext(name) {
	case ".js", ".wasm", ".json", ".webmanifest", ".css", ".svg", ".png", ".jpg", ".jpeg", ".woff2", ".ttf":
		return "max-age=0"
	default:
		return "no-cache"
	}
}

// gzipExtensions are the request-path extensions worth compressing.
var gzipExtensions = map[string]bool{
	".js": true, ".wasm": true, ".json": true, ".html": true,
	".css": true, ".svg": true, ".map": true,
}

// gzipContentTypes are the response content types worth compressing.
var gzipContentTypes = []string{
	"text/javascript", "application/javascript", "application/wasm",
	"application/json", "text/html", "text/css", "image/svg+xml",
}

// cachedResponse is one fully-compressed response body plus the headers that
// must accompany it. Because the embed is static, entries are never
// invalidated.
type cachedResponse struct {
	body   []byte
	header http.Header // all of them: the security headers must be on every load
}

// gzipCache holds pre-compressed responses keyed by the request path. The
// SPA fallback serves index.html for ANY unknown path, and the cache key is
// the raw request path — without a bound an attacker could loop random paths
// with Accept-Encoding: gzip and grow this map without limit. Entries beyond
// the cap are simply not cached (they still get served compressed).
var gzipCache sync.Map // map[string]cachedResponse

// gzipCacheCount tracks stored entries to enforce maxGzipCacheEntries.
var gzipCacheCount atomic.Int64

const maxGzipCacheEntries = 1024

// Gzip compresses compressible responses when the client accepts gzip. The
// compressed bytes are cached per path so repeated requests are served from
// memory without recompressing. Clients that do not ask for gzip always get
// the identity encoding; responses already carrying a Content-Encoding are
// never double-compressed.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		key := r.URL.Path
		if v, ok := gzipCache.Load(key); ok {
			c := v.(cachedResponse)
			h := w.Header()
			for name, values := range c.header {
				h[name] = slices.Clone(values)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(c.body)
			return
		}
		gw := &gzipResponseWriter{
			w:             w,
			key:           key,
			pathGzippable: gzipExtensions[strings.ToLower(path.Ext(r.URL.Path))],
		}
		defer func() { _ = gw.Close() }() // finalize the gzip stream once the handler returns
		next.ServeHTTP(gw, r)
	})
}

// acceptsGzip reports whether the client asked for gzip encoding.
func acceptsGzip(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(v, ",") {
			enc := strings.TrimSpace(strings.ToLower(part))
			if enc == "gzip" || strings.HasPrefix(enc, "gzip;") {
				return true
			}
		}
	}
	return false
}

// gzipResponseWriter decides at WriteHeader time whether to compress, based
// on the request-path extension (the SPA fallback serves index.html for
// unknown paths) or the response content type, then delegates to a gzipWriter
// that caches the compressed bytes under the path key.
type gzipResponseWriter struct {
	w             http.ResponseWriter
	key           string
	pathGzippable bool
	wroteHeader   bool
}

func (g *gzipResponseWriter) Header() http.Header { return g.w.Header() }

func (g *gzipResponseWriter) WriteHeader(status int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	h := g.w.Header()
	ct := strings.ToLower(h.Get("Content-Type"))
	compress := status >= 200 && status < 300 &&
		h.Get("Content-Encoding") == "" &&
		(g.pathGzippable || gzipContentType(ct))
	if compress {
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		h.Del("Content-Length")
		g.w = &gzipWriter{
			w:      g.w,
			key:    g.key,
			header: h.Clone(),
		}
	}
	g.w.WriteHeader(status)
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	// Handlers that never call WriteHeader implicitly get 200 on the first
	// Write — run the compression decision here too.
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	return g.w.Write(p)
}

// Flush implements http.Flusher so streaming responses still work when
// wrapped (the admin SSE endpoint is mounted separately, but be safe).
func (g *gzipResponseWriter) Flush() {
	if f, ok := g.w.(http.Flusher); ok {
		f.Flush()
	}
}

// Close finalizes the gzip stream (if one was started) and flushes the
// compressed bytes to the underlying writer.
func (g *gzipResponseWriter) Close() error {
	if c, ok := g.w.(*gzipWriter); ok {
		return c.Close()
	}
	return nil
}

// gzipContentType reports whether a content type is worth gzipping.
func gzipContentType(ct string) bool {
	for _, prefix := range gzipContentTypes {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}

// gzipWriter compresses writes into a buffer, caches the compressed bytes
// under the path key, and flushes the buffer to the underlying writer when
// the response completes.
type gzipWriter struct {
	w      http.ResponseWriter
	key    string
	header http.Header // as sent with the first response

	buf  bytes.Buffer
	gz   *gzip.Writer
	done bool
}

func (g *gzipWriter) Header() http.Header { return g.w.Header() }

func (g *gzipWriter) WriteHeader(status int) { g.w.WriteHeader(status) }

func (g *gzipWriter) Write(p []byte) (int, error) {
	if g.gz == nil {
		g.gz = gzip.NewWriter(&g.buf)
	}
	return g.gz.Write(p)
}

// cache snapshots the current compressed buffer into the cache. It must be
// called after the gzip stream is fully closed: flate buffers internally, so
// the buffer is only complete once gz.Close() has flushed it.
func (g *gzipWriter) cache() {
	if g.done {
		return
	}
	g.done = true
	// Bound the cache (see gzipCache): past the cap, responses are still
	// compressed and served — just not memoized.
	if gzipCacheCount.Load() >= maxGzipCacheEntries {
		return
	}
	out := make([]byte, g.buf.Len())
	copy(out, g.buf.Bytes())
	gzipCache.Store(g.key, cachedResponse{
		body:   out,
		header: g.header,
	})
	gzipCacheCount.Add(1)
}

// Close finalizes the gzip stream, snapshots the compressed bytes into the
// cache (so the next request is served from memory), and writes them through.
func (g *gzipWriter) Close() error {
	if g.gz == nil {
		return nil
	}
	if err := g.gz.Close(); err != nil {
		return err
	}
	g.cache()
	_, err := g.w.Write(g.buf.Bytes())
	g.buf.Reset()
	g.gz = nil
	return err
}

// Flush implements http.Flusher for the wrapped writer.
func (g *gzipWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.w.(http.Flusher); ok {
		f.Flush()
	}
}

// ResetGzipCacheForTest clears the per-path compression cache (tests that
// rebuild the handler with a different web.Version must not serve stale
// cached bytes).
func ResetGzipCacheForTest() {
	gzipCache = sync.Map{}
	gzipCacheCount.Store(0)
}
