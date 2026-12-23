package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Waiting for quota: when every account that can serve a model is out of
// quota or rate-limited, the request waits until the first one is back,
// instead of failing at once.
//
// A 429 with Retry-After was not enough: opencode (v2.5.1) honors Retry-After
// only up to 15 minutes and gives up after 11 retries, so a wait of a few
// hours ended in an error and the user had to type "continue". A streaming
// request (opencode's main requests) is therefore held open like a peak-hour
// pause: the 200 and SSE headers go out at once, opencode shows a note with
// the time it continues, an SSE comment keeps the connection alive, and when
// an account is eligible again the request goes out on the same response. A
// request without streaming waits up to quotaHoldMax, then gets the 429.
//
// The wait never goes past settings.quotaWaitHours: a limit that resets in
// days (a weekly window) still answers at once, with the time it resets.
var (
	quotaKeepAlive = 15 * time.Second  // SSE comment while a stream waits
	quotaRecheck   = 5 * time.Second   // how often the router is asked again
	quotaHoldMax   = 280 * time.Second // a request without streaming
)

// errQuotaWait is returned by forwardWithRetryMethod, instead of writing the
// all-accounts-limited reply, when the caller waits for quota (quotaWait in the
// context). Nothing has been written to the client then.
var errQuotaWait = errors.New("all accounts limited: waiting for quota")

type quotaWaitKey struct{}

// quotaWait is one request's wait for quota. A nil *quotaWait never waits.
type quotaWait struct {
	s                 *Server
	hw                *holdableWriter
	stream            bool
	model, routeModel string
	start             time.Time // when the request arrived
	until             time.Time // the latest moment the request may still wait
	waited            time.Duration
	noticed           bool
	// pending is the limit error forwardWithRetryMethod did not write.
	pending *upstream.Error
	// cause is the cause of the limit being waited out, for the notice wording.
	cause string
	// shutdown is set when the hold ended because GoProxy is shutting down.
	shutdown bool
	// activeID links this wait to the Now panel's active request entry.
	activeID string
}

// answerShutdown tells the client of a wait that ended because GoProxy is
// shutting down to repeat the request: as an event on a stream that already
// started, else as a 503. It reports whether it did.
func (q *quotaWait) answerShutdown() bool {
	if q == nil || !q.shutdown {
		return false
	}
	if q.hw.held {
		writeShutdownStreamError(q.hw.ResponseWriter, q.hw.protocol)
	} else {
		writeShutdownRetry(q.hw)
	}
	return true
}

// newQuotaWait returns the request's quota wait, or nil when waiting is off.
func (s *Server) newQuotaWait(snap *config.Config, hw *holdableWriter, stream bool, model, routeModel string, start time.Time) *quotaWait {
	if snap == nil {
		return nil
	}
	max := snap.Settings.QuotaWait()
	if max <= 0 {
		return nil
	}
	return &quotaWait{s: s, hw: hw, stream: stream, model: model, routeModel: routeModel, start: start, until: start.Add(max)}
}

// waitedMS is the time spent waiting, for the request record (PausedMS, which
// the statistics leave out of the first-token time).
func (q *quotaWait) waitedMS() int64 {
	if q == nil {
		return 0
	}
	ms := q.waited.Milliseconds()
	q.waited = 0
	return ms
}

// waitLimit is when the wait ends at the latest. A request without streaming
// has a client that sees nothing and leaves after 5 minutes, so everything it
// waited for counts, from its start.
func (q *quotaWait) waitLimit() time.Time {
	if q.stream {
		return q.until
	}
	return minTime(q.until, q.start.Add(quotaHoldMax))
}

