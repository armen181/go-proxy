package proxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
)

// busyHarness is a set of Open-Design accounts (and an OpenCode one named
// "oc") that serve one request each at a time. A request stays in flight until
// its gate gets a value.
func busyHarness(t *testing.T, wait time.Duration, ids ...string) (h *failoverHarness, st *store.Store, gates map[string]chan struct{}, entered chan string) {
	t.Helper()
	oldCap, oldWait, oldCheck := openDesignConcurrencyCap, openDesignQueueWait, quotaRecheck
	openDesignConcurrencyCap, openDesignQueueWait, quotaRecheck = 1, wait, 20*time.Millisecond
	t.Cleanup(func() { openDesignConcurrencyCap, openDesignQueueWait, quotaRecheck = oldCap, oldWait, oldCheck })
	gates, entered = map[string]chan struct{}{}, make(chan string, 20)
	handlers := map[string]http.HandlerFunc{}
	var accts []config.Account
	for _, id := range ids {
		gate := make(chan struct{}, 20)
		gates[id] = gate
		handlers[id] = func(w http.ResponseWriter, r *http.Request) {
			entered <- id
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, strings.Replace(okChat, "hello", "from "+id, 1))
		}
		if id == "oc" {
			accts = append(accts, ocAccount(id))
		} else {
			accts = append(accts, odAccount(id))
		}
	}
	srv, _ := replyFake(t, handlers)
	h, st = replyHarness(t, accts, srv.URL)
	return h, st, gates, entered
}

type postResult struct {
	status int
	body   string
	header http.Header
	took   time.Duration
}

func (h *failoverHarness) postAsync(t *testing.T, body string) chan postResult {
	out := make(chan postResult, 1)
	go func() {
		began := time.Now()
		status, b, hdr := h.post(t, "/open-design/v1/chat/completions", body)
		out <- postResult{status, b, hdr, time.Since(began)}
	}()
	return out
}

