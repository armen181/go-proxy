package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBodiesPrunedWithoutAppends verifies that an explicit prune removes
// expired bodies even when nothing is being appended (the retention ticker
// must not depend on request traffic).
func TestBodiesPrunedWithoutAppends(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	s.SetBodiesRetention(time.Hour)

	old := BodyRecord{ID: "old-body", Time: time.Now().Add(-48 * time.Hour), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"old"}`)}
	fresh := BodyRecord{ID: "fresh-body", Time: time.Now(), Method: "POST", Path: "/v1/chat/completions", RequestJSON: []byte(`{"model":"fresh"}`)}
	if err := s.Bodies.AppendRaw(old); err != nil {
		t.Fatalf("append old: %v", err)
	}
	if err := s.AppendBody(fresh); err != nil {
		t.Fatalf("append fresh: %v", err)
	}
	if err := s.Prune(); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "request_bodies.log"))
	if containsStr(string(data), "old-body") {
		t.Fatalf("expired body survived prune without appends: %s", data)
	}
	if !containsStr(string(data), "fresh-body") {
		t.Fatalf("fresh body lost by prune: %s", data)
	}
}

// TestStartRetentionPrunesOnTicker verifies the background retention loop
// prunes both rings on its own schedule and stops with its context.
func TestStartRetentionPrunesOnTicker(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	s.SetBodiesRetention(time.Hour)

	if err := s.Bodies.AppendRaw(BodyRecord{ID: "old-body", Time: time.Now().Add(-48 * time.Hour), RequestJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("append body: %v", err)
	}
	if err := s.Log.Append(RequestRecord{ID: "old-req", Time: time.Now().Add(-40 * 24 * time.Hour), Model: "m", Status: 200}); err != nil {
		t.Fatalf("append req: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartRetention(ctx, 10*time.Millisecond)

	deadline := time.Now().Add(3 * time.Second)
	for {
		data, _ := os.ReadFile(filepath.Join(dir, "request_bodies.log"))
		reqs, _ := os.ReadFile(filepath.Join(dir, "requests.log"))
		if !containsStr(string(data), "old-body") && !containsStr(string(reqs), "old-req") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retention loop did not prune: bodies=%s requests=%s", data, reqs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPurgeBodiesTruncatesAtomically verifies PurgeBodies empties the bodies
// ring and that the ring keeps accepting appends afterwards.
func TestPurgeBodiesTruncatesAtomically(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if err := s.AppendBody(BodyRecord{ID: "b1", Time: time.Now(), RequestJSON: []byte(`{"x":1}`)}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.PurgeBodies(); err != nil {
		t.Fatalf("PurgeBodies: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "request_bodies.log"))
	if err != nil || fi.Size() != 0 {
		t.Fatalf("bodies log after purge: size=%v err=%v", fi, err)
	}
	if err := s.AppendBody(BodyRecord{ID: "b2", Time: time.Now(), RequestJSON: []byte(`{"x":2}`)}); err != nil {
		t.Fatalf("append after purge: %v", err)
	}
	if _, ok := s.GetBody("b2"); !ok {
		t.Fatalf("append after purge not readable")
	}
}
