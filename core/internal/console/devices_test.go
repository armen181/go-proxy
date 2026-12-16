package console

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"
)

// fakeClock is a settable clock for DeviceStore tests. It is never advanced
// from a goroutine other than the test's own.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type issueCall struct {
	userID, label string
}

// fakeIssuer records every call and returns deterministic tokens.
type fakeIssuer struct {
	mu    sync.Mutex
	calls []issueCall
	err   error
}

func (f *fakeIssuer) issue(userID, label string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, issueCall{userID: userID, label: label})
	if f.err != nil {
		return "", "", f.err
	}
	n := len(f.calls)
	return fmt.Sprintf("acc-%s-%d", userID, n), fmt.Sprintf("ref-%s-%d", userID, n), nil
}

func (f *fakeIssuer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newTestStore(t *testing.T) (*DeviceStore, *fakeClock, *fakeIssuer) {
	t.Helper()
	clk := newFakeClock()
	iss := &fakeIssuer{}
	return NewDeviceStore(iss.issue, clk.Now), clk, iss
}

func mustStart(t *testing.T, d *DeviceStore, ip string) (string, string) {
	t.Helper()
	dc, uc, err := d.Start(ip, "opencode/2.5.1")
	if err != nil {
		t.Fatalf("Start(%s): %v", ip, err)
	}
	return dc, uc
}

func TestDeviceFlowPendingThenApproved(t *testing.T) {
	d, clk, iss := newTestStore(t)
	dc, uc := mustStart(t, d, "192.168.5.20")

	if got := d.Poll(dc); got.Status != "pending" {
		t.Fatalf("first poll = %q, want pending", got.Status)
	}
	clk.Advance(3 * time.Second)
	if err := d.Approve(uc, "user-1", "192.168.5.20"); err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if iss.count() != 1 {
		t.Fatalf("issue calls = %d, want 1", iss.count())
	}
	got := d.Poll(dc)
	if got.Status != "approved" {
		t.Fatalf("poll after approve = %q, want approved", got.Status)
	}
	if got.Access != "acc-user-1-1" || got.Refresh != "ref-user-1-1" {
		t.Fatalf("tokens = %q / %q, want the issued pair", got.Access, got.Refresh)
	}
	if iss.calls[0].userID != "user-1" || iss.calls[0].label != "192.168.5.20" {
		t.Fatalf("issue got %+v", iss.calls[0])
	}
	clk.Advance(3 * time.Second)
	again := d.Poll(dc)
	if again.Status != "expired" || again.Access != "" || again.Refresh != "" {
		t.Fatalf("second poll = %+v, want expired with no tokens", again)
	}
	if iss.count() != 1 {
		t.Fatalf("issue calls after re-poll = %d, want still 1", iss.count())
	}
}

func TestDevicePollTooFastIsSlowDown(t *testing.T) {
	d, clk, _ := newTestStore(t)
	dc, _ := mustStart(t, d, "192.168.5.20")

	if got := d.Poll(dc); got.Status != "pending" {
		t.Fatalf("first poll = %q, want pending", got.Status)
	}
	clk.Advance(500 * time.Millisecond)
	if got := d.Poll(dc); got.Status != "slow_down" {
		t.Fatalf("poll within 2s = %q, want slow_down", got.Status)
	}
	clk.Advance(2 * time.Second)
	if got := d.Poll(dc); got.Status != "pending" {
		t.Fatalf("poll after 2s = %q, want pending", got.Status)
	}
}

func TestDeviceDenied(t *testing.T) {
	d, clk, iss := newTestStore(t)
	dc, uc := mustStart(t, d, "192.168.5.20")

	if err := d.Deny(uc); err != nil {
		t.Fatalf("Deny: %v", err)
	}
	clk.Advance(3 * time.Second)
	got := d.Poll(dc)
	if got.Status != "denied" || got.Access != "" || got.Refresh != "" {
		t.Fatalf("poll after deny = %+v, want denied with no tokens", got)
	}
	if iss.count() != 0 {
		t.Fatalf("issue calls = %d after deny, want 0", iss.count())
	}
	clk.Advance(3 * time.Second)
	if got := d.Poll(dc); got.Status != "expired" {
		t.Fatalf("poll after denied result = %q, want expired", got.Status)
	}
	if err := d.Deny("ZZZZ-ZZZZ"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Deny unknown = %v, want ErrNotFound", err)
	}
}

func TestDeviceCodeExpiresAfterTenMinutes(t *testing.T) {
	d, clk, iss := newTestStore(t)
	dc, uc := mustStart(t, d, "192.168.5.20")

	clk.Advance(599 * time.Second)
	if got := d.Poll(dc); got.Status != "pending" {
		t.Fatalf("poll at 599s = %q, want pending", got.Status)
	}
	if len(d.List()) != 1 {
		t.Fatalf("List at 599s = %d, want 1", len(d.List()))
	}
	clk.Advance(2 * time.Second) // now 601s
	if got := d.Poll(dc); got.Status != "expired" {
		t.Fatalf("poll at 601s = %q, want expired", got.Status)
	}
	if err := d.Approve(uc, "user-1", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Approve expired code = %v, want ErrNotFound", err)
	}
	if iss.count() != 0 {
		t.Fatalf("issue calls = %d for expired code, want 0", iss.count())
	}
	if len(d.List()) != 0 {
		t.Fatalf("List after expiry = %d, want 0", len(d.List()))
	}
}

func TestDeviceStartRateLimitedPerIP(t *testing.T) {
	d, clk, _ := newTestStore(t)
	for i := 0; i < 10; i++ {
		if _, _, err := d.Start("192.168.5.20", "ua"); err != nil {
			t.Fatalf("start %d from one IP: %v", i+1, err)
		}
	}
	if _, _, err := d.Start("192.168.5.20", "ua"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("11th start within a minute = %v, want ErrRateLimited", err)
	}
	if _, _, err := d.Start("192.168.5.99", "ua"); err != nil {
		t.Fatalf("start from another IP: %v", err)
	}
	clk.Advance(61 * time.Second)
	if _, _, err := d.Start("192.168.5.20", "ua"); err != nil {
		t.Fatalf("start after the minute window: %v", err)
	}
}

func TestDevicePendingCappedAtFifty(t *testing.T) {
	d, clk, _ := newTestStore(t)
	for i := 0; i < 50; i++ {
		// Distinct IPs so the per-IP limit does not interfere.
		if _, _, err := d.Start(fmt.Sprintf("10.0.%d.%d", i/200, i%200+1), "ua"); err != nil {
			t.Fatalf("start %d: %v", i+1, err)
		}
	}
	if _, _, err := d.Start("10.9.9.9", "ua"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("51st pending start = %v, want ErrRateLimited", err)
	}
	if got := len(d.List()); got != 50 {
		t.Fatalf("List = %d, want 50", got)
	}
	clk.Advance(10*time.Minute + time.Second)
	if _, _, err := d.Start("10.9.9.9", "ua"); err != nil {
		t.Fatalf("start after all expired: %v", err)
	}
	if got := len(d.List()); got != 1 {
		t.Fatalf("List after pruning = %d, want 1", got)
	}
}

func TestUserCodeFormat(t *testing.T) {
	d, _, _ := newTestStore(t)
	re := regexp.MustCompile(`^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`)
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		dc, uc := mustStart(t, d, fmt.Sprintf("10.1.0.%d", i+1))
		if !re.MatchString(uc) {
			t.Fatalf("user code %q does not match XXXX-XXXX", uc)
		}
		if len(dc) != 64 {
			t.Fatalf("device code length = %d, want 64 hex chars", len(dc))
		}
		seen[uc] = true
	}
	if len(seen) < 20 {
		t.Fatalf("got %d distinct user codes from 20 starts", len(seen))
	}
}

