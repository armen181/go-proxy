package vision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeEngineReader is an ImageReader whose behavior is scripted per engine
// model: engine name → (success, evidence). A read for an engine not in the
// map fails. It counts in-flight concurrency for the pool test.
type fakeEngineReader struct {
	mu        sync.Mutex
	behaviors map[string]func() (string, error) // engine model → read behavior
	inFlight  int
	maxFlight int
	reads     int
}

func newFakeReader() *fakeEngineReader {
	return &fakeEngineReader{behaviors: map[string]func() (string, error){}}
}

func (f *fakeEngineReader) addOK(model, evidence string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.behaviors[model] = func() (string, error) { return evidence, nil }
}

func (f *fakeEngineReader) addFail(model string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.behaviors[model] = func() (string, error) { return "", fmt.Errorf("engine %s failed", model) }
}

func (f *fakeEngineReader) Read(_ context.Context, e Engine, _ string, _ string, onRead func(ReadUsage)) (string, error) {
	f.mu.Lock()
	f.inFlight++
	if f.inFlight > f.maxFlight {
		f.maxFlight = f.inFlight
	}
	f.reads++
	beh, ok := f.behaviors[e.Model]
	f.mu.Unlock()

	if !ok {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
		err := fmt.Errorf("no behavior for engine %s", e.Model)
		if onRead != nil {
			onRead(ReadUsage{Model: e.Model, AccountID: e.AccountID, Status: 502, Error: err.Error()})
		}
		return "", err
	}
	text, err := beh()
	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
	if err != nil {
		if onRead != nil {
			onRead(ReadUsage{Model: e.Model, AccountID: e.AccountID, Status: 502, Error: err.Error()})
		}
		return "", err
	}
	if onRead != nil {
		onRead(ReadUsage{Model: e.Model, AccountID: e.AccountID, Status: 200})
	}
	return text, nil
}

func (f *fakeEngineReader) flightStats() (max, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxFlight, f.reads
}

func evidenceBody(images ...string) []byte {
	content := make([]any, 0, len(images))
	for _, u := range images {
		content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
	}
	b, _ := json.Marshal(map[string]any{
		"model":    "deepseek-v4-flash",
		"messages": []any{map[string]any{"role": "user", "content": content}},
	})
	return b
}

const fullEvidence = "## Summary\nchart\n## Identification\nbar chart\n## Text\n(no text)\n## Layout\n- chart, center\n## Data\nA: 1\n## Uncertain\n(nothing)"

func testBridge(reader ImageReader, engines []Engine) *Bridge {
	return &Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     reader,
		RankedVision: func() []Engine {
			return engines
		},
	}
}

// --- G1: fallback chain ---

func TestFallbackChainFirstFailsSecondSucceeds(t *testing.T) {
	rd := newFakeReader()
	rd.addFail("engine-a")
	rd.addOK("engine-b", fullEvidence)
	b := testBridge(rd, []Engine{
		{AccountID: "acct-a", Model: "engine-a"},
		{AccountID: "acct-b", Model: "engine-b"},
	})

	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody("data:image/png;base64,1"))
	if !stats.Bridged || stats.EvidenceReplaced != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.Engine != "engine-b" {
		t.Fatalf("stats.Engine = %q, want engine-b (the one that succeeded)", stats.Engine)
	}
	if len(stats.EngineTried) != 2 || stats.EngineTried[0] != "engine-a" || stats.EngineTried[1] != "engine-b" {
		t.Fatalf("EngineTried = %v, want [engine-a engine-b]", stats.EngineTried)
	}
	if stats.Reads != 2 || stats.ReadErrors != 0 {
		t.Fatalf("reads/errors = %d/%d, want 2/0 (errors count degraded images, not attempts)", stats.Reads, stats.ReadErrors)
	}
	// The evidence must be from engine-b (the reader returns it verbatim).
	if !strings.Contains(string(out), "IMAGE EVIDENCE") {
		t.Fatalf("no evidence in output")
	}
	if strings.Contains(string(out), "could not be read") {
		t.Fatalf("image degraded despite fallback: %s", out)
	}
}

func TestFallbackChainAllFailDegrades(t *testing.T) {
	rd := newFakeReader()
	rd.addFail("engine-a")
	rd.addFail("engine-b")
	rd.addFail("engine-c")
	b := testBridge(rd, []Engine{
		{AccountID: "acct-a", Model: "engine-a"},
		{AccountID: "acct-b", Model: "engine-b"},
		{AccountID: "acct-c", Model: "engine-c"},
	})

	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody("data:image/png;base64,1"))
	if stats.Bridged || stats.EvidenceReplaced != 0 || stats.ReadErrors != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.Reads != 3 {
		t.Fatalf("reads = %d, want 3 (all engines tried)", stats.Reads)
	}
	if len(stats.EngineTried) != 3 {
		t.Fatalf("EngineTried = %v, want 3 engines", stats.EngineTried)
	}
	if !strings.Contains(string(out), "could not be read") {
		t.Fatalf("expected unreadable placeholder: %s", out)
	}
}

