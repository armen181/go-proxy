package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

// slowStreamUpstream streams a chat completion with a measurable wait before
// the first chunk (20ms) and between chunks, like a real provider.
func slowStreamUpstream(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(20 * time.Millisecond)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"o\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(30 * time.Millisecond)
		// Real chunks carry id/object/created/model (the proxy parses usage
		// once 256 bytes have streamed).
		fmt.Fprint(w, "data: {\"id\":\"chatcmpl-0123456789abcdef\",\"object\":\"chat.completion.chunk\",\"created\":1765800000,\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":40,\"total_tokens\":140}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func statsHarness(t *testing.T, sched peak.Schedule) (*failoverHarness, *sessions.Registry, *store.Store) {
	t.Helper()
	srv := slowStreamUpstream(t)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg := sessions.New("")
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, func(o *Options) {
		odWire(srv.URL)(o)
		o.Store = st
		o.Sessions = reg
		o.PeakSchedule = func() peak.Schedule { return sched }
	})
	return h, reg, st
}

func lastRecord(t *testing.T, st *store.Store) store.RequestRecord {
	t.Helper()
	recs, err := st.Log.Recent(0)
	if err != nil || len(recs) == 0 {
		t.Fatalf("no request records (%v)", err)
	}
	return recs[0] // Recent is newest first
}

func TestRecordCarriesSessionAndTiming(t *testing.T) {
	never, _ := peak.Parse(nil, nil)
	h, _, st := statsHarness(t, never)
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	if status, b, _ := sessionPost(t, h.ts.URL, "ses_a", "ses_p", body); status != 200 {
		t.Fatalf("status %d: %s", status, b)
	}
	rec := lastRecord(t, st)
	if rec.SessionID != "ses_a" || rec.ParentSessionID != "ses_p" || !rec.Stream {
		t.Fatalf("session/stream fields: %+v", rec)
	}
	if rec.FirstTokenMS < 20 || rec.FirstTokenMS > rec.LatencyMS || rec.PausedMS != 0 {
		t.Fatalf("timing: firstToken=%d latency=%d paused=%d", rec.FirstTokenMS, rec.LatencyMS, rec.PausedMS)
	}
}

func TestRecordTimingExcludesPause(t *testing.T) {
	h, reg, st := statsHarness(t, alwaysPeak(t))
	old := peakKeepAlive
	peakKeepAlive = 20 * time.Millisecond
	t.Cleanup(func() { peakKeepAlive = old })
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	sessionPost(t, h.ts.URL, "ses_h", "", body) // registers the session (not paused yet)
	reg.SetPausePeak("ses_h", true)
	done := make(chan int, 1)
	go func() {
		status, _, _ := sessionPost(t, h.ts.URL, "ses_h", "", body)
		done <- status
	}()
	time.Sleep(150 * time.Millisecond)
	reg.SetPausePeak("ses_h", false)
	select {
	case status := <-done:
		if status != 200 {
			t.Fatalf("status %d", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("held request did not continue")
	}
	rec := lastRecord(t, st)
	if rec.PausedMS < 100 || rec.FirstTokenMS < rec.PausedMS+20 || rec.FirstTokenMS > rec.LatencyMS {
		t.Fatalf("timing: paused=%d firstToken=%d latency=%d", rec.PausedMS, rec.FirstTokenMS, rec.LatencyMS)
	}
	if wait := rec.SentAt.Sub(rec.Time).Milliseconds(); wait < rec.PausedMS || wait > rec.FirstTokenMS {
		t.Fatalf("sent %d ms after it arrived, want after the pause (%d ms) and before the first token (%d ms)", wait, rec.PausedMS, rec.FirstTokenMS)
	}
}

// lifecycleUpstream sends headers after 150ms, then a keep-alive comment and
// an empty role chunk at once, and the first real token 400ms later — like
// providers that open the stream before the model starts writing.
func lifecycleUpstream(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": keep-alive\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(400 * time.Millisecond)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":40,\"total_tokens\":140}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func lifecycleHarness(t *testing.T) (*failoverHarness, *store.Store) {
	t.Helper()
	srv := lifecycleUpstream(t)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	never, _ := peak.Parse(nil, nil)
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, func(o *Options) {
		odWire(srv.URL)(o)
		o.Store = st
		o.Sessions = sessions.New("")
		o.PeakSchedule = func() peak.Schedule { return never }
	})
	return h, st
}

// First token is the first real content, not the first byte: keep-alive
// comments and empty role chunks come before the model writes anything.
func TestFirstTokenIgnoresKeepAliveAndRoleChunk(t *testing.T) {
	h, st := lifecycleHarness(t)
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	if status, b, _ := sessionPost(t, h.ts.URL, "ses_k", "", body); status != 200 {
		t.Fatalf("status %d: %s", status, b)
	}
	if rec := lastRecord(t, st); rec.FirstTokenMS < 500 {
		t.Fatalf("firstTokenMs = %d, want >= 500 (first content arrives after ~550ms)", rec.FirstTokenMS)
	}
}

// A responses client on a chat-only model gets a synthetic response.created
// event before any upstream token; it must not count as the first token.
func TestFirstTokenOnTranslatedResponsesStream(t *testing.T) {
	h, st := lifecycleHarness(t)
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/open-design/v1/responses",
		strings.NewReader(`{"model":"deepseek-v4.1-flash","stream":true,"input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-opencode-session-id", "ses_r")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "hello") {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if rec := lastRecord(t, st); rec.FirstTokenMS < 500 {
		t.Fatalf("firstTokenMs = %d, want >= 500 (response.created is not a token)", rec.FirstTokenMS)
	}
}

// A logged request stores what the provider charges (here 100 input + 40
// output tokens of deepseek-v4.1-flash on Open-Design: $0.30/$1.20 per 1M,
// rounded up to one plan credit of $0.0001), not the flat $0.50 per 1M
// fallback.
func TestRecordStoresProviderChargedCost(t *testing.T) {
	never, _ := peak.Parse(nil, nil)
	h, _, st := statsHarness(t, never)
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	if status, b, _ := sessionPost(t, h.ts.URL, "ses_c", "", body); status != 200 {
		t.Fatalf("status %d: %s", status, b)
	}
	want := 0.0001 // list 0.000078 → 1 credit; × 0.42 → 1 credit
	if got := lastRecord(t, st).EstimatedCost; got < want*0.999 || got > want*1.001 {
		t.Fatalf("estimatedCost = %.9f, want %.9f (record %+v)", got, want, lastRecord(t, st))
	}
}
