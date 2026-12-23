package proxy

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// ActiveRequest is one request that is still open: waiting for peak hours or
// quota, uploading, waiting for the first token or streaming. The "Now" panel
// and GET /api/requests/active use it; no prompts or responses are included.
type ActiveRequest struct {
	ID           string    `json:"id"`
	Time         time.Time `json:"time"`
	Model        string    `json:"model"`
	SessionID    string    `json:"sessionId,omitempty"`
	UserID       string    `json:"userId,omitempty"`
	UserName     string    `json:"userName,omitempty"`
	Path         string    `json:"path,omitempty"`
	Phase        string    `json:"phase"` // preparing | paused_peak | quota_wait | uploading | waiting_first_token | streaming
	Detail       string    `json:"detail,omitempty"`
	Since        time.Time `json:"since"`
	Until        time.Time `json:"until,omitzero"`
	InputTokens  int       `json:"inputTokens,omitempty"`
	BodyBytes    int       `json:"bodyBytes,omitempty"`
	ExpectedTTFT int64     `json:"expectedFirstTokenMs,omitempty"`
	PausedMS     int64     `json:"pausedMs,omitempty"`     // on hold so far, without the current hold
	FirstTokenMS int64     `json:"firstTokenMs,omitempty"` // from the arrival, holds included
	OutputTokens int       `json:"outputTokens,omitempty"`
	SpeedTPS     float64   `json:"speedTps,omitempty"`
	AccountID    string    `json:"accountId,omitempty"`
	CanResume    bool      `json:"canResume,omitempty"`
	CanCancel    bool      `json:"canCancel,omitempty"`
}

type activeEntry struct {
	req         ActiveRequest
	first, last time.Time // of the reply's tokens
	outputChars int
	cancel      context.CancelCauseFunc
}

// snapshot adds the live token count, which is estimated from the text, and the
// speed from the first to the last token. It waits for a second of answer: the
// first tokens count, but took no time yet, so an earlier number is too high.
func (e *activeEntry) snapshot() ActiveRequest {
	r := e.req
	r.OutputTokens = e.outputChars / charsPerToken
	if secs := e.last.Sub(e.first).Seconds(); secs >= 1 {
		r.SpeedTPS = float64(r.OutputTokens) / secs
	}
	return r
}

type activeRegistry struct {
	mu    sync.Mutex
	byID  map[string]*activeEntry
	ended map[string]time.Time // user id -> when the user's last request ended
}

func newActiveRegistry() *activeRegistry {
	return &activeRegistry{byID: map[string]*activeEntry{}, ended: map[string]time.Time{}}
}

// UserWork says what an API user's program is doing: how many requests are
// open and since when, and when the last one ended (zero: none since GoProxy
// started).
func (s *Server) UserWork(userID string) (open int, since, ended time.Time) {
	if s == nil || s.active == nil || userID == "" {
		return 0, time.Time{}, time.Time{}
	}
	s.active.mu.Lock()
	defer s.active.mu.Unlock()
	for _, e := range s.active.byID {
		if e.req.UserID != userID {
			continue
		}
		open++
		if since.IsZero() || e.req.Time.Before(since) {
			since = e.req.Time
		}
	}
	return open, since, s.active.ended[userID]
}

// activeTrack is a request's handle into the active registry.
type activeTrack struct {
	s  *Server
	id string
}

func (s *Server) activeBegin(rec *store.RequestRecord) *activeTrack {
	if s == nil || s.active == nil || rec == nil {
		return nil
	}
	id := rec.ID
	if id == "" {
		id = newRequestID()
	}
	now := time.Now()
	e := &activeEntry{req: ActiveRequest{
		ID: id, Time: now, Model: rec.Model, SessionID: rec.SessionID,
		UserID: rec.UserID, UserName: rec.UserName, Phase: "preparing", Since: now,
	}}
	s.active.mu.Lock()
	s.active.byID[id] = e
	s.active.mu.Unlock()
	s.publishActive(e.snapshot())
	return &activeTrack{s: s, id: id}
}

// setCancel makes the request's context stoppable (CancelActive, CutRequests).
func (t *activeTrack) setCancel(cancel context.CancelCauseFunc) {
	if t == nil || cancel == nil {
		return
	}
	t.s.active.mu.Lock()
	if e := t.s.active.byID[t.id]; e != nil {
		e.cancel = cancel
		e.req.CanCancel = true
	}
	t.s.active.mu.Unlock()
}

func onHold(phase string) bool { return phase == "paused_peak" || phase == "quota_wait" }

// update is updateActive for this request.
func (t *activeTrack) update(fn func(*ActiveRequest)) {
	if t != nil {
		t.s.updateActive(t.id, fn)
	}
}

