package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":40,\"total_tokens\":140}}\n\ndata: [DONE]\n\n")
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
}
