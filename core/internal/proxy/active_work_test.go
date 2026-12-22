package proxy

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// What a restart of a user's program would interrupt: its open requests, and
// how long ago the last one ended (a turn also runs tools in between).
func TestUserWork(t *testing.T) {
	s := &Server{active: newActiveRegistry()}
	if open, since, ended := s.UserWork("u1"); open != 0 || !since.IsZero() || !ended.IsZero() {
		t.Fatalf("nothing yet: %d %v %v", open, since, ended)
	}
	a := s.activeBegin(&store.RequestRecord{ID: "r1", UserID: "u1"})
	b := s.activeBegin(&store.RequestRecord{ID: "r2", UserID: "u1"})
	other := s.activeBegin(&store.RequestRecord{ID: "r3", UserID: "u2"})
	open, since, _ := s.UserWork("u1")
	if open != 2 || !since.Equal(s.active.byID["r1"].req.Time) {
		t.Fatalf("%d open since %v", open, since)
	}
	a.end()
	b.end()
	if open, _, ended := s.UserWork("u1"); open != 0 || time.Since(ended) > time.Minute {
		t.Fatalf("after the end: %d open, ended %v", open, ended)
	}
	if open, _, ended := s.UserWork("u2"); open != 1 || !ended.IsZero() {
		t.Fatalf("the other user: %d open, ended %v", open, ended)
	}
	other.end()
	// Requests without a user (the owner's own key) are nobody's program.
	s.activeBegin(&store.RequestRecord{ID: "r4"}).end()
	if open, _, ended := s.UserWork(""); open != 0 || !ended.IsZero() {
		t.Fatalf("no user: %d %v", open, ended)
	}
}