// publishAllLimited tells the web UI and the notifications that no account can
// take a request for the model: once, until an account serves the model again.
// Accounts that are only busy with other requests are nothing to report.
func (s *Server) publishAllLimited(model string, e *upstream.Error) {
	if s.opts.Bus == nil || e.Cause == causeBusy {
		return
	}
	s.limitedMu.Lock()
	known := s.limited[model]
	if s.limited == nil {
		s.limited = map[string]bool{}
	}
	s.limited[model] = true
	s.limitedMu.Unlock()
	if known {
		return
	}
	ev := Event{
		Type:    EventAllLimited,
		Message: "all accounts limited: " + e.Message,
		Request: &store.RequestRecord{Model: model},
	}
	if e.RetryAfterSecs > 0 {
		ev.Until = time.Now().Add(time.Duration(e.RetryAfterSecs) * time.Second)
	}
	s.opts.Bus.Publish(ev)
}

// modelServed ends the all-limited state of a model.
func (s *Server) modelServed(model string) {
	s.limitedMu.Lock()
	delete(s.limited, model)
	s.limitedMu.Unlock()
}

func quotaWaitFrom(ctx context.Context) *quotaWait {
	q, _ := ctx.Value(quotaWaitKey{}).(*quotaWait)
	return q
}

// mayWait reports whether e is a usage limit this request can wait out: some
// account comes back before the request's wait limit, and routing is not
// stopped by the kill switch.
func (q *quotaWait) mayWait(e *upstream.Error) bool {
	if q == nil || e == nil || e.StatusCode != http.StatusTooManyRequests || e.RetryAfterSecs <= 0 {
		return false
	}
	if q.s.opts.Router == nil || q.s.opts.Router.Snapshot().Paused || len(q.s.opts.Router.Candidates(q.routeModel)) == 0 {
		return false
	}
	return !time.Now().Add(time.Duration(e.RetryAfterSecs) * time.Second).After(q.until)
}

// wait holds the request until an account for the model can take it again.
// It returns true when the caller should route the request again, and false
// when it must answer with e now: the wait would be too long, the client
// left, or a request without streaming reached quotaHoldMax.
func (q *quotaWait) wait(ctx context.Context, e *upstream.Error) bool {
	if !q.mayWait(e) {
		return false
	}
	q.cause = e.Cause
	if q.s.shuttingDown() {
		q.shutdown = true
		return false
	}
	started := time.Now()
	limit := q.waitLimit()
	if started.After(limit) {
		return false // several short waits (busy accounts) used the time up
	}
	q.s.publishAllLimited(q.model, e)
	back := started.Add(time.Duration(e.RetryAfterSecs) * time.Second)
	if q.activeID != "" {
		q.s.updateActive(q.activeID, func(a *ActiveRequest) {
			a.Phase = "quota_wait"
			a.Since = started
			a.Until = back
			a.Detail = "waiting for quota until " + back.UTC().Format("15:04") + " UTC"
			if e.Cause == causeBusy {
				a.Until = time.Time{}
				a.Detail = "waiting for a free account"
			}
			a.CanResume = false
			a.CanCancel = true
		})
		defer q.s.updateActive(q.activeID, func(a *ActiveRequest) {
			a.Phase = "uploading"
			a.Since = time.Now()
			a.Until = time.Time{}
			a.Detail = ""
			a.CanResume = false
		})
	}
	defer func() { q.waited += time.Since(started) }()
	q.hw.quiet() // this wait writes its own events
	if q.stream && !q.startStream(back) {
		return false
	}
	recheck := time.NewTicker(quotaRecheck)
	defer recheck.Stop()
	lastBeat := time.Now()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-q.s.ShutdownCh():
			q.shutdown = true
			return false
		case <-recheck.C:
		}
		now := time.Now()
		if q.s.opts.Router.Pick(q.routeModel).AccountID != "" {
			return true
		}
		if now.After(limit) {
			return false
		}
		if q.stream && now.Sub(lastBeat) >= quotaKeepAlive {
			if !q.keepAlive() {
				return false
			}
			lastBeat = now
		}
	}
}

