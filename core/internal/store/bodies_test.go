package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBodiesLogAppendAndGet verifies the bodies log round-trips a captured
// request body keyed by request id, and that requests.log never receives it.
func TestBodiesLogAppendAndGet(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	// A normal request record lands in requests.log only.
	if err := s.Log.Append(RequestRecord{Time: time.Now(), Model: "m", AccountID: "a", Status: 200, LatencyMS: 5, ID: "req-1", Captured: true}); err != nil {
		t.Fatalf("append: %v", err)
	}
	// The captured body lands in the bodies log only.
	body := BodyRecord{ID: "req-1", Time: time.Now().UTC(), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"m"}`)}
	if err := s.AppendBody(body); err != nil {
		t.Fatalf("append body: %v", err)
	}

	got, ok := s.GetBody("req-1")
	if !ok {
		t.Fatalf("GetBody(req-1) not found")
	}
	if got.ID != "req-1" || got.Method != "POST" || got.Path != "/v1/chat/completions" {
		t.Fatalf("body record mismatch: %+v", got)
	}
	if string(got.RequestJSON) != `{"model":"m"}` {
		t.Fatalf("requestJSON = %q", got.RequestJSON)
	}
	// Missing id → not found.
	if _, ok := s.GetBody("nope"); ok {
		t.Fatalf("GetBody(nope) found")
	}

	// requests.log must not contain the body.
	recs, err := s.Log.Recent(0)
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(recs) != 1 || recs[0].ID != "req-1" || !recs[0].Captured {
		t.Fatalf("request log mismatch: %+v", recs)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "requests.log"))
	if containsStr(string(data), `"requestJson"`) {
		t.Fatalf("requests.log must never contain bodies")
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestBodiesLogRingCap verifies the bodies ring trims to the cap instead of
// unbounded growth (same ring logic as requests.log).
func TestBodiesLogRingCap(t *testing.T) {
	dir := t.TempDir()
	// Tiny max so trimming happens quickly.
	l, err := NewRequestLogWithRetention(filepath.Join(dir, "request_bodies.log"), 512, DefaultRetentionDays*24*time.Hour)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer l.Close()

	rec := BodyRecord{ID: "b", Time: time.Now(), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"m","messages":[]}`)}
	for i := 0; i < 200; i++ {
		if err := l.AppendRaw(rec); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	fi, err := os.Stat(filepath.Join(dir, "request_bodies.log"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Size() > 1<<20 {
		t.Fatalf("bodies log grew beyond cap: %d", fi.Size())
	}
	lines, err := l.readAllLines(0)
	if err != nil {
		t.Fatalf("readAllLines: %v", err)
	}
	if len(lines) == 0 {
		t.Fatalf("no records after trim")
	}
}

// TestBodiesLogRetention verifies old bodies are pruned by the same retention
// window as requests.log.
func TestBodiesLogRetention(t *testing.T) {
	dir := t.TempDir()
	l, err := NewRequestLogWithRetention(filepath.Join(dir, "request_bodies.log"), 1<<20, time.Hour)
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	defer l.Close()

	old := BodyRecord{ID: "old", Time: time.Now().Add(-48 * time.Hour), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"old"}`)}
	if err := l.AppendRaw(old); err != nil {
		t.Fatalf("append old: %v", err)
	}
	for i := 0; i < 2000; i++ {
		r := BodyRecord{ID: "fresh", Time: time.Now(), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"fresh"}`)}
		if err := l.AppendRaw(r); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	lines, err := l.readAllLines(0)
	if err != nil {
		t.Fatalf("readAllLines: %v", err)
	}
	for _, ln := range lines {
		if containsStr(string(ln), `"id":"old"`) {
			t.Fatalf("old body survived retention: %s", ln)
		}
	}
}
