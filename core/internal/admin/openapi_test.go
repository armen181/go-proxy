package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

// registeredAPIPatterns reads every mux.HandleFunc("/api/...") pattern from
// admin.go so the OpenAPI document cannot silently drift from the routes.
func registeredAPIPatterns(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("admin.go")
	if err != nil {
		t.Fatalf("read admin.go: %v", err)
	}
	re := regexp.MustCompile(`mux\.HandleFunc\("(/api/[^"]*)"`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		if strings.Contains(m[1], "{") {
			continue // catch-all for unknown /api paths, not a route
		}
		out = append(out, m[1])
	}
	if len(out) < 40 {
		t.Fatalf("expected to find the route table in admin.go, found %d patterns", len(out))
	}
	return out
}

func TestOpenAPIServedWithoutAuth(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/openapi.json")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("openapi.json is not JSON: %v", err)
	}
	if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.0") {
		t.Fatalf("openapi version = %q, want 3.0.x", v)
	}
	if strings.Contains(string(body), testToken) {
		t.Fatalf("document leaks the admin token")
	}
}

func TestOpenAPIDocumentsEveryRoute(t *testing.T) {
	var doc struct {
		Paths map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(openAPIDocument, &doc); err != nil {
		t.Fatalf("embedded openapi.json invalid: %v", err)
	}
	for _, pattern := range registeredAPIPatterns(t) {
		if strings.HasSuffix(pattern, "/") {
			// Subtree pattern: some documented path must live under it.
			found := false
			for p := range doc.Paths {
				if strings.HasPrefix(p, pattern) {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("subtree route %s is not documented in openapi.json", pattern)
			}
			continue
		}
		if _, ok := doc.Paths[pattern]; !ok {
			t.Errorf("route %s registered in admin.go is missing from openapi.json", pattern)
		}
	}
	if _, ok := doc.Paths["/api/events"]; !ok {
		t.Errorf("/api/events (SSE) must be documented")
	}
}
