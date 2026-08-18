package vision

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- RecordCache ---

func TestCacheGetPutRoundTrip(t *testing.T) {
	c := NewRecordCache()
	c.Put("gpt-5.6-luna", "low", "acct-1", "url1", "what is this?", "evidence1")
	if got := c.Get("gpt-5.6-luna", "low", "acct-1", "url1", "what is this?"); got != "evidence1" {
		t.Fatalf("get = %q", got)
	}
	// Different question → miss (appends a new reading).
	if got := c.Get("gpt-5.6-luna", "low", "acct-1", "url1", "other?"); got != "" {
		t.Fatalf("other question hit = %q, want miss", got)
	}
	c.Put("gpt-5.6-luna", "low", "acct-1", "url1", "other?", "evidence2")
	if got := c.Get("gpt-5.6-luna", "low", "acct-1", "url1", "other?"); got != "evidence2" {
		t.Fatalf("other question after put = %q", got)
	}
	// Re-put same question replaces.
	c.Put("gpt-5.6-luna", "low", "acct-1", "url1", "what is this?", "evidence1b")
	if got := c.Get("gpt-5.6-luna", "low", "acct-1", "url1", "what is this?"); got != "evidence1b" {
		t.Fatalf("replaced = %q", got)
	}
}

func TestCacheKeyIncludesAccount(t *testing.T) {
	c := NewRecordCache()
	c.Put("gpt-5.6-luna", "low", "acct-1", "url1", "q", "ev1")
	// Same url+question, different account → miss (never replay another
	// account's spend).
	if got := c.Get("gpt-5.6-luna", "low", "acct-2", "url1", "q"); got != "" {
		t.Fatalf("cross-account hit = %q, want miss", got)
	}
}

func TestCacheTTLExpiry(t *testing.T) {
	c := NewRecordCache()
	base := time.Now()
	c.now = func() time.Time { return base }
	c.Put("m", "low", "a", "url", "q", "ev")
	// Advance past the 1h TTL.
	c.now = func() time.Time { return base.Add(2 * time.Hour) }
	if got := c.Get("m", "low", "a", "url", "q"); got != "" {
		t.Fatalf("expired entry hit = %q", got)
	}
}

func TestCacheLRUEviction(t *testing.T) {
	c := NewRecordCache()
	// The byte cap is 8MB — to force eviction cheaply, add 129 URLs with
	// tiny evidence (entry cap 128).
	for i := 0; i < 129; i++ {
		url := "url-" + itoa(i)
		c.Put("m", "low", "a", url, "q", "ev")
	}
	if n, _ := c.Stats(); n > cacheMaxEntries {
		t.Fatalf("entries = %d, want <= %d", n, cacheMaxEntries)
	}
	// The first URL should be evicted (LRU).
	if got := c.Get("m", "low", "a", "url-0", "q"); got != "" {
		t.Fatalf("LRU entry not evicted: %q", got)
	}
	// A recently-used URL survives.
	if got := c.Get("m", "low", "a", "url-128", "q"); got == "" {
		t.Fatalf("recent entry evicted")
	}
}

func TestCacheInFlightDedup(t *testing.T) {
	c := NewRecordCache()
	ent1, leader1 := c.ReadOrWait("m", "low", "a", "url", "q")
	ent2, leader2 := c.ReadOrWait("m", "low", "a", "url", "q")
	if !leader1 || leader2 {
		t.Fatalf("leader flags = %v %v, want true false", leader1, leader2)
	}
	// Leader finishes; both waiters get the same evidence.
	go func() { c.Finish("m", "low", "a", "url", "q", "shared") }()
	got1 := c.WaitResult(ent1)
	got2 := c.WaitResult(ent2)
	if got1 != "shared" || got2 != "shared" {
		t.Fatalf("dedup results = %q %q", got1, got2)
	}
}

// --- bridge cache integration ---

