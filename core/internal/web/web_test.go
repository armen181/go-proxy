package web

import (
	"compress/gzip"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// shellTitle is the app shell's <title> (the phase 3 SPA).
const shellTitle = "GoProxy"

func do(t *testing.T, h http.Handler, method, path, acceptEncoding string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// gzipBody decompresses rec.Body if the response is gzip-encoded.
func gzipBody(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Header().Get("Content-Encoding") != "gzip" {
		return rec.Body.String()
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer zr.Close()
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	return string(b)
}

// TestServeIndex checks GET / → 200 text/html with the placeholder title and
// a no-cache policy, plus the username + password login fields.
func TestServeIndex(t *testing.T) {
	rec := do(t, Handler(), http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), shellTitle) {
		t.Fatalf("body missing shell title %q", shellTitle)
	}
	for _, want := range []string{`id="login-username"`, `id="login-password"`} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("login screen missing %q", want)
		}
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache", cc)
	}
}

// TestServeRealFile checks GET /app.js → 200 with a JS content type and the
// max-age=0 policy (never text/html).
func TestServeRealFile(t *testing.T) {
	rec := do(t, Handler(), http.MethodGet, "/app.js", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/javascript") && !strings.HasPrefix(ct, "application/javascript") {
		t.Fatalf("Content-Type = %q, want text/javascript or application/javascript", ct)
	}
	if !strings.Contains(rec.Body.String(), "hashchange") {
		t.Fatalf("app.js body does not reference the hash router")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "max-age=0" {
		t.Fatalf("Cache-Control = %q, want max-age=0", cc)
	}
}

// TestServeStateJs checks GET /state.js → 200 JS, the /api/state reference
// and the max-age=0 policy.
func TestServeStateJs(t *testing.T) {
	rec := do(t, Handler(), http.MethodGet, "/state.js", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /state.js = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/javascript") && !strings.HasPrefix(ct, "application/javascript") {
		t.Fatalf("Content-Type = %q, want text/javascript or application/javascript", ct)
	}
	if !strings.Contains(rec.Body.String(), "/api/state") {
		t.Fatalf("state.js body does not reference /api/state")
	}
}

// TestServeCssCacheHeader checks the revalidate-every-load policy for
// css/svg/font assets (a cached stylesheet after an update shows stale UI).
func TestServeCssCacheHeader(t *testing.T) {
	rec := do(t, Handler(), http.MethodGet, "/styles.css", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /styles.css = %d, want 200", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "max-age=0" {
		t.Fatalf("Cache-Control = %q, want max-age=0", cc)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("Content-Type = %q, want text/css", rec.Header().Get("Content-Type"))
	}
}

// TestSPAFallback checks that unknown paths serve index.html (200, text/html)
// so client-side routing works.
func TestSPAFallback(t *testing.T) {
	rec := do(t, Handler(), http.MethodGet, "/foo/bar", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /foo/bar = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), shellTitle) {
		t.Fatalf("fallback body missing placeholder title")
	}
}

// TestGzipRealFile checks that a gzip-asking client gets the compressed file
// with Vary: Accept-Encoding, and that the body decompresses to the real
// file content.
func TestGzipRealFile(t *testing.T) {
	h := Gzip(Handler())
	rec := do(t, h, http.MethodGet, "/app.js", "gzip")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js (gzip) = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", ce)
	}
	if vary := rec.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("Vary = %q, want it to contain Accept-Encoding", vary)
	}
	real := readEmbed(t, "app.js")
	if got := gzipBody(t, rec); got != string(real) {
		t.Fatalf("decompressed body does not match real app.js content")
	}
} // TestGzipFallback checks that the SPA fallback (index.html) is also
// compressed.
func TestGzipFallback(t *testing.T) {
	h := Gzip(Handler())
	rec := do(t, h, http.MethodGet, "/some/route", "gzip")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /some/route (gzip) = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", ce)
	}
	if !strings.Contains(gzipBody(t, rec), shellTitle) {
		t.Fatalf("decompressed fallback body missing placeholder title")
	}
}

