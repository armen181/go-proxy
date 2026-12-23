package proxy

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A burst above the account's local concurrency cap queues briefly instead
// of reaching Open-Design and getting tier_limit_exceeded.
func TestOpenDesignLocalConcurrencyQueue(t *testing.T) {
	oldCap, oldWait := openDesignConcurrencyCap, openDesignQueueWait
	openDesignConcurrencyCap = 2
	openDesignQueueWait = 5 * time.Second
	t.Cleanup(func() { openDesignConcurrencyCap, openDesignQueueWait = oldCap, oldWait })

	gate := make(chan struct{})
	entered := make(chan struct{}, 10)
	var inFlight, maxInFlight, hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		entered <- struct{}{}
		<-gate
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChat)
	}))
	t.Cleanup(srv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(srv.URL))

	type result struct {
		status int
		err    error
	}
	one := func() result {
		resp, err := http.Post(h.ts.URL+"/open-design/v1/chat/completions", "application/json", strings.NewReader(chatReq))
		if err != nil {
			return result{err: err}
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return result{status: resp.StatusCode}
	}
	done := make(chan result, 3)
	var wg sync.WaitGroup
	start := func() {
		wg.Add(1)
		go func() { defer wg.Done(); done <- one() }()
	}
	start()
	start()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first two requests did not reach upstream")
		}
	}
	start()
	// The third request must wait in the local queue, not reach upstream.
	select {
	case r := <-done:
		t.Fatalf("third request finished early: %+v", r)
	case <-time.After(100 * time.Millisecond):
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits while capped = %d, want 2", got)
	}
	close(gate)
	wg.Wait()
	close(done)
	n := 0
	for r := range done {
		n++
		if r.err != nil || r.status != 200 {
			t.Fatalf("request %d: %+v, want 200", n, r)
		}
	}
	if n != 3 || hits.Load() != 3 {
		t.Fatalf("done=%d hits=%d, want 3 and 3", n, hits.Load())
	}
	if m := maxInFlight.Load(); m > 2 {
		t.Fatalf("max in flight upstream = %d, want <= 2", m)
	}
}

// Waiting because every account hit the concurrency cap says so, not "out of
// quota".
func TestConcurrencyWaitWording(t *testing.T) {
	reset := time.Now().Add(60 * time.Second).UTC().Truncate(time.Second)
	h, _ := quotaHarness(t, -1, func(n int) (int, string) {
		if n == 1 {
			return http.StatusBadRequest, odConcurrencyAt(reset)
		}
		return http.StatusOK, ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(chatWith("deepseek-v4.1-flash", "sys", "work", true)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want the hold's 200", resp.StatusCode)
	}
	notice := ""
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, "GoProxy:") {
			notice = line
			break
		}
	}
	cancel()
	if !strings.Contains(notice, "concurrency limit") {
		t.Fatalf("notice does not name the concurrency limit: %q", notice)
	}
	if strings.Contains(notice, "out of quota") {
		t.Fatalf("concurrency wait is described as out of quota: %q", notice)
	}
}
