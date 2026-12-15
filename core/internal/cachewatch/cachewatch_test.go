package cachewatch

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func chatBody(n int) []byte {
	msgs := []any{map[string]any{"role": "system", "content": "sys"}}
	for i := 0; i < n; i++ {
		msgs = append(msgs, map[string]any{"role": "user", "content": fmt.Sprintf("q%d", i)},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("a%d", i)})
	}
	b, _ := json.Marshal(map[string]any{"model": "m", "messages": msgs, "tools": []any{map[string]any{"name": "t"}}})
	return b
}

func TestFingerprintsShapes(t *testing.T) {
	a, b := Fingerprints(chatBody(3)), Fingerprints(chatBody(4))
	if len(a) != 1+1+6 || !IsPrefix(a, b) || IsPrefix(b, a) {
		t.Fatalf("chat: len=%d prefix=%v", len(a), IsPrefix(a, b))
	}
	if !IsPrefix(a, Fingerprints(chatBody(3))) {
		t.Fatal("identical bodies must fingerprint identically")
	}
	resp := []byte(`{"instructions":"sys","input":[{"role":"user","content":"x"},{"type":"function_call_output","output":"y"}]}`)
	if got := len(Fingerprints(resp)); got != 1+1+2 { // tools slot + instructions + 2 items
		t.Fatalf("responses fingerprints = %d, want 4", got)
	}
	anth := []byte(`{"system":"sys","messages":[{"role":"user","content":"x"}]}`)
	if got := len(Fingerprints(anth)); got != 1+1+1 { // tools slot + system + 1 message
		t.Fatalf("anthropic fingerprints = %d, want 3", got)
	}
	if Fingerprints([]byte(`not json`)) != nil {
		t.Fatal("garbage must yield nil")
	}
}

// harness drives one session's turns.
type sess struct {
	w    *Watcher
	id   string
	n    int
	now  time.Time
	acct string
}

func newSess(w *Watcher, id string) *sess {
	return &sess{w: w, id: id, n: 10, now: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC), acct: "a1"}
}

// turn appends one exchange and reports input/cached; fwd lets a test
// simulate a proxy rewrite of the forwarded history.
func (s *sess) turn(input, cached int, fwd []uint64) Outcome {
	s.n++
	s.now = s.now.Add(time.Minute)
	client := Fingerprints(chatBody(s.n))
	if fwd == nil {
		fwd = client
	}
	return s.w.Observe(Turn{SessionID: s.id, AccountID: s.acct, Model: "m", Client: client, Forwarded: fwd,
		Status: 200, Input: input, Cached: cached, CacheObserved: true, Time: s.now})
}

func TestBlocksAfterTenMissesAmongLastTwenty(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_a")
	s.turn(100_000, 99_000, nil) // first turn: a hit establishes "was fine"
	// The real incident: misses alternate with hits.
	pattern := []bool{true, false, true, true, false, true, false, true, true, false, true, true, false, true, false, true} // 10 misses in 16 turns
	misses := 0
	for i, miss := range pattern {
		cached := 101_000
		if miss {
			cached = 10_000
		}
		o := s.turn(102_000+i*1000, cached, nil)
		if miss {
			misses++
		}
		if o.JustBlocked != (misses == 10 && miss) {
			t.Fatalf("turn %d: JustBlocked=%v with %d misses", i, o.JustBlocked, misses)
		}
	}
	info, blocked := w.Blocked("ses_a")
	if !blocked || info.Misses != 10 || info.WastedTokens <= 0 {
		t.Fatalf("blocked=%v info=%+v", blocked, info)
	}
}

