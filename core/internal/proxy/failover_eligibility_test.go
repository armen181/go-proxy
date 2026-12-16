package proxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// TestFailoverSkipsDisabledAccount: a benched account falls over to the next
// candidate, and a disabled account in the chain is never sent a request.
func TestFailoverSkipsDisabledAccount(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(time.Now().Add(time.Hour))},
		"sk-test-b": {Status: 200, Body: okChat},
		"sk-test-c": {Status: 200, Body: okChat},
	})
	b := odAccount("b")
	b.Enabled = false
	h := newFailoverHarness(t, []config.Account{odAccount("a"), b, odAccount("c")}, odWire(fake.URL))
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-b") != 0 {
		t.Fatalf("disabled account b was sent %d requests", hits("sk-test-b"))
	}
	if hits("sk-test-c") != 1 {
		t.Fatalf("c hits=%d, want 1", hits("sk-test-c"))
	}
}

// TestFailoverSkipsInvalidAccount: an account whose key was rejected is not
// sent requests on failover.
func TestFailoverSkipsInvalidAccount(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(time.Now().Add(time.Hour))},
		"sk-test-b": {Status: 200, Body: okChat},
		"sk-test-c": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b"), odAccount("c")}, odWire(fake.URL))
	h.reg.MarkInvalid("b", "rejected")
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-b") != 0 {
		t.Fatalf("invalid account b was sent %d requests", hits("sk-test-b"))
	}
}

// TestFailoverSkipsCooledDownAccount: an account in cooldown is skipped even
// when the router's chain still lists it.
func TestFailoverSkipsCooledDownAccount(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 402, Body: odInsufficientAt(time.Now().Add(time.Hour))},
		"sk-test-b": {Status: 200, Body: okChat},
		"sk-test-c": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b"), odAccount("c")}, odWire(fake.URL))
	h.reg.MarkCooldown("b", time.Now().Add(time.Hour), "")
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-b") != 0 {
		t.Fatalf("cooled-down account b was sent %d requests", hits("sk-test-b"))
	}
}

// TestCanceledClientDoesNotFailOver: the client goes away while account a is
// still answering. The proxy must stop: no request to b or c, no cooldown on
// a, and one 499 record instead of a 502.
func TestCanceledClientDoesNotFailOver(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		hits[tok]++
		mu.Unlock()
		if tok == "sk-test-a" {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChat))
	})
	fake := httptest.NewServer(mux)
	t.Cleanup(fake.Close)
	t.Cleanup(func() { close(release) }) // runs before fake.Close

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b"), odAccount("c")},
		func(o *Options) { odWire(fake.URL)(o); o.Store = st })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost,
			h.ts.URL+"/open-design/v1/chat/completions", strings.NewReader(chatReq))
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	cancel()
	<-done
	// The request log record is the last thing the handler writes. A buggy
	// failover to b or c would have happened before it, so waiting for the
	// record (instead of sleeping) bounds the check without a fixed delay.
	waitForRecords(t, st, 1)

	mu.Lock()
	defer mu.Unlock()
	if hits["sk-test-b"] != 0 || hits["sk-test-c"] != 0 {
		t.Fatalf("failover after client cancel: b=%d c=%d", hits["sk-test-b"], hits["sk-test-c"])
	}
	if a, _ := h.reg.Get("a"); !a.CooldownUntil.IsZero() || a.Invalid {
		t.Fatalf("account a penalised by a client cancel: cooldown=%v invalid=%v", a.CooldownUntil, a.Invalid)
	}
	recs, _ := st.Log.Recent(0)
	if len(recs) != 1 || recs[0].Status != 499 {
		t.Fatalf("want one 499 record, got %+v", recs)
	}
}

// TestTransportRetryOnlyOnDialErrors: a connection that dies after the request
// was sent (no dial failure) is not retried on the same account; the chain
// moves on to b after a single attempt on a.
func TestTransportRetryOnlyOnDialErrors(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		hits[tok]++
		mu.Unlock()
		if tok == "sk-test-a" {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close() // drop the connection with no response
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okChat))
	})
	fake := httptest.NewServer(mux)
	t.Cleanup(fake.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("a"), odAccount("b")}, odWire(fake.URL))
	if status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["sk-test-a"] != 1 {
		t.Fatalf("a hits=%d, want 1 (no same-account retry after a non-dial error)", hits["sk-test-a"])
	}
}

// TestTransportRetryDialErrorsRetried: a refused dial is retried on the same
// account (two backoffs, about one second) before the chain gives up.
func TestTransportRetryDialErrorsRetried(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String()
	ln.Close()
	h := newFailoverHarness(t, []config.Account{odAccount("a")}, odWire(closed))
	start := time.Now()
	if status, _, _ := h.post(t, "/open-design/v1/chat/completions", chatReq); status != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502", status)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("returned after %v; a dial error must be retried twice (about 1s of backoff)", elapsed)
	}
}
