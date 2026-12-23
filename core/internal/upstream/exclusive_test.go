package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// h2Server is an HTTP/2 TLS server that records the client connection of each
// request and holds every request until release is closed.
type h2Server struct {
	ts      *httptest.Server
	mu      sync.Mutex
	addrs   []string
	arrived chan struct{}
	release chan struct{}
	once    sync.Once
}

// let releases the held requests (once; also at cleanup, so a failed check
// never leaves the server waiting on them).
func (s *h2Server) let() { s.once.Do(func() { close(s.release) }) }

func newH2Server(t *testing.T) *h2Server {
	t.Helper()
	s := &h2Server{arrived: make(chan struct{}, 16), release: make(chan struct{})}
	s.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		s.mu.Lock()
		s.addrs = append(s.addrs, r.RemoteAddr)
		s.mu.Unlock()
		s.arrived <- struct{}{}
		<-s.release
		_, _ = w.Write([]byte(r.Proto))
	}))
	s.ts.EnableHTTP2 = true
	s.ts.StartTLS()
	t.Cleanup(s.ts.Close)
	t.Cleanup(s.let) // runs first: frees held handlers before Close waits on them
	return s
}

func (s *h2Server) distinct() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := map[string]bool{}
	for _, a := range s.addrs {
		m[a] = true
	}
	return m
}

// parallel sends n requests at once with cl and waits until the server holds
// all of them.
func (s *h2Server) parallel(t *testing.T, cl *http.Client, n int) *sync.WaitGroup {
	t.Helper()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := cl.Post(s.ts.URL, "application/json", strings.NewReader(`{"x":1}`))
			if err != nil {
				t.Error(err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(b) != "HTTP/2.0" {
				t.Errorf("protocol %q, want HTTP/2.0", b)
			}
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case <-s.arrived:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d requests arrived", i, n)
		}
	}
	return &wg
}

// A plain HTTP/2 transport puts parallel requests on one connection (why
// GoProxy's parallel uploads to Open-Design crawled); the exclusive transport
// gives each its own, and reuses a finished one for the next request.
func TestExclusiveTransportOneConnectionPerRequest(t *testing.T) {
	shared := newH2Server(t)
	wg := shared.parallel(t, shared.ts.Client(), 3)
	shared.let()
	wg.Wait()
	if n := len(shared.distinct()); n != 1 {
		t.Fatalf("plain transport used %d connections, want 1 (the shared connection this works around)", n)
	}

	s := newH2Server(t)
	base := s.ts.Client().Transport.(*http.Transport)
	cl := &http.Client{Transport: NewExclusiveTransport(base.Clone)}
	wg = s.parallel(t, cl, 3)
	if n := len(s.distinct()); n != 3 {
		t.Fatalf("exclusive transport used %d connections for 3 parallel requests, want 3", n)
	}
	s.let()
	wg.Wait()
	before := s.distinct()
	wg = s.parallel(t, cl, 1)
	wg.Wait()
	if after := s.distinct(); len(after) != len(before) {
		t.Fatalf("the next request opened a new connection (%d -> %d); a finished one should be reused", len(before), len(after))
	}
	cl.CloseIdleConnections()
}

// The inference clients send through the exclusive transport.
func TestInferenceClientsUseExclusiveConnections(t *testing.T) {
	for name, do := range map[string]func(hc *http.Client, url string) func(*http.Request) (*http.Response, error){
		"open-design": func(hc *http.Client, url string) func(*http.Request) (*http.Response, error) {
			return NewOpenDesignClientWithClient(url, "", hc).Do
		},
		"opencode": func(hc *http.Client, url string) func(*http.Request) (*http.Response, error) {
			return NewWithClient(url, hc).Do
		},
		"command": func(hc *http.Client, url string) func(*http.Request) (*http.Response, error) {
			return NewCommandClientWithClient(url, hc).Do
		},
	} {
		s := newH2Server(t)
		send := do(s.ts.Client(), s.ts.URL)
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				req, _ := http.NewRequest(http.MethodPost, s.ts.URL, strings.NewReader("{}"))
				resp, err := send(req)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}()
		}
		for i := 0; i < 2; i++ {
			select {
			case <-s.arrived:
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: requests did not arrive", name)
			}
		}
		n := len(s.distinct())
		s.let()
		wg.Wait()
		if n != 2 {
			t.Errorf("%s: 2 parallel requests used %d connections, want 2", name, n)
		}
	}
}
