package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// ReplayRequest replays a captured request body (M2). It returns the replayed
// request's outcome record (already stored + published) or an error when the
// body is missing. Replays are attributed to the original record's user (or
// "admin" when unknown), carry ReplayID=<original id>, and bypass the
// response cache WRITE so a replay never poisons the shared cache.
func (s *Server) ReplayRequest(body store.BodyRecord) (*store.RequestRecord, error) {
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
	s.serveInference(recw, nil, body.Path, body.Method, s.styleForPath(body.Path), replayBody(body), rec)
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
	out, err := json.Marshal(m)
	if err != nil {
		return body.RequestJSON
	}
	return out
}

// replayWriter is the minimal ResponseWriter for a replay: the upstream
// response is captured (not streamed to a client).
type replayWriter struct {
	status  int
	header  http.Header
	body    []byte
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
	w.body = append(w.body, p...)
	return len(p), nil
}

func (w *replayWriter) Flush() { w.flushed = true }

// mirrorSettings resolves the mirror configuration (nil when disabled).
func mirrorSettings(snap *config.Config) *mirrorConfig {
	if snap == nil {
		return nil
	}
	st := snap.Settings
	if !st.MirrorEnabled || st.MirrorAccountID == "" {
		return nil
	}
	return &mirrorConfig{
		accountID: st.MirrorAccountID,
		model:     st.MirrorModelOverride,
		endpoint:  st.MirrorEndpoint,
	}
}

// mirrorEnabled reports whether traffic mirroring is configured (M2).
func mirrorEnabled(snap *config.Config) bool {
	return mirrorSettings(snap) != nil
}

// mirrorConfig is the resolved mirror target for one request.
type mirrorConfig struct {
	accountID string
	model     string // empty = same model
	endpoint  string // empty = account's default upstream
}

// mirrorMaxInFlight bounds concurrent mirror copies; mirrorTimeout bounds each.
const (
	mirrorMaxInFlight = 4
	mirrorTimeout     = 2 * time.Minute
)

// mirrorSemaphore returns the slot channel that bounds in-flight mirrors.
func (s *Server) mirrorSemaphore() chan struct{} {
	s.mirrorOnce.Do(func() { s.mirrorSlots = make(chan struct{}, mirrorMaxInFlight) })
	return s.mirrorSlots
}

// startMirror launches the mirror copy in the background so it never delays
// the primary response. It reports whether a copy was launched (the primary
// record is flagged Mirrored only then). The copy runs on its own copies of
// the body and the primary record, detached from the client's context, under
// a bounded timeout. When every slot is busy the copy is dropped and logged.
func (s *Server) startMirror(ctx context.Context, body []byte, path, method string, style upstream.AuthStyle, routeModel, model string, primary *store.RequestRecord) bool {
	cfg := mirrorSettings(s.liveCfg())
	if cfg == nil {
		return false
	}
	if _, ok := s.opts.Accounts.Get(cfg.accountID); !ok {
		return false
	}
	sem := s.mirrorSemaphore()
	select {
	case sem <- struct{}{}:
	default:
		s.logf("mirror dropped for %s: %d copies already in flight", model, mirrorMaxInFlight)
		return false
	}
	bodyCopy := append([]byte(nil), body...)
	snapshot := *primary
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mirrorTimeout)
	go func() {
		defer func() {
			cancel()
			<-sem
		}()
		if mrec := s.mirrorRequest(mctx, bodyCopy, path, method, style, routeModel, model, &snapshot); mrec != nil {
			s.finish(*mrec, mrec.Time)
		}
	}()
	return true
}

