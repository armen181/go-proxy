package trayclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

const testToken = "dev-secret-token-123"

// fakeDaemon serves the two endpoints the client uses. Each stream sends the
// initial state event and then the given events, and ends when the client
// goes away or the stream handler is told to close.
type fakeDaemon struct {
	t          *testing.T
	events     []proxy.Event
	closeAfter bool // end the stream after the events instead of blocking
	ticketCode int  // when set, the ticket endpoint answers with this status

	mu           sync.Mutex
	tickets      map[string]bool
	ticketCalls  int
	streamCalls  int
	badAuth      int
	streamAuthHD []string
	nextTicket   int
}

func newFakeDaemon(t *testing.T, events []proxy.Event) (*fakeDaemon, *httptest.Server) {
	t.Helper()
	f := &fakeDaemon{t: t, events: events, tickets: map[string]bool{}}
	srv := httptest.NewServer(f.mux())
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeDaemon) mux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/sse-ticket", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.ticketCalls++
		f.mu.Unlock()
		if f.ticketCode != 0 {
			w.WriteHeader(f.ticketCode)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			f.mu.Lock()
			f.badAuth++
			f.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.nextTicket++
		tk := fmt.Sprintf("tk-%d", f.nextTicket)
		f.tickets[tk] = true
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ticket": tk, "expiresIn": 60})
	})
	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.streamCalls++
		f.streamAuthHD = append(f.streamAuthHD, r.Header.Get("Authorization"))
		tk := r.URL.Query().Get("ticket")
		ok := f.tickets[tk]
		delete(f.tickets, tk) // single use
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "event: state\ndata: {\"ok\":true}\n\n")
		fl.Flush()
		for _, ev := range f.events {
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
			fl.Flush()
		}
		if f.closeAfter {
			return
		}
		_, _ = fmt.Fprint(w, ": keepalive\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	return mux
}

func (f *fakeDaemon) streams() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.streamCalls
}

func cacheBlocked(msg string) proxy.Event {
	return proxy.Event{Type: proxy.EventCacheBlocked, Message: msg, Time: time.Now()}
}

// logSink collects log lines so tests can check what the client printed.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *logSink) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprintf(format, args...))
}

func (s *logSink) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.lines, "\n")
}

func (s *logSink) count(sub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, l := range s.lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

func runAsync(ctx context.Context, o Options) <-chan error {
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	return done
}

func TestReadsEventsWithTicket(t *testing.T) {
	f, srv := newFakeDaemon(t, []proxy.Event{cacheBlocked("Cache guard blocked session ses_abc")})
	got := make(chan proxy.Event, 4)
	logs := &logSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, Options{
		URL: srv.URL, Token: testToken, Logf: logs.logf,
		Handle: func(ev proxy.Event) { got <- ev },
	})
	select {
	case ev := <-got:
		if ev.Type != proxy.EventCacheBlocked || !strings.Contains(ev.Message, "ses_abc") {
			t.Fatalf("event = %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event received")
	}
	cancel()
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ticketCalls == 0 || f.streamCalls == 0 {
		t.Fatalf("ticket calls = %d, stream calls = %d", f.ticketCalls, f.streamCalls)
	}
	for _, h := range f.streamAuthHD {
		if h != "" {
			t.Fatalf("token sent on the stream request: %q (it must only travel on the ticket request)", h)
		}
	}
}

func TestReconnectsWithBackoff(t *testing.T) {
	f, srv := newFakeDaemon(t, []proxy.Event{cacheBlocked("x")})
	f.closeAfter = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runAsync(ctx, Options{
		URL: srv.URL, Token: testToken, Logf: (&logSink{}).logf,
		Handle:     func(proxy.Event) {},
		MinBackoff: 5 * time.Millisecond, MaxBackoff: 20 * time.Millisecond,
	})
	deadline := time.Now().Add(5 * time.Second)
	for f.streams() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if n := f.streams(); n < 4 {
		t.Fatalf("stream connections = %d, want at least 4 (reconnects)", n)
	}
}

func TestNextBackoffDoublesToCap(t *testing.T) {
	want := []time.Duration{2, 4, 8, 16, 32, 60, 60}
	d := time.Second
	for i, w := range want {
		d = nextBackoff(d, time.Minute)
		if d != w*time.Second {
			t.Fatalf("step %d: got %s, want %s", i, d, w*time.Second)
		}
	}
}

func TestStopsOnCancel(t *testing.T) {
	_, srv := newFakeDaemon(t, nil) // stream stays open
	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, Options{URL: srv.URL, Token: testToken, Logf: (&logSink{}).logf, Handle: func(proxy.Event) {}})
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Run returned nil after cancel")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func TestTokenNeverLogged(t *testing.T) {
	f, srv := newFakeDaemon(t, nil)
	f.ticketCode = http.StatusInternalServerError // forces error lines
	logs := &logSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = Run(ctx, Options{URL: srv.URL, Token: testToken, Logf: logs.logf, Handle: func(proxy.Event) {}, MinBackoff: time.Millisecond})
	if logs.all() == "" {
		t.Fatal("expected some log output to check")
	}
	if strings.Contains(logs.all(), testToken) {
		t.Fatalf("token leaked into logs: %s", logs.all())
	}
}

func TestRefusesRedirectToAnotherHost(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/auth/sse-ticket", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	got := make(chan proxy.Event, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_ = Run(ctx, Options{URL: redirector.URL, Token: testToken, Logf: (&logSink{}).logf,
		Handle: func(ev proxy.Event) { got <- ev }, MinBackoff: time.Millisecond})
	if n := hits.Load(); n != 0 {
		t.Fatalf("redirect target was contacted %d times", n)
	}
	select {
	case ev := <-got:
		t.Fatalf("event from a redirected host: %+v", ev)
	default:
	}
}

func TestUnauthorizedLogsOnceAndRetriesSlowly(t *testing.T) {
	f, srv := newFakeDaemon(t, nil)
	_ = f
	logs := &logSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_ = Run(ctx, Options{URL: srv.URL, Token: "wrong-token", Logf: logs.logf, Handle: func(proxy.Event) {},
		MinBackoff: time.Millisecond, UnauthorizedRetry: 40 * time.Millisecond})
	f.mu.Lock()
	calls := f.ticketCalls
	f.mu.Unlock()
	if calls < 2 || calls > 8 {
		t.Fatalf("ticket attempts = %d, want about one per 40ms over 250ms", calls)
	}
	if n := logs.count("rejected"); n != 1 {
		t.Fatalf("401 logged %d times, want once", n)
	}
}

func TestReadTokenRequires0600(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, []byte("dev-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(good, 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err := ReadToken(good)
	if err != nil || tok != "dev-tok" {
		t.Fatalf("ReadToken(0600) = %q, %v", tok, err)
	}
	loose := filepath.Join(dir, "loose")
	if err := os.WriteFile(loose, []byte("dev-tok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(loose); err == nil || strings.Contains(err.Error(), "dev-tok") {
		t.Fatalf("ReadToken(0644) err = %v, want refusal without the token in it", err)
	}
	if _, err := ReadToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestRunRejectsEmptyTokenAndBadURL(t *testing.T) {
	if err := Run(context.Background(), Options{URL: "http://localhost:4881", Token: ""}); err == nil {
		t.Fatal("empty token accepted")
	}
	if err := Run(context.Background(), Options{URL: "ftp://x", Token: testToken}); err == nil {
		t.Fatal("non-http URL accepted")
	}
}