func TestApproveUnknownCode(t *testing.T) {
	d, _, iss := newTestStore(t)
	if err := d.Approve("ABCD-EFGH", "user-1", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Approve unknown = %v, want ErrNotFound", err)
	}
	if iss.count() != 0 {
		t.Fatalf("issue calls = %d for unknown code, want 0", iss.count())
	}
}

func TestApproveTwiceIssuesOnce(t *testing.T) {
	d, _, iss := newTestStore(t)
	_, uc := mustStart(t, d, "192.168.5.20")
	if err := d.Approve(uc, "user-1", "x"); err != nil {
		t.Fatalf("first Approve: %v", err)
	}
	if err := d.Approve(uc, "user-1", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Approve = %v, want ErrNotFound", err)
	}
	if iss.count() != 1 {
		t.Fatalf("issue calls = %d, want 1", iss.count())
	}
}

func TestApproveIssueErrorKeepsPending(t *testing.T) {
	d, _, iss := newTestStore(t)
	dc, uc := mustStart(t, d, "192.168.5.20")
	iss.err = errors.New("disk full")
	if err := d.Approve(uc, "user-1", "x"); err == nil {
		t.Fatal("Approve with failing issue returned nil")
	}
	if len(d.List()) != 1 {
		t.Fatalf("List after failed approve = %d, want 1 (still pending)", len(d.List()))
	}
	iss.err = nil
	if err := d.Approve(uc, "user-1", "x"); err != nil {
		t.Fatalf("retry Approve: %v", err)
	}
	if got := d.Poll(dc); got.Status != "approved" {
		t.Fatalf("poll after retry = %q, want approved", got.Status)
	}
}

