package quota

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// gateFetcher counts fetches per key. A key with a gate blocks until the gate
// is closed or the fetch context is cancelled; other keys return at once.
type gateFetcher struct {
	mu     sync.Mutex
	counts map[string]int
	gate   map[string]chan struct{}
}

func newGateFetcher() *gateFetcher {
	return &gateFetcher{counts: map[string]int{}, gate: map[string]chan struct{}{}}
}

func (g *gateFetcher) Usage(ctx context.Context, key string) (Usage, error) {
	g.mu.Lock()
	g.counts[key]++
	gate := g.gate[key]
	g.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return Usage{}, ctx.Err()
		}
	}
	return Usage{Monthly: Window{Status: "ok", Percent: 5}}, nil
}

func (g *gateFetcher) count(key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[key]
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestPollerStopCancelsInflight: Stop must cancel a fetch that is blocked on
// its context instead of waiting for the 30s fetch timeout.
func TestPollerStopCancelsInflight(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	g := newGateFetcher()
	g.gate["k-a"] = make(chan struct{}) // never released
	p := NewPoller(src, g, PollerOptions{Interval: 10 * time.Hour})
	p.Start()
	waitFor(t, 2*time.Second, "blocked fetch to start", func() bool { return g.count("k-a") >= 1 })

	stopped := make(chan struct{})
	go func() { p.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Stop did not return within 100ms while a fetch was in flight")
	}
}

// TestPollerRestartAfterStop: Start/Stop/Start/Stop must not panic and each
// run must poll again.
func TestPollerRestartAfterStop(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	g := newGateFetcher()
	p := NewPoller(src, g, PollerOptions{Interval: 10 * time.Hour})
	for run := 1; run <= 2; run++ {
		before := g.count("k-a")
		p.Start()
		waitFor(t, 2*time.Second, "fetch after restart", func() bool { return g.count("k-a") > before })
		p.Stop()
	}
}

// TestTriggerNotBlockedBySlowAccount: a slow account must not hold up a
// trigger for another account.
func TestTriggerNotBlockedBySlowAccount(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown, "b": StateUnknown},
	}
	g := newGateFetcher()
	release := make(chan struct{})
	defer close(release)
	g.gate["k-a"] = release
	p := NewPoller(src, g, PollerOptions{Interval: 10 * time.Hour})
	p.Start()
	defer p.Stop()
	waitFor(t, 2*time.Second, "slow fetch of a to start", func() bool { return g.count("k-a") >= 1 })

	// Add b only now, so its first fetch can only come from the trigger.
	src.mu.Lock()
	src.accts = append(src.accts, AccountRef{ID: "b", Name: "b", Key: "k-b", Enabled: true})
	src.mu.Unlock()
	p.Trigger("b")
	waitFor(t, 200*time.Millisecond, "trigger for b fetched while a is blocked", func() bool { return g.count("k-b") >= 1 })
}

// TestTriggerDedup: 50 triggers for one account must not cause 50 fetches.
func TestTriggerDedup(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	g := newGateFetcher()
	p := NewPoller(src, g, PollerOptions{Interval: 10 * time.Hour})
	p.Start()
	defer p.Stop()
	waitFor(t, 2*time.Second, "initial poll", func() bool { return g.count("k-a") >= 1 })

	// Barrier: account b is added only now, so its single fetch can only come
	// from the trigger queued after the 50 triggers for a. The queue is FIFO,
	// so once b is fetched every trigger for a has been dispatched. a's
	// dispatch is then settled once it is no longer in flight (the cooldown
	// blocks any later dispatch).
	src.mu.Lock()
	src.accts = append(src.accts, AccountRef{ID: "b", Name: "b", Key: "k-b", Enabled: true})
	src.mu.Unlock()
	for i := 0; i < 50; i++ {
		p.Trigger("a")
	}
	p.Trigger("b")
	waitFor(t, 2*time.Second, "barrier trigger for b fetched", func() bool { return g.count("k-b") >= 1 })
	waitFor(t, 2*time.Second, "fetch for a settled", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return !p.inflight["a"]
	})
	if n := g.count("k-a"); n > 2 {
		t.Fatalf("fetches = %d for 50 triggers, want <= 2", n)
	}
}

// TestPollerForgetsDeletedAccount: backoff and attempt bookkeeping must be
// dropped once the account is gone.
func TestPollerForgetsDeletedAccount(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	f := &fakeFetcher{err: errors.New("boom")}
	p := NewPoller(src, f, PollerOptions{Interval: time.Hour})
	p.pollAccount("a", true)
	p.mu.Lock()
	_, hasBackoff := p.backoff["a"]
	p.mu.Unlock()
	if !hasBackoff {
		t.Fatal("precondition: failed poll should record backoff")
	}

	src.mu.Lock()
	src.accts = nil
	src.mu.Unlock()
	p.pollAccount("a", true)
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.backoff["a"]; ok {
		t.Fatal("backoff entry kept for deleted account")
	}
	if _, ok := p.attemptAt["a"]; ok {
		t.Fatal("attemptAt entry kept for deleted account")
	}
}

// TestSetIntervalLive: SetInterval changes the normal interval without a
// restart and is visible through Interval().
func TestSetIntervalLive(t *testing.T) {
	p := NewPoller(&fakeSource{}, &fakeFetcher{}, PollerOptions{Interval: time.Minute})
	p.SetInterval(30 * time.Second)
	if got := p.Interval(); got != 30*time.Second {
		t.Fatalf("Interval() = %v, want 30s", got)
	}
	p.SetInterval(0) // non-positive values are ignored
	if got := p.Interval(); got != 30*time.Second {
		t.Fatalf("Interval() after SetInterval(0) = %v, want 30s", got)
	}
}
