package quota

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func TestClassifyTransitions(t *testing.T) {
	ok := Usage{
		Rolling: Window{Status: "ok", Percent: 10, ResetsAt: time.Now().Add(time.Hour)},
		Weekly:  Window{Status: "ok", Percent: 20, ResetsAt: time.Now().Add(24 * time.Hour)},
		Monthly: Window{Status: "ok", Percent: 30, ResetsAt: time.Now().Add(24 * 9 * time.Hour)},
	}
	if got := Classify(ok, 0.98); got != StateOK {
		t.Fatalf("Classify(ok) = %v, want ok", got)
	}

	near := ok
	near.Monthly.Percent = 99
	if got := Classify(near, 0.98); got != StateNearLimit {
		t.Fatalf("Classify(near) = %v, want near-limit", got)
	}

	limited := near
	limited.Monthly.Status = "rate-limited"
	limited.Monthly.Percent = 100
	if got := Classify(limited, 0.98); got != StateRateLimited {
		t.Fatalf("Classify(limited) = %v, want rate-limited", got)
	}
}

func TestHardLimitedAndEarliestReset(t *testing.T) {
	u := Usage{
		Rolling: Window{Status: "ok", Percent: 0, ResetsAt: time.Now().Add(2 * time.Hour)},
		Weekly:  Window{Status: "ok", Percent: 5, ResetsAt: time.Now().Add(30 * time.Hour)},
		Monthly: Window{Status: "ok", Percent: 100, ResetsAt: time.Now().Add(9 * 24 * time.Hour)},
	}
	if !u.HardLimited() {
		t.Fatalf("expected hard-limited at 100%%")
	}
	if u.MaxPercent() != 100 {
		t.Fatalf("MaxPercent = %v", u.MaxPercent())
	}
	want := u.Rolling.ResetsAt
	if !u.EarliestReset().Equal(want) {
		t.Fatalf("EarliestReset = %v, want %v", u.EarliestReset(), want)
	}
}

func TestMarkWindowRateLimited(t *testing.T) {
	u := Usage{}
	reset := time.Now().Add(30 * time.Minute)
	u = u.MarkWindowRateLimited(WindowMonthly, reset)
	if u.Monthly.Status != "rate-limited" || u.Monthly.Percent != 100 {
		t.Fatalf("monthly not marked: %+v", u.Monthly)
	}
	if !u.Monthly.ResetsAt.Equal(reset) {
		t.Fatalf("reset not applied")
	}
	if !u.HardLimited() {
		t.Fatalf("should be hard-limited")
	}
}

// --- poller tests with a fake source/fetcher ---

type fakeSource struct {
	mu       sync.Mutex
	accts    []AccountRef
	usages   map[string]Usage
	states   map[string]State
	failures int
}

func (f *fakeSource) PollerAccounts() []AccountRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AccountRef(nil), f.accts...)
}

func (f *fakeSource) ApplyUsage(id string, u Usage) (State, State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev := f.states[id]
	next := Classify(u, 0.98)
	f.usages[id] = u
	f.states[id] = next
	return prev, next
}

func (f *fakeSource) ApplyPollFailure(id string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures++
}

type fakeFetcher struct {
	mu    sync.Mutex
	usage Usage
	err   error
	calls int
	// callErr maps call index → error (for backoff testing)
	callErr map[int]error
}

func (f *fakeFetcher) Usage(ctx context.Context, key string) (Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.callErr != nil {
		if e, ok := f.callErr[f.calls]; ok {
			return Usage{}, e
		}
	}
	if f.err != nil {
		return Usage{}, f.err
	}
	return f.usage, nil
}

func newPollerForTest(src *fakeSource, f *fakeFetcher, opts PollerOptions) *Poller {
	p := NewPoller(src, f, opts)
	return p
}

