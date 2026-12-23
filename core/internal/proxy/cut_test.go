package proxy

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// cutIn sends a request, ends all requests once it is in the phase, and
// returns what the client got.
func cutIn(t *testing.T, h *failoverHarness, body, phase string) postResult {
	t.Helper()
	out := h.postAsync(t, body)
	waitActive(t, h, phase)
	h.srv.BeginShutdown()
	h.srv.CutRequests()
	select {
	case r := <-out:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("the request is still open")
		return postResult{}
	}
}

// Requests that are still open when GoProxy has to stop end with an error that
// makes the client send them again.
func TestRestartCutsRequestsWithARetryableError(t *testing.T) {
	const why = "shutdown: request interrupted; retry"
	t.Run("before the first token", func(t *testing.T) {
		srv, hits := replyFake(t, map[string]http.HandlerFunc{"od1": hang, "od2": hang})
		h, st := replyHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, srv.URL)
		r := cutIn(t, h, meterBody, "waiting_first_token")
		if r.status != http.StatusServiceUnavailable || r.header.Get("Retry-After") == "" || !strings.Contains(r.body, "goproxy_restarting") {
			t.Errorf("status %d, Retry-After %q: %s", r.status, r.header.Get("Retry-After"), r.body)
		}
		if rec := waitRecord(t, st); rec.Status != http.StatusServiceUnavailable || rec.Error != why {
			t.Errorf("record: %d %q", rec.Status, rec.Error)
		}
		if hits["od1"].Load()+hits["od2"].Load() != 1 {
			t.Error("another account was asked during the shutdown")
		}
	})
	t.Run("mid answer", func(t *testing.T) {
		srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": func(w http.ResponseWriter, r *http.Request) {
			sse(false, chatDelta+"\n")(w, r)
			hang(w, r)
		}})
		h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
		r := cutIn(t, h, meterBody, "streaming")
		events := sseEvents(t, r.body)
		if last := events[len(events)-1]; len(events) != 2 || !strings.Contains(last, "goproxy_restarting") || !strings.Contains(last, "server_error") {
			t.Errorf("events: %q", events)
		}
		if rec := waitRecord(t, st); rec.Status != http.StatusServiceUnavailable || rec.Error != why {
			t.Errorf("record: %d %q", rec.Status, rec.Error)
		}
	})
}