func wantEntered(t *testing.T, entered chan string, id string) {
	t.Helper()
	select {
	case got := <-entered:
		if got != id {
			t.Fatalf("request went to %s, want %s", got, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no request reached %s", id)
	}
}

func wantFrom(t *testing.T, res chan postResult, id string) {
	t.Helper()
	select {
	case r := <-res:
		if r.status != 200 || !strings.Contains(r.body, "from "+id) {
			t.Fatalf("status %d body %s, want the answer from %s", r.status, r.body, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no answer from %s", id)
	}
}

// A busy account does not hold a request up while another one is idle, and
// when all are busy the first one that is free takes it.
func TestBusyAccountsShareRequests(t *testing.T) {
	h, st, gates, entered := busyHarness(t, 20*time.Second, "a", "b", "c")
	first := h.postAsync(t, chatReq)
	wantEntered(t, entered, "a")
	second := h.postAsync(t, chatReq)
	wantEntered(t, entered, "b")
	third := h.postAsync(t, chatReq)
	wantEntered(t, entered, "c")
	fourth := h.postAsync(t, chatReq)
	select {
	case id := <-entered:
		t.Fatalf("a fourth request reached the busy account %s", id)
	case <-time.After(80 * time.Millisecond):
	}
	gates["b"] <- struct{}{} // neither the first nor the last in the order
	wantFrom(t, second, "b")
	if rec := waitRecord(t, st); rec.AccountID != "b" || len(rec.Tries) != 1 || rec.Tries[0].AccountID != "b" {
		t.Errorf("record names account %q, tries %+v; want b", rec.AccountID, rec.Tries)
	}
	wantEntered(t, entered, "b")
	for _, id := range []string{"a", "b", "c"} {
		gates[id] <- struct{}{}
	}
	wantFrom(t, first, "a")
	wantFrom(t, third, "c")
	wantFrom(t, fourth, "b")
}

// When every account stays busy, a request without streaming gets a 429 that
// says so and is worth repeating soon. No account is benched for it.
func TestAllBusyIsAShortWaitNotAnError(t *testing.T) {
	old := quotaHoldMax
	quotaHoldMax = 60 * time.Millisecond
	t.Cleanup(func() { quotaHoldMax = old })
	h, st, gates, entered := busyHarness(t, 30*time.Millisecond, "a", "b")
	bus := NewEventBus()
	h.srv.opts.Bus = bus
	events, stop := bus.Subscribe()
	defer stop()
	first, second := h.postAsync(t, chatReq), h.postAsync(t, chatReq)
	<-entered
	<-entered
	r := <-h.postAsync(t, chatReq)
	if r.status != http.StatusTooManyRequests || r.header.Get("Retry-After") != "5" ||
		!strings.Contains(r.body, "busy") || strings.Contains(r.body, "quota") {
		t.Errorf("status %d, Retry-After %q, body %s; want a 429 that says busy", r.status, r.header.Get("Retry-After"), r.body)
	}
	for _, id := range []string{"a", "b"} {
		if a, _ := h.reg.Get(id); !a.CooldownUntil.IsZero() {
			t.Errorf("%s is benched for being busy", id)
		}
	}
	if rec := waitRecord(t, st); rec.Status != http.StatusTooManyRequests || !strings.Contains(rec.Error, "busy") {
		t.Errorf("record = %d %q", rec.Status, rec.Error)
	}
	for len(events) > 0 {
		if e := <-events; e.Type == EventAllLimited {
			t.Errorf("busy accounts raised the out-of-quota alert: %s", e.Message)
		}
	}
	gates["a"] <- struct{}{}
	gates["b"] <- struct{}{}
	<-first
	<-second
}

// A stream waits as long as it takes and then continues by itself.
func TestStreamWaitsWhileAllAreBusy(t *testing.T) {
	h, _, gates, entered := busyHarness(t, 30*time.Millisecond, "a")
	first := h.postAsync(t, chatReq)
	wantEntered(t, entered, "a")
	second := h.postAsync(t, strings.Replace(chatReq, `"stream":false`, `"stream":true`, 1))
	time.Sleep(150 * time.Millisecond) // several rounds of waiting
	gates["a"] <- struct{}{}
	wantFrom(t, first, "a")
	wantEntered(t, entered, "a")
	gates["a"] <- struct{}{}
	r := <-second
	if r.status != 200 || !strings.Contains(r.body, "from a") || !strings.Contains(r.body, "busy") || strings.Contains(r.body, "out of quota") {
		t.Errorf("status %d body %s; want a note that all are busy, then the answer", r.status, r.body)
	}
	if n := strings.Count(r.body, "GoProxy:"); n != 1 {
		t.Errorf("%d notes, want 1", n)
	}
}

// Busy accounts of the pinned provider give way to another provider's account
// after one queue wait, not one per account.
func TestBusyProviderFallsBackToAnother(t *testing.T) {
	h, _, gates, entered := busyHarness(t, 200*time.Millisecond, "a", "b", "c", "oc")
	var others []chan postResult
	for range 3 {
		others = append(others, h.postAsync(t, chatReq))
		<-entered
	}
	began := time.Now()
	last := h.postAsync(t, chatReq)
	wantEntered(t, entered, "oc")
	if took := time.Since(began); took > 500*time.Millisecond {
		t.Errorf("the fallback was asked after %v, want one queue wait of 200 ms", took)
	}
	for _, id := range []string{"a", "b", "c", "oc"} {
		gates[id] <- struct{}{}
	}
	wantFrom(t, last, "oc")
	for _, r := range others {
		<-r
	}
}

// An account that failed is free again while the next one answers.
func TestBusySlotIsReturnedOnFailover(t *testing.T) {
	old := openDesignConcurrencyCap
	openDesignConcurrencyCap = 1
	t.Cleanup(func() { openDesignConcurrencyCap = old })
	var h *failoverHarness
	srv, _ := replyFake(t, map[string]http.HandlerFunc{
		"a": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "broken", http.StatusInternalServerError) },
		"b": func(w http.ResponseWriter, _ *http.Request) {
			if _, release, err := h.srv.odSlots.take(context.Background(), []string{"a"}, 0); err != nil {
				t.Errorf("a still holds its slot while b answers: %v", err)
			} else {
				release()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okChat)
		},
	})
	h, _ = replyHarness(t, []config.Account{odAccount("a"), odAccount("b")}, srv.URL)
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
}

// The slot is free again after every kind of end: an answer, an error, a
// client that left.
func TestBusySlotIsAlwaysReturned(t *testing.T) {
	h, _, gates, entered := busyHarness(t, 2*time.Second, "a")
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+"/open-design/v1/chat/completions", strings.NewReader(chatReq))
	gone := make(chan struct{})
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
		close(gone)
	}()
	wantEntered(t, entered, "a")
	cancel()
	<-gone
	for range 3 {
		res := h.postAsync(t, chatReq)
		wantEntered(t, entered, "a")
		gates["a"] <- struct{}{}
		wantFrom(t, res, "a")
	}
}