func TestPollerPollAndEvents(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	f := &fakeFetcher{usage: Usage{Monthly: Window{Status: "ok", Percent: 50, ResetsAt: time.Now().Add(24 * time.Hour)}}}
	var (
		quotaEvents atomic.Int64
		stateMu     sync.Mutex
		stateEvents []string
	)
	p := newPollerForTest(src, f, PollerOptions{
		Interval:     50 * time.Millisecond,
		FastInterval: 10 * time.Millisecond,
		OnQuotaUpdated: func(id string, u Usage) {
			quotaEvents.Add(1)
		},
		OnStateChange: func(id string, prev, next State) {
			stateMu.Lock()
			stateEvents = append(stateEvents, string(prev)+"→"+string(next))
			stateMu.Unlock()
		},
	})
	p.Start()
	defer p.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		src.mu.Lock()
		st := src.states["a"]
		src.mu.Unlock()
		if st == StateOK {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	src.mu.Lock()
	got := src.states["a"]
	src.mu.Unlock()
	if got != StateOK {
		t.Fatalf("state = %v, want ok", got)
	}
	if quotaEvents.Load() == 0 {
		t.Fatalf("no quota.updated events")
	}
	stateMu.Lock()
	events := append([]string(nil), stateEvents...)
	stateMu.Unlock()
	found := false
	for _, s := range events {
		if s == "unknown→ok" {
			found = true
		}
	}
	if !found {
		t.Fatalf("state transition event not emitted: %v", events)
	}
}

// TestPollerPollsDisabledAccounts: a paused account still renders a quota gauge
// in the dashboard/tray, so the poller must refresh it. Regression for a GOAT
// account paused while exhausted that kept reporting 100% monthly for weeks
// after its plan had refreshed.
func TestPollerPollsDisabledAccounts(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "paused", Name: "paused", Key: "k-p", Enabled: false}},
		usages: map[string]Usage{},
		states: map[string]State{"paused": StateUnknown},
	}
	f := &fakeFetcher{usage: Usage{Monthly: Window{Status: "ok", Percent: 77.5, Allowance: 70, ResetsAt: time.Now().Add(24 * time.Hour)}}}
	p := newPollerForTest(src, f, PollerOptions{
		Interval:     50 * time.Millisecond,
		FastInterval: 10 * time.Millisecond,
	})
	p.Start()
	defer p.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		calls := f.calls
		f.mu.Unlock()
		if calls > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	src.mu.Lock()
	got, polled := src.usages["paused"]
	src.mu.Unlock()
	if !polled {
		t.Fatal("disabled account was never polled")
	}
	if got.Monthly.Percent != 77.5 || got.Monthly.Allowance != 70 {
		t.Fatalf("monthly = %+v, want 77.5%% of $70", got.Monthly)
	}
}

