package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// The phone home-screen assets: the manifest is served as a web manifest, the
// icons as PNG, both under the page's strict Content-Security-Policy, and the
// page links to them.
func TestPhoneManifestAndIcons(t *testing.T) {
	h := Handler()

	rec := do(t, h, http.MethodGet, "/manifest.webmanifest", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest: status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("manifest Content-Type = %q", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("manifest CSP = %q", csp)
	}
	var m struct {
		Name    string `json:"name"`
		Start   string `json:"start_url"`
		Display string `json:"display"`
		Icons   []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("manifest is not JSON: %v", err)
	}
	if m.Name != "GoProxy" || m.Start == "" || m.Display != "standalone" {
		t.Errorf("manifest name/start/display = %q/%q/%q", m.Name, m.Start, m.Display)
	}
	want := map[string]bool{"192x192": false, "512x512": false}
	maskable := false
	for _, ic := range m.Icons {
		if ic.Type != "image/png" {
			t.Errorf("icon %s type = %q", ic.Src, ic.Type)
		}
		if ic.Purpose == "maskable" {
			maskable = true
		}
		if _, ok := want[ic.Sizes]; ok {
			want[ic.Sizes] = true
		}
		icon := do(t, h, http.MethodGet, ic.Src, "")
		if icon.Code != http.StatusOK {
			t.Fatalf("icon %s: status %d", ic.Src, icon.Code)
		}
		if ct := icon.Header().Get("Content-Type"); ct != "image/png" {
			t.Errorf("icon %s Content-Type = %q", ic.Src, ct)
		}
		if !bytes.HasPrefix(icon.Body.Bytes(), []byte("\x89PNG\r\n\x1a\n")) {
			t.Errorf("icon %s is not a PNG", ic.Src)
		}
		if n := icon.Body.Len(); n == 0 || n >= 20*1024 {
			t.Errorf("icon %s is %d bytes, want under 20 KB", ic.Src, n)
		}
	}
	for size, ok := range want {
		if !ok {
			t.Errorf("no %s icon in the manifest", size)
		}
	}
	if !maskable {
		t.Error("no maskable icon in the manifest")
	}

	apple := do(t, h, http.MethodGet, "/icons/apple-touch-icon.png", "")
	if apple.Code != http.StatusOK || apple.Header().Get("Content-Type") != "image/png" {
		t.Errorf("apple-touch-icon: status %d, Content-Type %q", apple.Code, apple.Header().Get("Content-Type"))
	}

	page := do(t, h, http.MethodGet, "/", "").Body.String()
	for _, need := range []string{
		`rel="manifest" href="/manifest.webmanifest`,
		`rel="apple-touch-icon" href="/icons/apple-touch-icon.png`,
		`name="theme-color"`,
		"viewport-fit=cover",
	} {
		if !strings.Contains(page, need) {
			t.Errorf("index.html lacks %q", need)
		}
	}
}
