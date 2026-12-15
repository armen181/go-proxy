package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// cacheFake answers chat completions with a scripted cached-token figure per
// request (hit = nearly all of the prompt, miss = only the system prompt).
type cacheFake struct {
	mu     sync.Mutex
	hits   int
	misses []bool // per request; beyond the script → hit
}

func (f *cacheFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		i := f.hits
		f.hits++
		miss := i < len(f.misses) && f.misses[i]
		f.mu.Unlock()
		prompt := 100000 + i*1000
		cached := prompt - 500
		if miss {
			cached = 10000
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":%d,"completion_tokens":5,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}}`, prompt, prompt+5, cached)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *cacheFake) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits }

// growingChat is turn n of one conversation the way opencode sends it: the
// previous turn's messages unchanged, then the assistant reply and the new
// user message appended (so every turn starts like the previous one).
func growingChat(n int) string {
	msgs := []any{map[string]any{"role": "system", "content": "sys"}}
	for i := 0; i < n; i++ {
		if i > 0 {
			msgs = append(msgs, map[string]any{"role": "assistant", "content": fmt.Sprintf("a%d", i-1)})
		}
		msgs = append(msgs, map[string]any{"role": "user", "content": fmt.Sprintf("q%d", i)})
	}
	b, _ := json.Marshal(map[string]any{"model": "deepseek-v4.1-flash", "messages": msgs})
	return string(b)
}

func postSession(t *testing.T, url, session, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/open-design/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-opencode-session-id", session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func cacheGuardHarness(t *testing.T, f *cacheFake, cg *config.CacheGuardSettings) (*failoverHarness, *cachewatch.Watcher, *EventBus) {
	t.Helper()
	srv := f.server(t)
	watch := cachewatch.New(cachewatch.DefaultConfig())
	bus := NewEventBus()
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, func(o *Options) {
		odWire(srv.URL)(o)
		o.CacheWatch = watch
		o.Bus = bus
		if cg != nil {
			cfg := config.New()
			cfg.Accounts = []config.Account{odAccount("od1")}
			cfg.Settings.CacheGuard = cg
			live := config.NewLiveConfig(cfg)
			o.Live = live.Get
		}
	})
	return h, watch, bus
}

func TestCacheGuardBlocksSessionAfterRepeatedMisses(t *testing.T) {
	// request 1: hit (the session was fine); requests 2..11: misses.
	f := &cacheFake{misses: []bool{false, true, true, true, true, true, true, true, true, true, true}}
	h, watch, bus := cacheGuardHarness(t, f, nil)
	events, cancel := bus.Subscribe()
	defer cancel()

	for n := 1; n <= 11; n++ {
		if status, body := postSession(t, h.ts.URL, "ses_long", growingChat(n)); status != 200 {
			t.Fatalf("request %d: status %d %s", n, status, body)
		}
	}
	if _, blocked := watch.Blocked("ses_long"); !blocked {
		t.Fatal("session not blocked after 10 misses")
	}
	before := f.count()
	status, body := postSession(t, h.ts.URL, "ses_long", growingChat(12))
	if status != 400 || !strings.Contains(body, "cache_guard_blocked") || !strings.Contains(body, "new session") {
		t.Fatalf("blocked session: status %d body %s", status, body)
	}
	if f.count() != before {
		t.Fatal("a blocked request must not reach the provider")
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type == EventCacheBlocked {
				if !strings.Contains(ev.Message, "ses_long") {
					t.Fatalf("event message %q lacks the session id", ev.Message)
				}
				return
			}
		case <-deadline:
			t.Fatal("no cache.blocked event published")
		}
	}
}

func TestCacheGuardOtherSessionsUnaffectedAndUnblock(t *testing.T) {
	f := &cacheFake{misses: []bool{false, true, true, true, true, true, true, true, true, true, true}}
	h, watch, _ := cacheGuardHarness(t, f, nil)
	for n := 1; n <= 11; n++ {
		postSession(t, h.ts.URL, "ses_long", growingChat(n))
	}
	if _, blocked := watch.Blocked("ses_long"); !blocked {
		t.Fatal("precondition: ses_long blocked")
	}
	if status, _ := postSession(t, h.ts.URL, "ses_other", growingChat(3)); status != 200 {
		t.Fatalf("another session blocked: %d", status)
	}
	if !watch.Unblock("ses_long") {
		t.Fatal("unblock")
	}
	if status, body := postSession(t, h.ts.URL, "ses_long", growingChat(12)); status != 200 {
		t.Fatalf("after unblock: %d %s", status, body)
	}
}

func TestCacheGuardDisabledBySetting(t *testing.T) {
	off := false
	f := &cacheFake{misses: []bool{false, true, true, true, true, true, true, true, true, true, true, true, true}}
	h, watch, _ := cacheGuardHarness(t, f, &config.CacheGuardSettings{Enabled: &off})
	for n := 1; n <= 13; n++ {
		if status, _ := postSession(t, h.ts.URL, "ses_long", growingChat(n)); status != 200 {
			t.Fatalf("request %d blocked with the guard off", n)
		}
	}
	if _, blocked := watch.Blocked("ses_long"); blocked {
		t.Fatal("blocked with the guard off")
	}
}

var _ = upstream.LimitNone // keep import grouping stable across edits
