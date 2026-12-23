package admin

import (
	"testing"
	"time"
)

// Logins that ended must not stay in memory: a script that logs in every
// minute would fill it over the months.
func TestEndedLoginsAreForgotten(t *testing.T) {
	now := time.Now()
	s := newSessionStore()
	s.clock = func() time.Time { return now }
	for range 50 {
		s.createSession(false)
	}
	now = now.Add(sessionIdle - time.Minute)
	live := s.createSession(false)
	now = now.Add(2 * time.Minute)
	s.createSession(false)
	if len(s.sessions) != 2 || !s.valid(live) {
		t.Fatalf("%d logins kept, want 2 (the live ones)", len(s.sessions))
	}
}