func TestBridgeSecondTurnCacheHit(t *testing.T) {
	calls := 0
	srv := fakeOpenAI(t, 200, `{"choices":[{"message":{"content":"## Summary\nchart\n## Identification\nx\n## Text\n(no text)\n## Layout\n- c\n## Data\nA\n## Uncertain\n(nothing)"}}]}`, func(_ *http.Request, _ []byte) {
		calls++
	})
	cl := newTestOpenClient(t, srv.URL)
	rd, acctID := readerWithAccount(t, cl)
	b := &Bridge{
		Enabled:    true,
		Capability: func(m string) bool { return false },
		Reader:     rd,
		Cache:      NewRecordCache(),
		Resolve: func() (Engine, error) {
			return Engine{AccountID: acctID, Model: "gpt-5.6-luna"}, nil
		},
	}
	body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[{"type":"text","text":"what chart?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`

	out1, s1 := b.MaybeBridge(context.Background(), "deepseek-v4-flash", []byte(body))
	if !s1.Bridged || s1.Reads != 1 || s1.CacheHits != 0 {
		t.Fatalf("turn1 stats = %+v", s1)
	}
	if !strings.Contains(string(out1), "IMAGE EVIDENCE") {
		t.Fatalf("turn1 missing evidence")
	}

	out2, s2 := b.MaybeBridge(context.Background(), "deepseek-v4-flash", []byte(body))
	if s2.CacheHits != 1 || s2.Reads != 0 {
		t.Fatalf("turn2 stats = %+v (want cache hit, no engine call)", s2)
	}
	if calls != 1 {
		t.Fatalf("engine calls = %d, want 1 (cache hit on turn 2)", calls)
	}
	if string(out2) != string(out1) {
		t.Fatalf("cached evidence differs from turn 1")
	}
}

func TestBridgeDifferentQuestionRefetches(t *testing.T) {
	calls := 0
	srv := fakeOpenAI(t, 200, `{"choices":[{"message":{"content":"## Summary\ns\n## Identification\nx\n## Text\n(no text)\n## Layout\n- c\n## Data\nA\n## Uncertain\n(nothing)"}}]}`, func(_ *http.Request, _ []byte) {
		calls++
	})
	cl := newTestOpenClient(t, srv.URL)
	rd, acctID := readerWithAccount(t, cl)
	b := &Bridge{
		Enabled:    true,
		Capability: func(m string) bool { return false },
		Reader:     rd,
		Cache:      NewRecordCache(),
		Resolve: func() (Engine, error) {
			return Engine{AccountID: acctID, Model: "gpt-5.6-luna"}, nil
		},
	}
	bodyQ1 := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[{"type":"text","text":"q1"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`
	bodyQ2 := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[{"type":"text","text":"q2"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`
	b.MaybeBridge(context.Background(), "deepseek-v4-flash", []byte(bodyQ1))
	_, s2 := b.MaybeBridge(context.Background(), "deepseek-v4-flash", []byte(bodyQ2))
	if s2.CacheHits != 0 || s2.Reads != 1 {
		t.Fatalf("different question should refetch: %+v", s2)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestBridgeConcurrentDedup(t *testing.T) {
	calls := 0
	var mu sync.Mutex
	srv := fakeOpenAI(t, 200, `{"choices":[{"message":{"content":"## Summary\ns\n## Identification\nx\n## Text\n(no text)\n## Layout\n- c\n## Data\nA\n## Uncertain\n(nothing)"}}]}`, func(_ *http.Request, _ []byte) {
		mu.Lock()
		calls++
		mu.Unlock()
	})
	cl := newTestOpenClient(t, srv.URL)
	rd, acctID := readerWithAccount(t, cl)
	b := &Bridge{
		Enabled:    true,
		Capability: func(m string) bool { return false },
		Reader:     rd,
		Cache:      NewRecordCache(),
		Resolve: func() (Engine, error) {
			return Engine{AccountID: acctID, Model: "gpt-5.6-luna"}, nil
		},
	}
	body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":[{"type":"text","text":"q"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.MaybeBridge(context.Background(), "deepseek-v4-flash", []byte(body))
		}()
	}
	wg.Wait()
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("concurrent engine calls = %d, want 1 (in-flight dedup)", n)
	}
}