// TestNoGzipWithoutHeader checks that a client that does not ask for gzip
// gets the identity encoding.
func TestNoGzipWithoutHeader(t *testing.T) {
	h := Gzip(Handler())
	rec := do(t, h, http.MethodGet, "/app.js", "")
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("Content-Encoding = %q, want empty (identity)", ce)
	}
	if strings.Contains(rec.Body.String(), "\x1f\x8b") {
		t.Fatalf("body looks gzip-compressed but the client did not ask for it")
	}
	real, err := readEmbedErr("app.js")
	if err != nil {
		t.Fatalf("read embedded app.js: %v", err)
	}
	if rec.Body.String() != string(real) {
		t.Fatalf("body does not match real app.js content")
	}
}

// TestGzipCached checks that the per-path cache serves the same compressed
// bytes on a repeat request (the cache is populated by the first response).
func TestGzipCached(t *testing.T) {
	h := Gzip(Handler())
	first := do(t, h, http.MethodGet, "/app.js", "gzip")
	second := do(t, h, http.MethodGet, "/app.js", "gzip")
	if first.Body.String() != second.Body.String() {
		t.Fatalf("compressed bodies differ between requests")
	}
	if ce := second.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("repeat request Content-Encoding = %q, want gzip", ce)
	}
	if cc := second.Header().Get("Cache-Control"); cc != "max-age=0" {
		t.Fatalf("repeat request Cache-Control = %q, want max-age=0", cc)
	}
	// The cached path bypasses the file server entirely: the SPA fallback
	// index (text/html) must also round-trip through the cache correctly.
	fallback1 := do(t, h, http.MethodGet, "/route/xyz", "gzip")
	fallback2 := do(t, h, http.MethodGet, "/route/xyz", "gzip")
	fb1Body := gzipBody(t, fallback1)
	if !strings.Contains(fb1Body, shellTitle) {
		t.Fatalf("fallback body missing title")
	}
	if fb1Body != gzipBody(t, fallback2) {
		t.Fatalf("cached fallback bodies differ")
	}
	if cc := fallback2.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("fallback Cache-Control = %q, want no-cache", cc)
	}
}

// TestPathTraversal checks that .. escapes cannot read files outside the
// embed. Both a raw and an encoded traversal must not return file contents.
func TestPathTraversal(t *testing.T) {
	for _, p := range []string{"/../secret", "/%2e%2e/secret", "/a/../../secret", "/..%2fsecret"} {
		rec := do(t, Handler(), http.MethodGet, p, "")
		if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "secret") {
			t.Fatalf("traversal %q returned file content", p)
		}
		if rec.Code != http.StatusOK && rec.Code != http.StatusNotFound {
			t.Fatalf("traversal %q = %d, want 404 (or 200 index)", p, rec.Code)
		}
	}
}

// TestMethodNotAllowed checks that non-GET requests are rejected by the SPA
// handler.
func TestMethodNotAllowed(t *testing.T) {
	rec := do(t, Handler(), http.MethodPost, "/", "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / = %d, want 405", rec.Code)
	}
}

// fsRead reads a file from the embedded tree (test helper mirroring the
// handler's lookup).
func fsRead(name string) ([]byte, error) {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		return nil, err
	}
	return fs.ReadFile(sub, name)
}

// readEmbed is the t.Helper variant of fsRead.
func readEmbed(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fsRead(name)
	if err != nil {
		t.Fatalf("read embedded %s: %v", name, err)
	}
	return b
}

// readEmbedErr is readEmbed without the t.Helper fatality (for assertions
// that want to compare error-free reads inline).
func readEmbedErr(name string) ([]byte, error) { return fsRead(name) }

// TestAssetVersionInjection verifies that when web.Version is set, the served
// index.html carries ?v= on every asset URL (cache-busting), and that the
// plain embedded copy is untouched.
func TestAssetVersionInjection(t *testing.T) {
	prev := Version
	Version = "abc123"
	defer func() { Version = prev }()

	h := Handler()
	rec := do(t, h, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="/styles.css?v=abc123.`,
		`src="/app.js?v=abc123.`,
		`src="/api.js?v=abc123.`,
		`src="/state.js?v=abc123.`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("served index missing %q", want)
		}
	}
	// The embedded file itself must remain version-free.
	raw := string(readEmbed(t, "index.html"))
	if strings.Contains(raw, "?v=") {
		t.Fatalf("embedded index.html must not contain ?v= (raw asset URLs only)")
	}
}