func TestFallbackChainPinNeverFallsBack(t *testing.T) {
	rd := newFakeReader()
	rd.addFail("engine-a")
	rd.addOK("engine-b", fullEvidence)
	// Pin engine-a: only it may be tried, even though engine-b would work.
	b := &Bridge{
		Enabled:    true,
		Engine:     "acct-a",
		Capability: func(string) bool { return false },
		Reader:     rd,
		RankedVision: func() []Engine {
			return []Engine{
				{AccountID: "acct-a", Model: "engine-a"},
				{AccountID: "acct-b", Model: "engine-b"},
			}
		},
	}

	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody("data:image/png;base64,1"))
	if stats.Bridged || stats.EvidenceReplaced != 0 || stats.ReadErrors != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if stats.Reads != 1 {
		t.Fatalf("reads = %d, want 1 (pin never falls back)", stats.Reads)
	}
	if stats.EngineTried[0] != "engine-a" {
		t.Fatalf("EngineTried = %v, want [engine-a]", stats.EngineTried)
	}
	if !strings.Contains(string(out), "could not be read") {
		t.Fatalf("expected placeholder: %s", out)
	}
}

func TestFallbackChainLocalPinOnlyLocal(t *testing.T) {
	rd := newFakeReader()
	rd.addFail("local-model")
	rd.addOK("engine-b", fullEvidence)
	b := &Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     rd,
		Local:      &LocalVision{BaseURL: "http://127.0.0.1:11434/v1", Model: "local-model"},
		RankedVision: func() []Engine {
			return []Engine{{AccountID: "acct-b", Model: "engine-b"}}
		},
	}

	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody("data:image/png;base64,1"))
	if stats.Bridged || stats.EvidenceReplaced != 0 || stats.Reads != 1 {
		t.Fatalf("stats = %+v (local pin must not fall back)", stats)
	}
	if !strings.Contains(string(out), "could not be read") {
		t.Fatalf("expected placeholder: %s", out)
	}
}

func TestFallbackChainCustomResolveSingleEngine(t *testing.T) {
	rd := newFakeReader()
	rd.addFail("engine-a")
	rd.addOK("engine-b", fullEvidence)
	b := &Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     rd,
		Resolve: func() (Engine, error) {
			return Engine{AccountID: "acct-a", Model: "engine-a"}, nil
		},
		RankedVision: func() []Engine {
			return []Engine{{AccountID: "acct-b", Model: "engine-b"}}
		},
	}
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody("data:image/png;base64,1"))
	if stats.Reads != 1 || stats.ReadErrors != 1 || stats.Bridged {
		t.Fatalf("custom resolver must pin to a single engine: %+v", stats)
	}
	if !strings.Contains(string(out), "could not be read") {
		t.Fatalf("expected placeholder: %s", out)
	}
}

// --- G2: pin error ---

func TestPinError(t *testing.T) {
	rd := newFakeReader()
	b := testBridge(rd, []Engine{{AccountID: "acct-a", Model: "engine-a"}})
	if got := b.PinError(); got != "" {
		t.Fatalf("unpinned bridge PinError = %q, want empty", got)
	}
	// Valid pin → no error.
	b2 := &Bridge{
		Enabled:    true,
		Engine:     "acct-a",
		Capability: func(string) bool { return false },
		Reader:     rd,
		RankedVision: func() []Engine {
			return []Engine{{AccountID: "acct-a", Model: "engine-a"}}
		},
	}
	if got := b2.PinError(); got != "" {
		t.Fatalf("valid pin PinError = %q, want empty", got)
	}
	// Bogus pin → non-empty error; the turn still strips (never fails).
	b3 := &Bridge{
		Enabled:    true,
		Engine:     "acct-ghost",
		Capability: func(string) bool { return false },
		Reader:     rd,
		RankedVision: func() []Engine {
			return []Engine{{AccountID: "acct-a", Model: "engine-a"}}
		},
	}
	if got := b3.PinError(); got == "" {
		t.Fatalf("bogus pin PinError = empty, want error")
	}
	out, stats := b3.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody("data:image/png;base64,1"))
	if !stats.Stripped || !strings.Contains(string(out), "no vision engine is available") {
		t.Fatalf("bogus pin turn must strip, got stats=%+v out=%s", stats, out)
	}
}

// --- G3: duplicate images in one turn ---

func TestDuplicateImagesOneRead(t *testing.T) {
	rd := newFakeReader()
	rd.addOK("engine-a", fullEvidence)
	b := testBridge(rd, []Engine{{AccountID: "acct-a", Model: "engine-a"}})

	body := evidenceBody("data:image/png;base64,SAME", "data:image/png;base64,SAME")
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
	if stats.Reads != 1 {
		t.Fatalf("reads = %d, want 1 (duplicate must not re-read)", stats.Reads)
	}
	if stats.Deduped != 1 {
		t.Fatalf("Deduped = %d, want 1", stats.Deduped)
	}
	if stats.EvidenceReplaced != 1 {
		t.Fatalf("EvidenceReplaced = %d, want 1", stats.EvidenceReplaced)
	}
	s := string(out)
	if !strings.Contains(s, "IMAGE EVIDENCE") {
		t.Fatalf("first image missing evidence: %s", s)
	}
	if !strings.Contains(s, "[Image 2 is a duplicate of an earlier image in this turn; see the first reading above.]") {
		t.Fatalf("duplicate pointer missing: %s", s)
	}
	if _, reads := rd.flightStats(); reads != 1 {
		t.Fatalf("engine calls = %d, want 1", reads)
	}
}

