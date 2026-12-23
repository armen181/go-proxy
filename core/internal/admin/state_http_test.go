package admin

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestStateETag304(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// The state changes for a moment after the start: the model list arrives in
	// the background, later on a busy computer. Once it is quiet, a request with
	// the last ETag must get 304 and no body.
	etag := ""
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		next := resp.Header.Get("ETag")
		if cc := resp.Header.Get("Cache-Control"); cc != "private, no-cache" {
			t.Fatalf("Cache-Control = %q", cc)
		}
		if resp.StatusCode == http.StatusNotModified {
			if etag == "" || next != etag || len(body) != 0 {
				t.Fatalf("304 with etag=%q (sent %q) and %d bytes, want the same etag and no body", next, etag, len(body))
			}
			return
		}
		if resp.StatusCode != http.StatusOK || next == "" || next == etag {
			t.Fatalf("status=%d etag=%q (sent %q), want 200 with a new etag", resp.StatusCode, next, etag)
		}
		if time.Now().After(deadline) {
			t.Fatal("never 304: the state changes with every request")
		}
		etag = next
	}
}

func TestStateGzipJSON(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("status=%d encoding=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.NewDecoder(zr).Decode(&state); err != nil {
		t.Fatalf("gzip JSON: %v", err)
	}
	if state["accounts"] == nil {
		t.Fatal("gzipped state missing accounts")
	}
}