func TestFirstTurnAndSubagentNeverCount(t *testing.T) {
	w := New(DefaultConfig())
	for i := 0; i < 30; i++ { // 30 subagents, each a fresh session starting cold
		o := w.Observe(Turn{SessionID: fmt.Sprintf("ses_sub%d", i), ParentID: "ses_parent", AccountID: "a1", Model: "m",
			Client: Fingerprints(chatBody(5)), Forwarded: Fingerprints(chatBody(5)), Status: 200, Input: 120_000, Cached: 0, CacheObserved: true, Time: time.Now()})
		if o.Evaluated {
			t.Fatal("a session's first turn must not be evaluated")
		}
	}
}

func TestRequiresAnEarlierHit(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_nocache")
	for i := 0; i < 30; i++ { // provider that never caches
		if o := s.turn(100_000+i*1000, 0, nil); o.JustBlocked {
			t.Fatal("never-cached session must not be blocked")
		}
	}
	if _, b := w.Blocked("ses_nocache"); b {
		t.Fatal("blocked")
	}
}

func TestAccountModelChangeAndIdleNotCounted(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_b")
	s.turn(100_000, 99_000, nil)
	s.acct = "a2" // failover to another account: its cache is cold
	if o := s.turn(101_000, 10_000, nil); o.Evaluated {
		t.Fatal("account switch must not be evaluated")
	}
	s.now = s.now.Add(45 * time.Minute) // idle: provider cache expired
	if o := s.turn(102_000, 10_000, nil); o.Evaluated {
		t.Fatal("turn after a long idle gap must not be evaluated")
	}
}

func TestClientHistoryChangeNotCounted(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_c")
	s.turn(100_000, 99_000, nil)
	// Compaction: the client's own history changed.
	s.n = 2
	if o := s.turn(30_000, 9_000, nil); o.Evaluated {
		t.Fatal("client-side history change (compaction) must not be evaluated")
	}
}

func TestProxyRewriteIsTheCause(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_d")
	s.turn(100_000, 99_000, nil)
	rewritten := Fingerprints(chatBody(1)) // forwarded history no longer starts like the previous one
	o := s.turn(101_000, 10_000, rewritten)
	if !o.Evaluated || !o.Miss || o.Cause != CauseProxy {
		t.Fatalf("outcome %+v, want proxy-caused miss", o)
	}
}

func TestUnreportedCacheSkipped(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_e")
	s.turn(100_000, 99_000, nil)
	o := w.Observe(Turn{SessionID: "ses_e", AccountID: "a1", Model: "m", Client: Fingerprints(chatBody(20)), Forwarded: Fingerprints(chatBody(20)),
		Status: 200, Input: 101_000, Cached: 0, CacheObserved: false, Time: s.now.Add(time.Minute)})
	if o.Evaluated {
		t.Fatal("unobserved cache figure must not be evaluated")
	}
}

func TestUnblockClearsWindow(t *testing.T) {
	w := New(DefaultConfig())
	s := newSess(w, "ses_f")
	s.turn(100_000, 99_000, nil)
	for i := 0; i < 10; i++ {
		s.turn(101_000+i, 10_000, nil)
	}
	if _, b := w.Blocked("ses_f"); !b {
		t.Fatal("precondition: blocked")
	}
	if !w.Unblock("ses_f") {
		t.Fatal("unblock returned false")
	}
	if _, b := w.Blocked("ses_f"); b {
		t.Fatal("still blocked")
	}
	// The window restarts: one more miss does not re-block.
	if o := s.turn(120_000, 10_000, nil); o.JustBlocked {
		t.Fatal("re-blocked immediately after unblock")
	}
	if w.Unblock("nope") {
		t.Fatal("unblock of unknown session must be false")
	}
}

func TestSessionsBounded(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxSessions = 8
	w := New(cfg)
	for i := 0; i < 50; i++ {
		w.Observe(Turn{SessionID: fmt.Sprintf("s%d", i), AccountID: "a", Model: "m", Status: 200, Input: 1, CacheObserved: true, Time: time.Now()})
	}
	if n := len(w.Sessions()); n > 8 {
		t.Fatalf("sessions = %d, want <= 8", n)
	}
}
