package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// stateDataMaps are /api/state objects keyed by data (model ids). Their keys
// are not part of the shape, so the golden records "<path>.*" and the shape of
// the values instead.
var stateDataMaps = map[string]bool{
	"prices":               true,
	"modelCatalog":         true,
	"modelProtocols":       true,
	"visionModels":         true,
	"providerVisionModels": true,
}

// stateKeyPaths lists the key paths of a decoded JSON value, one per line,
// recursing through objects and arrays. Object keys under stateDataMaps are
// collapsed to "*".
func stateKeyPaths(prefix string, v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if prefix != "" {
			out[prefix] = true
		}
		dataMap := stateDataMaps[lastSegment(prefix)]
		for k, child := range x {
			p := joinPath(prefix, k)
			if dataMap {
				p = joinPath(prefix, "*")
			}
			stateKeyPaths(p, child, out)
		}
	case []any:
		out[prefix] = true
		for _, child := range x {
			stateKeyPaths(prefix+"[]", child, out)
		}
	default:
		out[prefix] = true
	}
}

func lastSegment(p string) string {
	if i := strings.LastIndex(p, "."); i >= 0 {
		return p[i+1:]
	}
	return p
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

// TestStateShapeUnchanged pins the /api/state JSON key set (paths, not values)
// for a fixed fixture. The web UI and the phone app read these keys; a change
// here must be deliberate. Regenerate with GOLDEN_UPDATE=1 only after a
// reviewed change.
func TestStateShapeUnchanged(t *testing.T) {
	srvDocs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		body, _ := os.ReadFile(filepath.Join("..", "..", "testdata", "go-docs.html"))
		_, _ = w.Write(body)
	}))
	defer srvDocs.Close()
	oldDocs := upstream.DocsURL()
	upstream.SetDocsURL(srvDocs.URL)
	upstream.ResetGoDocsCacheForTest()
	defer func() {
		upstream.SetDocsURL(oldDocs)
		upstream.ResetGoDocsCacheForTest()
	}()

	zen := mockZen(t, testModelsJSON)
	client := upstream.NewWithClient(zen.URL, &http.Client{})
	// Warm the catalogs so the golden describes a populated state. Warming is
	// synchronous here; the daemon gets the same data from its boot cache.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.Models(ctx); err != nil {
		t.Fatalf("warm models: %v", err)
	}
	if _, err := client.ForceGoDocs(ctx); err != nil {
		t.Fatalf("warm docs: %v", err)
	}
	srv, _, _, _, _, _ := buildAdminWithClient(t, client)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state any
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	paths := map[string]bool{}
	stateKeyPaths("", state, paths)
	lines := make([]string, 0, len(paths))
	for p := range paths {
		if p != "" {
			lines = append(lines, p)
		}
	}
	sort.Strings(lines)
	got := strings.Join(lines, "\n") + "\n"

	golden := filepath.Join("testdata", "state_keys.golden")
	if os.Getenv("GOLDEN_UPDATE") == "1" {
		if err := os.WriteFile(golden, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	if string(want) != got {
		t.Fatalf("/api/state key set changed; regenerate only after review (GOLDEN_UPDATE=1).\nwant %d lines, got %d lines", strings.Count(string(want), "\n"), len(lines))
	}
}
