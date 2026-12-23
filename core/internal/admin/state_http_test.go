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
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	var etag string
	for i := 0; i < 20; i++ {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		next := resp.Header.Get("ETag")
		if resp.StatusCode != http.StatusOK || next == "" {
			t.Fatalf("status=%d etag=%q", resp.StatusCode, next)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "private, no-cache" {
			t.Fatalf("Cache-Control = %q", cc)
		}
		if next == etag {
			break
		}
		etag = next
		time.Sleep(10 * time.Millisecond)
	}
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/state", nil)
	req2.Header.Set("Authorization", "Bearer "+testToken)
	req2.Header.Set("If-None-Match", etag)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("conditional status=%d body=%d bytes, want 304 empty", resp2.StatusCode, len(body))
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