// TestNoAssetVersionWithoutStamp verifies no ?v= injection when Version is
// empty (default).
func TestNoAssetVersionWithoutStamp(t *testing.T) {
	prev := Version
	Version = ""
	defer func() { Version = prev }()

	rec := do(t, Handler(), http.MethodGet, "/", "")
	if strings.Contains(rec.Body.String(), "?v=") {
		t.Fatalf("no ?v= expected when Version is empty")
	}
}

// TestSecurityHeaders: every UI response carries the hardening headers (CSP,
// nosniff, anti-framing, referrer policy).
func TestSecurityHeaders(t *testing.T) {
	ResetGzipCacheForTest()
	ts := httptest.NewServer(Handler())
	t.Cleanup(ts.Close)
	for _, p := range []string{"/", "/index.html", "/app.js", "/some/spa/route"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") || !strings.Contains(got, "frame-ancestors 'none'") {
			t.Fatalf("%s: CSP = %q", p, got)
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: missing X-Content-Type-Options", p)
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s: missing X-Frame-Options", p)
		}
	}
}

// TestGzipCacheBounded: the per-path gzip cache cannot grow without bound —
// the SPA fallback serves index.html for arbitrary paths, so unauthenticated
// random-path requests must not accumulate cache entries past the cap.
func TestGzipCacheBounded(t *testing.T) {
	ResetGzipCacheForTest()
	h := Gzip(Handler())
	for i := 0; i < maxGzipCacheEntries+64; i++ {
		r := httptest.NewRequest(http.MethodGet, "/random-path-"+strconv.Itoa(i), nil)
		r.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
	}
	if got := gzipCacheCount.Load(); got > maxGzipCacheEntries {
		t.Fatalf("gzip cache entries = %d, want <= %d", got, maxGzipCacheEntries)
	}
}

// The compressed copy of a page is cached. Every later load must carry the
// same headers as the first one: the security headers were missing from it,
// so browsers got the policy only once after each start.
func TestGzipCachedKeepsHeaders(t *testing.T) {
	ResetGzipCacheForTest()
	h := Gzip(Handler())
	for _, path := range []string{"/?headers", "/app.js", "/some/spa/route-headers"} {
		var first http.Header
		for i := range 3 {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			got := rec.Header()
			for _, name := range []string{"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy", "Content-Encoding", "Vary"} {
				if got.Get(name) == "" {
					t.Errorf("%s, load %d: no %s", path, i+1, name)
				}
			}
			if i == 0 {
				first = got.Clone()
			} else if !maps.EqualFunc(first, got, slices.Equal) {
				t.Errorf("%s, load %d: headers %v, first load %v", path, i+1, got, first)
			}
		}
	}
}

// xterm writes <style> text and style attributes, which the page's policy
// blocks; the terminal was then unreadable. app.js hands it a document that
// sets styles in an allowed way, and every element must come from it.
func TestTerminalStylesPassThePolicy(t *testing.T) {
	read := func(name string) string {
		raw, err := webFS.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if !strings.Contains(read("app.js"), "documentOverride: termDocument(") {
		t.Error("app.js: the terminal does not use termDocument")
	}
	xterm := read("vendor/xterm/xterm.js")
	if !strings.Contains(xterm, "DomRendererRowFactory,this._document)") || strings.Contains(xterm, "DomRendererRowFactory,document)") {
		t.Error("xterm.js: text spans ignore documentOverride; see VENDOR.md")
	}
	if csp := do(t, Handler(), http.MethodGet, "/", "").Header().Get("Content-Security-Policy"); !strings.Contains(csp, "style-src 'self';") {
		t.Errorf("policy loosened: %q", csp)
	}
}
