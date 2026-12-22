package proxy

import (
	"context"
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
	Phase        string    `json:"phase"` // preparing | paused_peak | quota_wait | uploading | awaiting_first_token | streaming
	Detail       string    `json:"detail,omitempty"`
	Since        time.Time `json:"since"`
	Until        time.Time `json:"until,omitempty"`
	InputTokens  int       `json:"inputTokens,omitempty"`
	BodyBytes    int       `json:"bodyBytes,omitempty"`
	ExpectedTTFT int64     `json:"expectedFirstTokenMs,omitempty"`
	FirstTokenMS int64     `json:"firstTokenMs,omitempty"`
	OutputTokens int       `json:"outputTokens,omitempty"`
	SpeedTPS     float64   `json:"speedTps,omitempty"`
	AccountID    string    `json:"accountId,omitempty"`
	CanResume    bool      `json:"canResume,omitempty"`
	CanCancel    bool      `json:"canCancel,omitempty"`
}

type activeEntry struct {
	req         ActiveRequest
	firstByteAt time.Time
	outputBytes int
	cancel      context.CancelFunc
}

func (e *activeEntry) snapshot(now time.Time) ActiveRequest {
	r := e.req
	if !e.firstByteAt.IsZero() && now.After(e.firstByteAt) {
		r.OutputTokens = e.outputBytes / 4
		secs := now.Sub(e.firstByteAt).Seconds()
		if secs > 0.2 && r.OutputTokens > 0 {
			r.SpeedTPS = float64(r.OutputTokens) / secs
		}
	}
	return r
}

type activeRegistry struct {
	mu   sync.Mutex
	byID map[string]*activeEntry
}

func newActiveRegistry() *activeRegistry { return &activeRegistry{byID: map[string]*activeEntry{}} }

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
	s.publishActive(e.snapshot(now))
	return &activeTrack{s: s, id: id}
}

// setCancel lets the Now panel's Cancel action stop this request.
func (t *activeTrack) setCancel(cancel context.CancelFunc) {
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

// update mutates one active request and publishes an SSE event when its phase
// changed. fn runs under the registry lock (keep it short).
func (t *activeTrack) update(fn func(*ActiveRequest)) {
	if t == nil || fn == nil {
		return
	}
	var snap ActiveRequest
	var phaseChanged bool
	now := time.Now()
	t.s.active.mu.Lock()
	if e := t.s.active.byID[t.id]; e != nil {
		old := e.req.Phase
		fn(&e.req)
		phaseChanged = e.req.Phase != old
		// Normalize timing/speed fields for the snapshot.
		snap = e.snapshot(now)
	}
	t.s.active.mu.Unlock()
	if phaseChanged {
		t.s.publishActive(snap)
	}
}

// addOutput records bytes written to the client while the reply streams.
func (t *activeTrack) addOutput(n int) {
	if t == nil || n <= 0 {
		return
	}
	t.s.active.mu.Lock()
	if e := t.s.active.byID[t.id]; e != nil {
		if e.firstByteAt.IsZero() {
			e.firstByteAt = time.Now()
		}
		e.outputBytes += n
		e.req.Phase = "streaming"
		if e.req.FirstTokenMS == 0 {
			e.req.FirstTokenMS = time.Since(e.req.Time).Milliseconds()
		}
	}
	t.s.active.mu.Unlock()
}

func (t *activeTrack) end() {
	if t == nil {
		return
	}
	var snap ActiveRequest
	ok := false
	t.s.active.mu.Lock()
	if e := t.s.active.byID[t.id]; e != nil {
		now := time.Now()
		snap = e.snapshot(now)
		e.req.Phase = "done"
		snap.Phase = "done"
		delete(t.s.active.byID, t.id)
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
	now := time.Now()
	s.active.mu.Lock()
	out := make([]ActiveRequest, 0, len(s.active.byID))
	for _, e := range s.active.byID {
		out = append(out, e.snapshot(now))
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
	now := time.Now()
	s.active.mu.Lock()
	defer s.active.mu.Unlock()
	e := s.active.byID[id]
	if e == nil {
		return ActiveRequest{}, false
	}
	return e.snapshot(now), true
}

// CancelActive cancels the request's context so its upstream call / hold ends.
func (s *Server) CancelActive(id string) bool {
	if s == nil || s.active == nil {
		return false
	}
	s.active.mu.Lock()
	e := s.active.byID[id]
	var cancel context.CancelFunc
	if e != nil {
		cancel = e.cancel
	}
	s.active.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// activeUpdateByID is the registry-level update used by quotaWait.
func (s *Server) activeUpdateByID(id string, fn func(*ActiveRequest)) {
	if s == nil || s.active == nil || id == "" || fn == nil {
		return
	}
	var snap ActiveRequest
	phaseChanged := false
	now := time.Now()
	s.active.mu.Lock()
	if e := s.active.byID[id]; e != nil {
		old := e.req.Phase
		fn(&e.req)
		phaseChanged = e.req.Phase != old
		e.req.Since = e.req.Since
		snap = e.snapshot(now)
	}
	s.active.mu.Unlock()
	if phaseChanged {
		s.publishActive(snap)
	}
}
