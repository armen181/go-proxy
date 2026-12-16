package admin

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestTimeseriesSubSecondBucket: a bucket below one second is refused with
// 400 instead of reaching the bucket arithmetic (a zero-second divisor).
func TestTimeseriesSubSecondBucket(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	for _, bucket := range []string{"1ms", "500ms", "0s", "-5s", "bogus"} {
		resp := authReq(t, http.MethodGet, ts.URL+"/api/stats/timeseries?hours=1&bucket="+bucket, testToken, nil)
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bucket=%s status = %d, want 400: %s", bucket, resp.StatusCode, body)
		}
	}
	resp := authReq(t, http.MethodGet, ts.URL+"/api/stats/timeseries?hours=1&bucket=1s", testToken, nil)
	bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bucket=1s status = %d, want 200", resp.StatusCode)
	}
}

// TestEventsCapAtomic: of 64 concurrent /api/events connects, exactly the cap
// (32) are accepted; the rest are refused with 503 and never subscribe.
func TestEventsCapAtomic(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // releases the accepted streams

	const attempts = 64
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
		refused  int
		start    = make(chan struct{})
	)
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
			req.Header.Set("Authorization", "Bearer "+testToken)
			<-start
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			mu.Lock()
			switch resp.StatusCode {
			case http.StatusOK:
				accepted++
			case http.StatusServiceUnavailable:
				refused++
			}
			mu.Unlock()
			if resp.StatusCode == http.StatusOK {
				<-ctx.Done() // accepted streams stay open until the test ends
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
			}
			resp.Body.Close()
		}()
	}
	close(start)

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		done := accepted+refused == attempts
		mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if accepted != maxEventSubscribers || refused != attempts-maxEventSubscribers {
		t.Fatalf("accepted=%d refused=%d, want %d accepted and %d refused",
			accepted, refused, maxEventSubscribers, attempts-maxEventSubscribers)
	}
}
