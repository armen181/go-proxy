package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A tunnel client sends each in-flight request on its own connection, as the
// provider clients do (upstream.ExclusiveTransport).
func TestTunnelClientOneConnectionPerRequest(t *testing.T) {
	var mu sync.Mutex
	addrs := map[string]bool{}
	arrived := make(chan struct{}, 4)
	release := make(chan struct{})
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		addrs[r.RemoteAddr] = true
		mu.Unlock()
		arrived <- struct{}{}
		<-release
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	var once sync.Once
	let := func() { once.Do(func() { close(release) }) }
	t.Cleanup(ts.Close)
	t.Cleanup(let) // runs first: frees held handlers before Close waits on them

	var c transportCache
	base := ts.Client().Transport.(*http.Transport)
	cl := c.get("acct-1", "tunnel-1", base.Clone)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cl.Post(ts.URL, "application/json", strings.NewReader("{}"))
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("requests did not arrive")
		}
	}
	mu.Lock()
	n := len(addrs)
	mu.Unlock()
	let()
	wg.Wait()
	if n != 2 {
		t.Fatalf("2 parallel requests through a tunnel client used %d connections, want 2", n)
	}
}