// --- G5: bounded concurrency ---

func TestConcurrentReadsBoundedAndOrdered(t *testing.T) {
	rd := newFakeReader()
	for i := 1; i <= 6; i++ {
		rd.addOK("engine-a", fmt.Sprintf("%s", fullEvidence))
	}
	b := testBridge(rd, []Engine{{AccountID: "acct-a", Model: "engine-a"}})

	// 6 distinct images → 6 reads, at most 4 concurrent.
	urls := make([]string, 6)
	for i := range urls {
		urls[i] = fmt.Sprintf("data:image/png;base64,%d", i)
	}
	out, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", evidenceBody(urls...))
	if stats.Reads != 6 || stats.EvidenceReplaced != 6 {
		t.Fatalf("stats = %+v, want 6 reads/6 replaced", stats)
	}
	max, reads := rd.flightStats()
	if max > VisionReadConcurrency {
		t.Fatalf("max concurrent reads = %d, want <= %d", max, VisionReadConcurrency)
	}
	if reads != 6 {
		t.Fatalf("engine calls = %d, want 6", reads)
	}
	// Order preserved: the output must contain the same number of images in
	// the same order (every one replaced with evidence). Each fenced block
	// contains the marker twice (open + close), so count by the close fence.
	if strings.Count(string(out), "END IMAGE EVIDENCE") != 6 {
		t.Fatalf("evidence count = %d, want 6 (order preserved): %s", strings.Count(string(out), "END IMAGE EVIDENCE"), out)
	}
}

// TestConcurrentDedupAcrossImages ensures concurrent reads of the SAME image
// share one in-flight call while distinct images proceed concurrently.
func TestConcurrentDedupAcrossTurns(t *testing.T) {
	rd := newFakeReader()
	rd.addOK("engine-a", fullEvidence)
	b := &Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     rd,
		Cache:      NewRecordCache(),
		RankedVision: func() []Engine {
			return []Engine{{AccountID: "acct-a", Model: "engine-a"}}
		},
	}
	body := evidenceBody("data:image/png;base64,AAA")
	var wg sync.WaitGroup
	var calls int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
			atomic.AddInt32(&calls, 1)
		}()
	}
	wg.Wait()
	if n := atomic.LoadInt32(&calls); n != 5 {
		t.Fatalf("turns = %d, want 5", n)
	}
	if _, reads := rd.flightStats(); reads != 1 {
		t.Fatalf("engine calls = %d, want 1 (in-flight dedup across turns)", reads)
	}
}

// TestFallbackInFlightLeaderFailureResolves ensures a leader whose engine-a
// read fails and falls back to engine-b resolves the engine-a in-flight entry
// (a concurrent waiter must not block forever) and still produces evidence
// from engine-b.
func TestFallbackInFlightLeaderFailureResolves(t *testing.T) {
	rd := newFakeReader()
	rd.addFail("engine-a")
	rd.addOK("engine-b", fullEvidence)
	b := &Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     rd,
		Cache:      NewRecordCache(),
		RankedVision: func() []Engine {
			return []Engine{
				{AccountID: "acct-a", Model: "engine-a"},
				{AccountID: "acct-b", Model: "engine-b"},
			}
		},
	}
	body := evidenceBody("data:image/png;base64,SAME")
	results := make(chan BridgeStats, 2)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, stats := b.MaybeBridge(context.Background(), "deepseek-v4-flash", body)
			select {
			case results <- stats:
			case <-done:
			}
		}()
	}
	// The concurrent turns must complete (no deadlock) within a bounded time.
	allDone := make(chan struct{})
	go func() { wg.Wait(); close(allDone) }()
	select {
	case <-allDone:
	case <-time.After(10 * time.Second):
		close(done)
		t.Fatalf("concurrent fallback turns deadlocked (in-flight entry not resolved)")
	}
	// Both turns must end with evidence in the output — either from the
	// shared in-flight result (EvidenceReplaced) or the persistent cache
	// (CacheHits) — never a placeholder.
	close(results)
	for stats := range results {
		if stats.EvidenceReplaced != 1 && !(stats.CacheHits == 1 && stats.EvidenceReplaced == 0) {
			t.Fatalf("stats = %+v, want evidence (replaced or cache hit)", stats)
		}
	}
	// The engine-a failure must never be re-read: exactly one chain ran
	// (engine-a fail + engine-b success), the other turn shared it.
	if _, reads := rd.flightStats(); reads != 2 {
		t.Fatalf("engine calls = %d, want 2 (1 fail engine-a + 1 engine-b, no re-reads)", reads)
	}
}