// updateActive mutates one active request and publishes an SSE event when its
// phase changed. fn runs under the registry lock (keep it short).
func (s *Server) updateActive(id string, fn func(*ActiveRequest)) {
	if s == nil || s.active == nil || id == "" || fn == nil {
		return
	}
	var snap ActiveRequest
	var phaseChanged bool
	s.active.mu.Lock()
	if e := s.active.byID[id]; e != nil {
		old, since := e.req.Phase, e.req.Since
		fn(&e.req)
		phaseChanged = e.req.Phase != old
		if phaseChanged && onHold(old) {
			e.req.PausedMS += time.Since(since).Milliseconds()
			if !onHold(e.req.Phase) {
				e.req.Until, e.req.CanResume = time.Time{}, false
			}
		}
		snap = e.snapshot()
	}
	s.active.mu.Unlock()
	if phaseChanged {
		s.publishActive(snap)
	}
}

// addOutput records text of the reply that came at the given time. The first
// one ends the wait for the first token.
func (t *activeTrack) addOutput(chars int, at time.Time) {
	if t == nil {
		return
	}
	t.update(func(a *ActiveRequest) {
		e := t.s.active.byID[t.id]
		e.last = at
		e.outputChars += chars
		if e.first.IsZero() {
			e.first = at
			a.Phase, a.Since, a.Detail = "streaming", at, ""
			a.FirstTokenMS = max(1, at.Sub(a.Time).Milliseconds())
		}
	})
}

// sending says that the request is on its way to an account.
func (t *activeTrack) sending(accountID string) {
	t.update(func(a *ActiveRequest) {
		a.Phase, a.Since, a.AccountID = "uploading", time.Now(), accountID
		a.Detail = fmt.Sprintf("uploading %d tokens", a.InputTokens)
	})
}

// sent says that the provider has the whole request.
func (t *activeTrack) sent() {
	t.update(func(a *ActiveRequest) {
		if a.Phase != "uploading" {
			return // the answer was faster
		}
		a.Phase, a.Since = "waiting_first_token", time.Now()
		a.Detail = "waiting for the first token"
		if a.ExpectedTTFT > 0 {
			a.Detail = fmt.Sprintf("waiting for the first token (≈%d ms expected)", a.ExpectedTTFT)
		}
	})
}

func (t *activeTrack) end() {
	if t == nil {
		return
	}
	var snap ActiveRequest
	ok := false
	t.s.active.mu.Lock()
	if e := t.s.active.byID[t.id]; e != nil {
		snap = e.snapshot()
		e.req.Phase = "done"
		snap.Phase = "done"
		delete(t.s.active.byID, t.id)
		if e.req.UserID != "" {
			t.s.active.ended[e.req.UserID] = time.Now()
		}
		ok = true
	}
	t.s.active.mu.Unlock()
	if ok {
		t.s.publishActive(snap)
	}
}

func (s *Server) publishActive(a ActiveRequest) {
	if s == nil || s.opts.Bus == nil {
		return
	}
	s.opts.Bus.Publish(Event{Type: EventActive, Active: &a})
}

// ActiveRequests returns a snapshot of every open request, newest first.
func (s *Server) ActiveRequests() []ActiveRequest {
	if s == nil || s.active == nil {
		return []ActiveRequest{}
	}
	s.active.mu.Lock()
	out := make([]ActiveRequest, 0, len(s.active.byID))
	for _, e := range s.active.byID {
		out = append(out, e.snapshot())
	}
	s.active.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out
}

// ActiveRequest returns one open request by id.
func (s *Server) ActiveRequest(id string) (ActiveRequest, bool) {
	if s == nil || s.active == nil {
		return ActiveRequest{}, false
	}
	s.active.mu.Lock()
	defer s.active.mu.Unlock()
	e := s.active.byID[id]
	if e == nil {
		return ActiveRequest{}, false
	}
	return e.snapshot(), true
}

// CancelActive ends one request for the Cancel action, in whatever phase it is.
func (s *Server) CancelActive(id string) bool {
	if s == nil || s.active == nil {
		return false
	}
	s.active.mu.Lock()
	e := s.active.byID[id]
	var cancel context.CancelCauseFunc
	if e != nil {
		cancel = e.cancel
	}
	s.active.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel(errCancelledInGoProxy)
	return true
}

// CutRequests ends every open request, so that its client sends it again. It is
// the last step of a shutdown.
func (s *Server) CutRequests() {
	s.active.mu.Lock()
	defer s.active.mu.Unlock()
	for _, e := range s.active.byID {
		if e.cancel != nil {
			e.cancel(errRestarting)
		}
	}
}