// mirrorRequest forwards a copy of body to the mirror account and returns a
// finished (but not yet recorded) RequestRecord for the mirrored call, or nil
// when the mirror is misconfigured. The record carries Mirrored=true,
// ReplayID unset, and the same user attribution as the primary. Errors land
// on the returned record's Error field — the primary path is never affected.
func (s *Server) mirrorRequest(ctx context.Context, body []byte, path, method string, style upstream.AuthStyle, routeModel, model string, primary *store.RequestRecord) *store.RequestRecord {
	cfg := mirrorSettings(s.liveCfg())
	if cfg == nil {
		return nil
	}
	acct, ok := s.opts.Accounts.Get(cfg.accountID)
	if !ok {
		return nil
	}
	start := time.Now().UTC()
	rec := &store.RequestRecord{Time: start}
	rec.UserID = primary.UserID
	rec.UserName = primary.UserName
	rec.Mirrored = true
	rec.Model = model
	rec.AccountID = cfg.accountID
	rec.Provider = string(acct.Provider)

	// Model override: rewrite the body's model field when configured.
	mirrorBody := body
	if cfg.model != "" {
		if env, err := parseEnvelope(body); err == nil && env.Set("model", cfg.model) == nil {
			mirrorBody = env.Bytes()
		}
		rec.Model = cfg.model
	}

	// Forward through the mirror account (no retries, no failover — the
	// mirror is best-effort). The endpoint may be overridden to a full URL.
	status, accountID, finalErr, tokens := s.forwardToAccount(ctx, &acct, mirrorBody, path, method, style, cfg.endpoint, rec.Model)
	rec.AccountID = accountID
	rec.Status = status
	rec.Tokens = tokens
	if finalErr != nil {
		rec.Error = finalErr.Error()
	}
	return rec
}

// forwardToAccount forwards one request body to a specific account (no
// retries). When endpoint is non-empty it overrides the upstream base URL for
// the request (M2 mirroring). Command Code accounts go through the gateway
// envelope conversion.
func (s *Server) forwardToAccount(ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle, endpoint, model string) (int, string, error, store.Tokens) {
	if acct.Provider == config.ProviderCommandCode {
		if s.opts.Command == nil {
			return 0, acct.ID, fmt.Errorf("commandcode provider not configured"), store.Tokens{}
		}
		ccInput, err := translateCCResponsesBody(path, body)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		ccBody, err := mapModelToCommandSlug(s.opts.Command, ccInput)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		req, err := s.opts.Command.NewGenerateRequest(ctx, ccBody, acct.Key)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		if endpoint != "" {
			req.URL.Scheme, req.URL.Host, req.URL.Path = endpointURLParts(endpoint, "/alpha/generate")
		}
		resp, err := s.send(req, acct)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 400 {
			tokens := parseStreamingUsage(resp)
			return resp.StatusCode, acct.ID, nil, tokens
		}
		// Drain and classify the error.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, acct.ID, upstream.ParseCommandError(resp, errBody), store.Tokens{}
	}

	if acct.Provider == config.ProviderOpenDesign {
		if s.opts.OpenDesign == nil {
			return 0, acct.ID, fmt.Errorf("open-design provider not configured"), store.Tokens{}
		}
		req, err := s.openDesignRequest(ctx, acct, body, path, method)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		if endpoint != "" {
			u := strings.TrimRight(endpoint, "/") + path
			if req.URL, err = url.Parse(u); err != nil {
				return 0, acct.ID, err, store.Tokens{}
			}
		}
		resp, err := s.send(req, acct)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode < 400 {
			tokens := parseStreamingUsage(resp)
			return resp.StatusCode, acct.ID, nil, tokens
		}
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, acct.ID, upstream.ParseError(resp, errBody), store.Tokens{}
	}

	client := s.opts.Client
	u := client.BaseURL() + path
	if endpoint != "" {
		u = strings.TrimRight(endpoint, "/") + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, acct.ID, err, store.Tokens{}
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	applyAuth(req, acct.Key, style)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "opencode/1.18.29")
	applyOpenCodeIdentity(req, body)
	resp, err := s.send(req, acct)
	if err != nil {
		return 0, acct.ID, err, store.Tokens{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 400 {
		tokens := parseStreamingUsage(resp)
		return resp.StatusCode, acct.ID, nil, tokens
	}
	errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, acct.ID, upstream.ParseError(resp, errBody), store.Tokens{}
}

// endpointURLParts splits an endpoint override into scheme+host and returns
// them for the Command Code generate path.
func endpointURLParts(endpoint, fallbackPath string) (scheme, host, path string) {
	if u, err := url.Parse(endpoint); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme, u.Host, u.Path
	}
	return "", "", fallbackPath
}