// startStream sends the 200 and SSE headers (once) and, for a chat client,
// the note opencode shows: why the reply waits and when it continues.
func (q *quotaWait) startStream(back time.Time) bool {
	w := q.hw.ResponseWriter
	if !q.hw.held {
		h := w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-GoProxy-Quota-Wait", "until "+back.UTC().Format(time.RFC3339))
		w.WriteHeader(http.StatusOK)
		q.hw.held = true
	}
	if q.hw.protocol == "chat" && !q.noticed {
		b, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-goproxy-quota-wait", "object": "chat.completion.chunk",
			"created": time.Now().Unix(), "model": q.model,
			"choices": []map[string]any{{"index": 0, "finish_reason": nil,
				"delta": map[string]any{"role": "assistant", "content": quotaNotice(q.cause, back, time.Now())}}},
		})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		q.noticed = true
	}
	return q.keepAlive()
}

// keepAlive writes an empty protocol-native SSE event, which keeps the
// connection alive and resets clients' stream-idle timers (SSE comments are
// ignored by DSH's reader).
func (q *quotaWait) keepAlive() bool {
	w := q.hw.ResponseWriter
	if err := writeHoldKeepAlive(w, q.hw.protocol, q.model, time.Now()); err != nil {
		return false
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return true
}

// quotaNotice is the line opencode shows while the request waits. The
// wording follows the real cause: a concurrency limit is not an exhausted
// quota.
func quotaNotice(cause string, back, now time.Time) string {
	if cause == causeBusy {
		return "\u23f3 GoProxy: all accounts are busy with other requests (concurrency limit). " +
			"This reply waits for a free one and then continues by itself \u2014 no need to type anything.\n\n"
	}
	at := back.Local().Format("15:04")
	if back.Local().Format("2006-01-02") != now.Local().Format("2006-01-02") {
		at = back.Local().Format("Mon 15:04")
	}
	what := "all accounts are out of quota"
	if cause == causeRateLimit {
		what = "all accounts are rate-limited"
	}
	return fmt.Sprintf("\u23f3 GoProxy: %s. The first one is free again at %s (%s UTC, in %s). "+
		"This reply waits and then continues by itself \u2014 no need to type anything.\n\n",
		what, at, back.UTC().Format("15:04"), humanWait(back.Sub(now)))
}

// humanWait is a wait in words: "58m", "3h 10m", "<1m".
func humanWait(d time.Duration) string {
	d = d.Round(time.Minute)
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	h, m := int(d.Hours()), int(d.Minutes())%60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// holdableWriter passes everything through until a wait (for quota, or for the
// end of the peak hours) sends the 200 and SSE headers itself (held). After
// that, a status cannot be sent any more: an error reply arrives as an SSE
// error event in the client's format, and a success reply streams on as usual.
type holdableWriter struct {
	http.ResponseWriter
	protocol string // clientStreamProtocol
	held     bool
	failed   bool
	sent     bool // the client has the headers

	// mu guards the writes of the sign of life (sign_of_life.go) against those
	// of the request: beat is its timer, nil once the request itself writes.
	mu   sync.Mutex
	beat *time.Timer
}

// Header is asked for by everyone who is about to answer, so it ends the sign
// of life.
func (h *holdableWriter) Header() http.Header {
	h.quiet()
	return h.ResponseWriter.Header()
}

func (h *holdableWriter) WriteHeader(code int) {
	h.quiet()
	if !h.held {
		h.sent = true
		h.ResponseWriter.WriteHeader(code)
		return
	}
	if code >= 400 {
		h.failed = true
	}
}

func (h *holdableWriter) Write(p []byte) (int, error) {
	h.quiet()
	h.sent = true
	if !h.held || !h.failed {
		return h.ResponseWriter.Write(p)
	}
	body := bytes.TrimSpace(p)
	frame := fmt.Appendf(nil, "data: %s\n\n", body)
	if h.protocol != "chat" || !json.Valid(body) {
		var e struct {
			Error json.RawMessage `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		typ := "upstream_error"
		if h.protocol == "messages" {
			typ = "api_error"
		}
		var t struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(e.Error, &t) == nil && t.Type != "" {
			typ = t.Type
		}
		frame = streamErrorFrame(h.protocol, typ, "server_error", errorText(e.Error, string(body)))
	}
	if _, err := h.ResponseWriter.Write(frame); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (h *holdableWriter) Flush() {
	h.quiet()
	if f, ok := h.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
