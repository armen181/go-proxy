package proxy

import (
	"net/http"
	"sync"

	"github.com/goproxy/goproxy-core/internal/config"
)

// responseCaptureMax is the per-response capture cap (512 KB). Larger
// responses are captured truncated (marked in the record).
const responseCaptureMax = 512 << 10

// responseCaptureRingSize is how many recent responses the ring holds
// (covers the dashboard's "last 50 requests" view with headroom).
const responseCaptureRingSize = 128

// CapturedResponse is one captured response body held in memory for the
// dashboard Inspect view. Keyed by the request record id (the same id as the
// captured request body, when captureBodies was on at request time).
type CapturedResponse struct {
	ID          string `json:"id"`
	Status      int    `json:"status"`
	ContentType string `json:"contentType,omitempty"`
	Body        []byte `json:"body,omitempty"`
	// Truncated marks a response that exceeded the per-response cap (the
	// captured body is a prefix).
	Truncated bool `json:"truncated,omitempty"`
}

// ResponseCapture is the in-memory ring of recent response bodies. Nothing is
// persisted: entries live for the process lifetime only and the ring holds
// the most recent responseCaptureRingSize entries. All methods are
// goroutine-safe.
type ResponseCapture struct {
	mu    sync.Mutex
	ring  []CapturedResponse
	index map[string]int
}

// NewResponseCapture builds an empty capture ring.
func NewResponseCapture() *ResponseCapture {
	return &ResponseCapture{index: make(map[string]int)}
}

// Enabled reports whether response capture is on (live setting).
func captureResponsesEnabled(snap *config.Config) bool {
	return snap != nil && snap.Settings.CaptureResponses
}

// captureResponse stores one response in the ring (no-op when the id is
// empty — requests that never got a capture id are not inspectable anyway).
// When redaction is enabled the stored body is scrubbed first.
func (s *Server) captureResponse(id string, status int, ct string, body []byte, truncated bool) {
	snap := s.liveCfg()
	if id == "" || !captureResponsesEnabled(snap) || len(body) == 0 {
		return
	}
	stored := body
	if r := s.redactor(snap); r != nil {
		stored = []byte(r.Redact(string(body)))
	}
	s.Responses.Put(CapturedResponse{
		ID:          id,
		Status:      status,
		ContentType: ct,
		Body:        stored,
		Truncated:   truncated,
	})
}

// Put stores a response, evicting the oldest entry when full.
func (rc *ResponseCapture) Put(rec CapturedResponse) {
	if rc == nil {
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if old, ok := rc.index[rec.ID]; ok {
		rc.ring[old] = CapturedResponse{}
	}
	rc.ring = append(rc.ring, rec)
	rc.index[rec.ID] = len(rc.ring) - 1
	// Compact when the ring grows past its cap: drop the oldest half.
	if len(rc.ring) > responseCaptureRingSize {
		keep := rc.ring[len(rc.ring)/2:]
		rc.ring = append([]CapturedResponse(nil), keep...)
		rc.index = make(map[string]int, len(rc.ring))
		for i, r := range rc.ring {
			if r.ID != "" {
				rc.index[r.ID] = i
			}
		}
	}
}

// Get returns the captured response for a request id (ok=false when absent).
func (rc *ResponseCapture) Get(id string) (CapturedResponse, bool) {
	if rc == nil || id == "" {
		return CapturedResponse{}, false
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	i, ok := rc.index[id]
	if !ok {
		return CapturedResponse{}, false
	}
	return rc.ring[i], true
}

// respTeeWriter wraps the client ResponseWriter and keeps a bounded copy of
// the response body (status + content-type + first responseCaptureMax bytes)
// while every byte still flows to the client untouched. Flush is propagated
// so SSE streaming keeps working; the Flusher check at wrap time preserves
// the streaming fast path.
type respTeeWriter struct {
	http.ResponseWriter
	status    int
	ct        string
	body      []byte
	truncated bool
	// wroteHeader guards the lazy status/ct capture (Write may arrive
	// without WriteHeader for implicit-200 handlers).
	wroteHeader bool
}

func (w *respTeeWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status = status
		w.ct = w.Header().Get("Content-Type")
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *respTeeWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.ct = w.Header().Get("Content-Type")
		w.wroteHeader = true
	}
	if len(w.body) < responseCaptureMax {
		room := responseCaptureMax - len(w.body)
		if len(p) <= room {
			w.body = append(w.body, p...)
		} else {
			w.body = append(w.body, p[:room]...)
			w.truncated = true
		}
	} else {
		w.truncated = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *respTeeWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
