package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/jsonx"
	"github.com/goproxy/goproxy-core/internal/store"
)

// ReplayRequest replays a captured request body (M2). It returns the replayed
// request's outcome record (already stored + published) or an error when the
// body is missing. Replays are attributed to the original record's user (or
// "admin" when unknown) and carry ReplayID=<original id>. It ends with ctx.
func (s *Server) ReplayRequest(ctx context.Context, body store.BodyRecord) (*store.RequestRecord, error) {
	if body.Redacted {
		return nil, store.ErrBodyRedacted
	}
	start := time.Now().UTC()
	rec := &store.RequestRecord{Time: start, ReplayID: body.ID}
	// Best-effort: look up the original record for its user attribution. The
	// replay inherits the original user (or "admin" when unknown).
	if s.opts.Store != nil && s.opts.Store.Log != nil {
		if recs, err := s.opts.Store.Log.Recent(0); err == nil {
			for i := range recs {
				if recs[i].ID == body.ID {
					rec.UserID = recs[i].UserID
					rec.UserName = recs[i].UserName
					break
				}
			}
		}
	}
	if rec.UserID == "" {
		rec.UserID = "admin"
	}

	// Replay through the normal proxy machinery with an explicit body. The
	// request is unauthenticated (admin-triggered) so attribution comes from
	// the original record. Use a synthetic request-less context via a
	// recorder writer: the caller streams the real response out.
	recw := &replayWriter{}
	s.serveInference(ctx, recw, nil, body.Path, body.Method, s.styleForPath(body.Path), replayBody(body), rec)
	return rec, nil
}

// replayBody returns the stored body with its model set back to the
// provider-scoped route model, so the replay keeps the original provider pin
// (the stored copy has the prefix stripped by extractModel).
func replayBody(body store.BodyRecord) []byte {
	if body.RouteModel == "" {
		return body.RequestJSON
	}
	var m map[string]any
	if err := json.Unmarshal(body.RequestJSON, &m); err != nil {
		return body.RequestJSON
	}
	m["model"] = body.RouteModel
	out, err := jsonx.Marshal(m)
	if err != nil {
		return body.RequestJSON
	}
	return out
}

// replayWriter is the minimal ResponseWriter for a replay: only the outcome
// counts, the answer itself is dropped.
type replayWriter struct {
	status  int
	header  http.Header
	flushed bool
}

func (w *replayWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *replayWriter) WriteHeader(status int) {
	w.status = status
}

func (w *replayWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(p), nil
}

func (w *replayWriter) Flush() { w.flushed = true }