// The wording follows the reason the accounts are benched for, also when this
// request never tried one of them.
func TestWaitNamesTheRealReason(t *testing.T) {
	for reason, want := range map[string]string{
		"rate limited":      "rate-limited",
		"concurrency limit": "busy",
		"quota exhausted":   "out of quota",
	} {
		t.Run(reason, func(t *testing.T) {
			h, _ := quotaHarness(t, -1, nil)
			h.reg.MarkBenched("od1", time.Now().Add(200*time.Millisecond), quota.WindowName(""), reason)
			_, body, _, _ := quotaPost(t, h, context.Background(), true)
			if !strings.Contains(body, "GoProxy: all accounts are "+want) {
				t.Errorf("note does not say %q: %s", want, body)
			}
		})
	}
}

// A request without streaming never waits longer than quotaHoldMax in all, also
// after a queue wait: opencode leaves after 5 minutes.
func TestPlainRequestWaitCountsFromItsStart(t *testing.T) {
	s := &Server{}
	cfg := config.New()
	start := time.Now().Add(-10 * time.Minute)
	q := s.newQuotaWait(cfg, nil, false, true, "m", "m", "/v1/chat/completions", start)
	if got, want := q.waitLimit(), start.Add(quotaHoldMax); !got.Equal(want) {
		t.Errorf("limit = %v, want %v", got, want)
	}
	q.stream = true
	if got, want := q.waitLimit(), start.Add(cfg.Settings.QuotaWait()); !got.Equal(want) {
		t.Errorf("stream limit = %v, want %v", got, want)
	}
}

// A request that finds GoProxy shutting down gets an answer it can repeat,
// never an empty 200.
func TestQuotaWaitDuringShutdownIsNotAnEmptyAnswer(t *testing.T) {
	h, _ := quotaHarness(t, -1, nil)
	benchFor(h, time.Minute)
	h.srv.BeginShutdown()
	for _, stream := range []bool{true, false} {
		status, body, hdr, _ := quotaPost(t, h, context.Background(), stream)
		if status != http.StatusServiceUnavailable || hdr.Get("Retry-After") == "" || !strings.Contains(body, "restarting") {
			t.Errorf("stream=%v: status %d body %q, want a 503 to repeat", stream, status, body)
		}
	}
}

// "All accounts limited" is announced when the wait starts, not when it is
// over, and once per model until an account has served that model again.
func TestAllLimitedIsAnnouncedOnceWhenTheWaitStarts(t *testing.T) {
	h, _ := quotaHarness(t, -1, nil)
	bus := NewEventBus()
	h.srv.opts.Bus = bus
	events, stop := bus.Subscribe()
	defer stop()
	limited := func() (n int, until time.Time) {
		for {
			select {
			case e := <-events:
				if e.Type == EventAllLimited {
					n++
					until = e.Until
				}
			case <-time.After(60 * time.Millisecond):
				return n, until
			}
		}
	}
	round := func() {
		t.Helper()
		benchFor(h, 500*time.Millisecond)
		out := make(chan struct{}, 2)
		for range 2 {
			go func() {
				quotaPost(t, h, context.Background(), true)
				out <- struct{}{}
			}()
		}
		if n, until := limited(); n != 1 || !until.After(time.Now()) {
			t.Errorf("%d events while two requests wait (until %v), want 1 with the time it ends", n, until)
		}
		<-out
		<-out
	}
	round()
	if n, _ := limited(); n != 0 {
		t.Errorf("%d more events after the wait, want 0", n)
	}
	round()
}

// The account that broke off is the story, not the full account asked after it.
func TestBrokenReplyThenFullAccountReportsTheBreak(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{
		"a": sse(true, rwRole),
		"b": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"GoUsageLimitError","message":"limit reached"}}`)
		},
	})
	h, _ := replyHarness(t, []config.Account{ocAccount("a"), ocAccount("b")}, srv.URL)
	if status, body, _ := h.post(t, routeChat.path, routeChat.body); status != http.StatusBadGateway || strings.Contains(body, "quota") {
		t.Errorf("status %d body %s, want a 502 with the broken reply", status, body)
	}
}
