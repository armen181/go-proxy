package store

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

func queueBody(s *Store, id string, prepare func(*BodyRecord)) bool {
	return s.QueueBody(BodyRecord{ID: id, Time: time.Now(), RequestJSON: []byte(`{"id":"` + id + `"}`)}, prepare)
}

// Queuing a body returns at once, whatever storing it takes; reading waits for
// the bodies queued before.
func TestQueuedBodyDoesNotHoldTheCaller(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	release := make(chan struct{})
	start := time.Now()
	for i := range 3 {
		if !queueBody(s, fmt.Sprint("b", i), func(b *BodyRecord) { <-release; b.Redacted = true }) {
			t.Fatal("not queued")
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("queuing took %s", d)
	}
	time.AfterFunc(100*time.Millisecond, func() { close(release) })
	for i := range 3 {
		if b, ok := s.GetBody(fmt.Sprint("b", i)); !ok || !b.Redacted {
			t.Fatalf("body %d: found %v, %+v", i, ok, b)
		}
	}
	queueBody(s, "last", nil)
	if rows, err := s.RecentBodies(0); err != nil || len(rows) != 4 {
		t.Fatalf("%d bodies, %v", len(rows), err)
	}
}

// What waits is bounded, and a body that cannot be worked on does not stop the
// ones after it.
func TestBodyQueueIsBoundedAndSurvivesAPanic(t *testing.T) {
	old := bodyQueueMax
	bodyQueueMax = 100
	t.Cleanup(func() { bodyQueueMax = old })
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	release := make(chan struct{})
	queueBody(s, "bad", func(*BodyRecord) { <-release; panic("test") })
	if s.QueueBody(BodyRecord{ID: "large", Time: time.Now(), RequestJSON: bytes.Repeat([]byte("1"), 90)}, nil) {
		t.Error("a body beyond the limit was queued")
	}
	queueBody(s, "good", nil)
	close(release)
	if _, ok := s.GetBody("good"); !ok {
		t.Error("the body after the panic is missing")
	}
	if _, ok := s.GetBody("bad"); ok {
		t.Error("the body of the panic was stored unprepared")
	}
	if !s.QueueBody(BodyRecord{ID: "large", Time: time.Now(), RequestJSON: bytes.Repeat([]byte("1"), 90)}, nil) {
		t.Error("the queue does not take a body after it was worked off")
	}
}

// Turning the setting off removes the bodies that still wait, too.
func TestPurgeDropsWaitingBodies(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	started, release := make(chan struct{}), make(chan struct{})
	queueBody(s, "now", func(*BodyRecord) { close(started); <-release })
	queueBody(s, "waits", func(*BodyRecord) { t.Error("a body to be removed was still worked on") })
	<-started
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	if err := s.PurgeBodies(); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.RecentBodies(0); err != nil || len(rows) != 0 {
		t.Fatalf("%d bodies are left, %v", len(rows), err)
	}
}

// A stop writes what waits.
func TestCloseStoresWaitingBodies(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		queueBody(s, fmt.Sprint("b", i), func(*BodyRecord) { time.Sleep(10 * time.Millisecond) })
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = New(dir); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rows, err := s.RecentBodies(0); err != nil || len(rows) != 5 {
		t.Fatalf("%d bodies after a stop, want 5 (%v)", len(rows), err)
	}
}