// TestPollerTriggerAllIncludesDisabled: the UI's "recheck" button must refresh
// every account it renders, paused ones included.
func TestPollerTriggerAllIncludesDisabled(t *testing.T) {
	src := &fakeSource{
		accts: []AccountRef{
			{ID: "on", Name: "on", Key: "k-on", Enabled: true},
			{ID: "paused", Name: "paused", Key: "k-p", Enabled: false},
		},
		usages: map[string]Usage{},
		states: map[string]State{"on": StateUnknown, "paused": StateUnknown},
	}
	f := &fakeFetcher{usage: Usage{Monthly: Window{Status: "ok", Percent: 10}}}
	p := newPollerForTest(src, f, PollerOptions{Interval: time.Hour, FastInterval: time.Hour})
	p.Start()
	defer p.Stop()

	// The first pollAll runs immediately; wait for both accounts, then drain.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		src.mu.Lock()
		_, a := src.usages["on"]
		_, b := src.usages["paused"]
		src.mu.Unlock()
		if a && b {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Reset the marks so only the TriggerAll pass can set them again.
	src.mu.Lock()
	src.usages = map[string]Usage{}
	src.mu.Unlock()

	p.TriggerAll()

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		src.mu.Lock()
		_, a := src.usages["on"]
		_, b := src.usages["paused"]
		src.mu.Unlock()
		if a && b {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("TriggerAll did not poll every account")
}

func TestPollerFastMode(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	f := &fakeFetcher{usage: Usage{}}
	var fast atomic.Bool
	fast.Store(true)
	p := newPollerForTest(src, f, PollerOptions{
		Interval:     10 * time.Hour, // normal mode never fires
		FastInterval: 50 * time.Millisecond,
		FastMode:     func() bool { return fast.Load() },
	})
	p.Start()
	defer p.Stop()

	// The loop runs on a coarse 1s ticker, so fast mode yields ~1 poll/s;
	// the initial poll plus the first fast tick must give >= 2 calls.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		calls := f.calls
		f.mu.Unlock()
		if calls >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	if calls < 2 {
		t.Fatalf("fast mode did not accelerate polling (calls=%d)", calls)
	}
}

func TestPollerBackoff(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	f := &fakeFetcher{
		callErr: map[int]error{
			1: errors.New("boom"),
			2: errors.New("boom"),
		},
		usage: Usage{Monthly: Window{Status: "ok", Percent: 5}},
	}
	var errs atomic.Int64
	var firstErr, secondErr atomic.Int64 // unix nanos of the first two errors
	recordErr := func() {
		n := errs.Add(1)
		now := time.Now().UnixNano()
		if n == 1 {
			firstErr.Store(now)
		} else if n == 2 {
			secondErr.Store(now)
		}
	}
	p := newPollerForTest(src, f, PollerOptions{
		Interval: 30 * time.Millisecond, // without backoff, retries would be ~30ms apart
		OnError:  func(id string, err error) { recordErr() },
	})
	p.Start()
	defer p.Stop()

	// Both configured failures must surface eventually; the poller's 1s tick
	// plus exponential backoff (base 1s) delays but never drops them.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && errs.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if errs.Load() < 2 {
		t.Fatalf("expected 2 poll errors, got %d", errs.Load())
	}
	// Backoff must have delayed the retry: gap between the two errors is far
	// larger than the 30ms poll interval (>= 500ms proves backoff engaged).
	gap := time.Duration(secondErr.Load()-firstErr.Load()) * time.Nanosecond
	if gap < 500*time.Millisecond {
		t.Fatalf("retry gap = %v, want >= 500ms (backoff should delay retries)", gap)
	}
	// Backoff bookkeeping must be recorded while failures persist.
	p.mu.Lock()
	backoff := p.backoff["a"]
	p.mu.Unlock()
	if backoff <= 0 {
		t.Fatalf("backoff not recorded")
	}

	// Recovery: once the fetcher stops failing (call index 3+), the backoff is
	// cleared and polling resumes.
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		b := p.backoff["a"]
		p.mu.Unlock()
		if b == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	p.mu.Lock()
	backoff = p.backoff["a"]
	p.mu.Unlock()
	if backoff != 0 {
		t.Fatalf("backoff not cleared after recovery, got %v", backoff)
	}
}

func TestPollerTrigger(t *testing.T) {
	src := &fakeSource{
		accts:  []AccountRef{{ID: "a", Name: "a", Key: "k-a", Enabled: true}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	f := &fakeFetcher{usage: Usage{Monthly: Window{Status: "ok", Percent: 10}}}
	p := newPollerForTest(src, f, PollerOptions{Interval: 10 * time.Hour})
	p.Start()
	defer p.Stop()

	// Normal interval is huge; a trigger must cause an immediate poll.
	p.Trigger("a")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		calls := f.calls
		f.mu.Unlock()
		if calls >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if f.calls < 1 {
		t.Fatalf("trigger did not cause an immediate poll")
	}
}

// accountFetcher implements AccountUsageFetcher and records the whole ref.
type accountFetcher struct {
	mu   sync.Mutex
	refs []AccountRef
}

func (f *accountFetcher) Usage(context.Context, string) (Usage, error) {
	return Usage{}, errors.New("Usage should not be called when AccountUsageFetcher is implemented")
}

func (f *accountFetcher) UsageFor(_ context.Context, acct AccountRef) (Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, acct)
	return Usage{Advisory: true, Rolling: Window{Status: "ok", Percent: 40}}, nil
}

// TestPollerPassesControlKey: the poller must use AccountUsageFetcher so the
// Open-Design control key travels with the runtime key.
func TestPollerPassesControlKey(t *testing.T) {
	src := &fakeSource{
		accts: []AccountRef{{
			ID: "od", Name: "OD", Key: "sk-amr-runtime", ControlKey: "vela_ctrl_control",
			Enabled: true, Provider: config.ProviderOpenDesign,
		}},
		usages: map[string]Usage{},
		states: map[string]State{"od": StateUnknown},
	}
	f := &accountFetcher{}
	p := NewPoller(src, f, PollerOptions{OpenDesignFetch: f})
	p.pollAccount("od", true)

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.refs) != 1 {
		t.Fatalf("UsageFor calls = %d, want 1", len(f.refs))
	}
	if f.refs[0].ControlKey != "vela_ctrl_control" {
		t.Fatalf("ref = %+v, want the control key", f.refs[0])
	}
}
