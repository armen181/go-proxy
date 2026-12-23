// Package upstreamtest provides hermetic fakes for upstream providers so that
// tests never reach the live internet. Tests must not run in parallel while
// a fake is installed, because it swaps the package-level upstream.DocsURL().
package upstreamtest

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// testdataDir resolves core/testdata relative to this source file so the
// helper works from any test package directory.
func testdataDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "testdata")
}

func readFixture(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testdataDir(), name))
	if err != nil {
		t.Fatalf("upstreamtest: read fixture %s: %v", name, err)
	}
	return data
}

// NewFakeOpenCode starts an httptest server that stands in for the OpenCode
// Go upstream. It serves:
//
//	GET /v1/models  -> testdata/models.json
//	GET /v1/usage   -> testdata/usage.json
//	GET /docs/go    -> testdata/go-docs.html
//
// Pass srv.URL to upstream.New. upstream.DocsURL() is pointed at the fake's docs
// page for the duration of the test and restored by t.Cleanup. The server is
// closed by t.Cleanup.
func NewFakeOpenCode(t testing.TB) *httptest.Server {
	t.Helper()
	models := readFixture(t, "models.json")
	usage := readFixture(t, "usage.json")
	docs := readFixture(t, "go-docs.html")

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(models)
	})
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(usage)
	})
	mux.HandleFunc("/docs/go", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(docs)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	oldDocs := upstream.DocsURL()
	upstream.SetDocsURL(srv.URL + "/docs/go")
	t.Cleanup(func() { upstream.SetDocsURL(oldDocs) })
	return srv
}