func TestListOldestFirstWithDetails(t *testing.T) {
	d, clk, _ := newTestStore(t)
	mustStart(t, d, "192.168.5.20")
	clk.Advance(time.Minute)
	dc2, _, err := d.Start("192.168.5.30", "phone-ua")
	if err != nil {
		t.Fatal(err)
	}
	_ = dc2
	list := d.List()
	if len(list) != 2 {
		t.Fatalf("List = %d, want 2", len(list))
	}
	if list[0].IP != "192.168.5.20" || list[1].IP != "192.168.5.30" {
		t.Fatalf("order = %s, %s; want oldest first", list[0].IP, list[1].IP)
	}
	if list[1].UserAgent != "phone-ua" {
		t.Fatalf("UserAgent = %q", list[1].UserAgent)
	}
	if got := list[0].Expires.Sub(list[0].Created); got != 10*time.Minute {
		t.Fatalf("lifetime = %v, want 10m", got)
	}
}

func TestOnStartHookFires(t *testing.T) {
	d, _, _ := newTestStore(t)
	var got []Pending
	d.OnStart(func(p Pending) { got = append(got, p) })
	_, uc := mustStart(t, d, "192.168.5.20")
	if len(got) != 1 || got[0].UserCode != uc || got[0].IP != "192.168.5.20" {
		t.Fatalf("hook got %+v, want one pending for %s", got, uc)
	}
}

func TestDeviceStoreConcurrentUse(t *testing.T) {
	d, _, iss := newTestStore(t)
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*4)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ip := fmt.Sprintf("10.2.0.%d", w+1)
			dc, uc, err := d.Start(ip, "ua")
			if err != nil {
				errs <- err
				return
			}
			d.Poll(dc)
			d.List()
			if err := d.Approve(uc, fmt.Sprintf("user-%d", w), ip); err != nil {
				errs <- err
				return
			}
			d.Poll(dc)
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent call failed: %v", err)
	}
	if iss.count() != workers {
		t.Fatalf("issue calls = %d, want %d", iss.count(), workers)
	}
}

// TestApproveDoesNotBlockPolls: the issue function persists config and may be
// slow. While it runs, polls and listings must still answer, and a second
// Approve must return ErrNotFound.
func TestApproveDoesNotBlockPolls(t *testing.T) {
	clk := newFakeClock()
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	issue := func(userID, label string) (string, string, error) {
		started <- struct{}{}
		<-gate
		return "acc", "ref", nil
	}
	d := NewDeviceStore(issue, clk.Now)
	dc, uc := mustStart(t, d, "192.168.5.20")

	first := make(chan error, 1)
	go func() { first <- d.Approve(uc, "user-1", "x") }()
	<-started

	answered := make(chan struct{})
	go func() {
		_ = d.Poll(dc)
		_ = d.List()
		_ = d.Approve(uc, "user-1", "x")
		close(answered)
	}()
	select {
	case <-answered:
	case <-time.After(2 * time.Second):
		close(gate)
		t.Fatal("Poll, List or a second Approve blocked while the issue ran")
	}

	close(gate)
	if err := <-first; err != nil {
		t.Fatalf("Approve: %v", err)
	}
	clk.Advance(pollInterval)
	if got := d.Poll(dc); got.Status != PollApproved || got.Access != "acc" {
		t.Fatalf("poll after approve = %+v, want approved with the issued tokens", got)
	}
}

// TestApproveDroppedWhenDeniedOrExpiredMeanwhile: a sign-in denied or expired
// while its issue runs gets no tokens, and Approve reports ErrNotFound.
func TestApproveDroppedWhenDeniedOrExpiredMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(d *DeviceStore, clk *fakeClock, uc string)
	}{
		{"denied", func(d *DeviceStore, _ *fakeClock, uc string) { _ = d.Deny(uc) }},
		{"expired", func(_ *DeviceStore, clk *fakeClock, _ string) { clk.Advance(codeLifetime) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newFakeClock()
			var d *DeviceStore
			var uc string
			issue := func(userID, label string) (string, string, error) {
				tc.change(d, clk, uc)
				return "acc", "ref", nil
			}
			d = NewDeviceStore(issue, clk.Now)
			var dc string
			dc, uc = mustStart(t, d, "192.168.5.20")
			if err := d.Approve(uc, "user-1", "x"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Approve = %v, want ErrNotFound", err)
			}
			if got := d.Poll(dc); got.Status == PollApproved || got.Access != "" {
				t.Fatalf("poll = %+v, want no tokens", got)
			}
		})
	}
}
