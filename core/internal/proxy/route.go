package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/vision"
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

// parseStreamingUsage drains a non-streaming upstream response body and parses
// token usage from it (mirrors: the mirror call does not stream to any
// client, so the full body is available). Command Code gateway NDJSON finish
// events carry the usage in totalUsage (OpenAI/Anthropic shapes are handled by
// parseUsageTokens).
func parseStreamingUsage(resp *http.Response) store.Tokens {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return store.Tokens{}
	}
	// NDJSON: scan each line for a finish event with totalUsage.
	var doc struct {
		Type       string `json:"type"`
		TotalUsage *struct {
			InputTokens       int `json:"inputTokens"`
			OutputTokens      int `json:"outputTokens"`
			TotalTokens       int `json:"totalTokens"`
			InputTokenDetails *struct {
				CacheReadTokens *int `json:"cacheReadTokens"`
			} `json:"inputTokenDetails"`
		} `json:"totalUsage"`
	}
	lines := strings.Split(string(body), "\n")
	for _, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		if json.Unmarshal([]byte(ln), &doc) == nil && doc.TotalUsage != nil {
			t := doc.TotalUsage
			// The gateway's inputTokens includes cache reads (OpenAI-style);
			// keep them as the Cached subset and never re-add them to Total.
			cached := 0
			cachePresent := false
			if t.InputTokenDetails != nil && t.InputTokenDetails.CacheReadTokens != nil {
				cached = *t.InputTokenDetails.CacheReadTokens
				cachePresent = true
			}
			provenance := store.CacheUnknown
			if cachePresent {
				if cached > 0 {
					provenance = store.CacheObserved
				} else {
					provenance = store.CacheSynthesized
				}
			}
			return store.Tokens{
				Input:           t.InputTokens,
				Output:          t.OutputTokens,
				Cached:          cached,
				Total:           t.InputTokens + t.OutputTokens,
				Reported:        true,
				CacheProvenance: provenance,
			}
		}
	}
	return parseUsageTokens(body)
}

// newRequestID returns a unique request id for capture/replay (M2).
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (s *Server) logf(format string, args ...any) {
	log.Printf("proxy: "+format, args...)
}

// pipeResponse streams an upstream response to the client byte-for-byte,
// flushing after every chunk. It returns parsed token usage if available.
// Command Code responses (gateway NDJSON) are converted to OpenAI SSE on the
// fly; a caller that asked for a whole response (stream:false) gets one JSON
// body assembled from the stream instead of an SSE stream it never asked for.
//
// The returned error is the first failed copy (an upstream read or a client
// write). The status line is already sent by then, so the caller records it
// on the request instead of retrying.
func (s *Server) pipeResponse(w http.ResponseWriter, resp *http.Response, isCommand bool, streaming bool, model string) (store.Tokens, error) {
	defer func() { _ = resp.Body.Close() }()
	copyInferenceHeaders(w.Header(), resp.Header)
	if isCommand && !streaming {
		// Non-streaming caller: assemble the chat.completions body from the
		// converted chunks and write it once, with a real Content-Length
		// (codex-router relay.mjs:111-130). Headers are not yet committed,
		// so a mid-stream gateway error can still surface as a 502.
		return s.pipeCommandNonStreaming(w, resp.StatusCode, model, resp), nil
	}
	if isCommand {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.WriteHeader(resp.StatusCode)

	var tokens store.Tokens
	if flusher, ok := w.(http.Flusher); ok {
		fw := &flushWriter{w: w, f: flusher}
		if isCommand {
			// Convert gateway NDJSON → OpenAI SSE incrementally (first
			// frame before upstream EOF) and sniff usage from the
			// converted stream (usage arrives in the finish event).
			conv := &upstream.CommandStreamConverter{}
			conv.RestoreToolNames(upstream.ToolNameRestore(resp.Request))
			pr := &sniffReader{r: &commandToSSEReader{src: resp.Body, conv: conv}}
			_, copyErr := io.Copy(fw, pr)
			return pr.tokens, copyErr
		}
		// Sniff a small prefix so we can parse usage for JSON/SSE responses
		// while still streaming transparently.
		pr := &sniffReader{r: resp.Body}
		_, copyErr := io.Copy(fw, pr)
		return pr.tokens, copyErr
	}
	_, copyErr := io.Copy(w, resp.Body)
	return tokens, copyErr
}

// strAny returns v as a string ("" for non-strings).
func strAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// intAny returns v as an int (0 for non-numeric).
func intAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	default:
		return 0
	}
}

// sniffWindow is how much of a reply the sniffer keeps at each end: the first
// sniffWindow bytes (Anthropic message_start and any early usage) and the last
// sniffWindow bytes (the final usage of a chat, Responses or SSE reply).
const sniffWindow = 64 << 10

// sniffReader forwards a reply unchanged while recording its usage. It keeps a
// head and a tail window and parses them once, when the reply ends (EOF or a
// read error), so a reply of any size is sniffed in one pass with no per-read
// re-parse. A reply shorter than sniffWindow is parsed whole.
type sniffReader struct {
	r      io.Reader
	head   []byte
	tail   []byte
	total  int
	parsed bool
	tokens store.Tokens
}

func (s *sniffReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.observe(p[:n])
	}
	if err != nil && !s.parsed {
		s.parse()
	}
	return n, err
}

// observe appends one chunk to the head window and the sliding tail window.
func (s *sniffReader) observe(b []byte) {
	s.total += len(b)
	if room := sniffWindow - len(s.head); room > 0 {
		k := min(room, len(b))
		s.head = append(s.head, b[:k]...)
	}
	s.tail = append(s.tail, b...)
	// Trim lazily: let the tail grow to twice the window, then keep the last
	// window, so the copy cost is amortized instead of per read.
	if len(s.tail) > 2*sniffWindow {
		s.tail = append(s.tail[:0:0], s.tail[len(s.tail)-sniffWindow:]...)
	}
}

// parse extracts usage once the reply has ended. A whole reply is parsed from
// the head. A larger one folds the head (early usage) and the tail (final
// usage) together, the tail winning for any counter it reports.
func (s *sniffReader) parse() {
	s.parsed = true
	var tokens store.Tokens
	if s.total <= len(s.head) {
		tokens = parseUsageTokens(s.head)
	} else {
		tokens = parseUsageTokens(s.head)
		if tail, ok := parseTailUsage(s.tail); ok {
			tokens = mergeUsage(tokens, tail)
		} else {
			tokens = mergeUsage(tokens, parseUsageTokens(s.tail))
		}
	}
	if tokens.Reported || tokens.Input > 0 || tokens.Output > 0 || tokens.Total > 0 ||
		tokens.Cached > 0 || tokens.CacheWrite > 0 {
		s.tokens = tokens
	}
}

// writeUpstreamError passes an upstream error response through unchanged
// (status, retry-after, content-type, body).
func writeUpstreamError(w http.ResponseWriter, resp *http.Response, uerr *upstream.Error, body []byte) {
	h := w.Header()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		h.Set("Content-Type", ct)
	} else {
		h.Set("Content-Type", "text/plain;charset=UTF-8")
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		h.Set("Retry-After", ra)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func writeBadGateway(w http.ResponseWriter, err error) {
	http.Error(w, "upstream request failed: "+err.Error(), http.StatusBadGateway)
}

// writeMalformedBody renders an unusable client body as the 400 it is. Before
// this, a body that failed JSON decoding inside the Command Code converter was
// returned as a transport error and surfaced as 502 Bad Gateway, blaming the
// upstream for a client mistake.
func writeMalformedBody(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"message": err.Error(),
		},
	})
}

func writeAuthError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": "AuthError", "message": msg},
	})
}

// writeBudgetExceeded renders the per-user monthly budget rejection as a 429
// JSON error (opencode surfaces the message to the user).
func writeBudgetExceeded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "BudgetExceededError",
			"message": "user monthly budget exceeded",
		},
	})
}

// writeRateLimitExceeded renders the per-user rate-limit rejection as a 429
// JSON error with a Retry-After header (seconds until the minute bucket
// rolls over).
func writeRateLimitExceeded(w http.ResponseWriter, retryAfterSecs int) {
	if retryAfterSecs < 1 {
		retryAfterSecs = 1
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSecs))
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "RateLimitExceededError",
			"message": fmt.Sprintf("user rate limit exceeded (retry in %ds)", retryAfterSecs),
		},
	})
}

// writeUnsupportedProtocol renders the refusal for a model that the proxy
// cannot serve over the requested endpoint (400 invalid_request_error).
func writeUnsupportedProtocol(w http.ResponseWriter, model, path string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"message": fmt.Sprintf("model %s is not served over %s", model, path),
		},
	})
}

// writeModelAccessDenied renders the per-user model access rejection as a 403
// JSON error (opencode surfaces the message to the user).
func writeModelAccessDenied(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "ModelAccessDeniedError",
			"message": "model not allowed for this user",
		},
	})
}

// estimateInputTokens returns a cheap estimate of the request's input tokens
// for the TPM rate limit: the JSON message content lengths (chars) divided by
// 4, capped at 1000 so a single request can never dominate the whole minute.
// When the body has no parseable messages the estimate falls back to 1000.
// It handles both chat.completions (messages) and responses (input) shapes.
func estimateInputTokens(body []byte) int {
	var doc struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
		Input []struct {
			Content any `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 1000
	}
	var chars int
	for _, m := range doc.Messages {
		switch v := m.Content.(type) {
		case string:
			chars += len(v)
		case []any:
			for _, p := range v {
				if pm, ok := p.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok {
						chars += len(t)
					} else if t, ok := pm["input_text"].(string); ok {
						chars += len(t)
					}
				}
			}
		}
	}
	for _, m := range doc.Input {
		switch v := m.Content.(type) {
		case string:
			chars += len(v)
		case []any:
			for _, p := range v {
				if pm, ok := p.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok {
						chars += len(t)
					} else if t, ok := pm["input_text"].(string); ok {
						chars += len(t)
					}
				}
			}
		}
	}
	if chars == 0 {
		return 1000
	}
	tokens := chars / 4
	if tokens > 1000 {
		tokens = 1000
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// proxyToken returns the optional enforcement token.
func (s *Server) proxyToken() string {
	if snap := s.liveCfg(); snap != nil {
		return snap.Settings.ProxyToken
	}
	return ""
}

// recordVisionRead appends a synthetic request record for one bridged read
// (R6.3 / VISION_BRIDGE_REQUIREMENTS.md §4.8): model = the engine's model,
// account = the engine's account, status/latency/tokens from the read outcome.
// The record is a normal request record (replayed:false) and never re-enters
// the bridge. User attribution is copied from the main request.
func (s *Server) recordVisionRead(main store.RequestRecord, ru vision.ReadUsage) {
	// The record timestamp reflects when the read started (finish recomputes
	// LatencyMS from the start we pass it).
	start := time.Now().Add(-time.Duration(ru.LatencyMS) * time.Millisecond)
	rec := store.RequestRecord{
		Time:            start.UTC(),
		Model:           ru.Model,
		AccountID:       ru.AccountID,
		Provider:        ru.Engine,
		UserID:          main.UserID,
		UserName:        main.UserName,
		SessionID:       main.SessionID,
		ParentSessionID: main.ParentSessionID,
		Status:          ru.Status,
		Tokens:          ru.Tokens,
	}
	if ru.Error != "" {
		rec.Error = ru.Error
	}
	// Estimated cost from the parsed tokens via the per-model price table
	// (estimator-only data, same as the main request path).
	prices := livePrices(s.liveCfg())
	rec.EstimatedCost = estimateCost(ru.Model, ru.Tokens, prices)
	s.finish(rec, start)
}

// finish records the outcome to the store and SSE bus.
func (s *Server) finish(rec store.RequestRecord, start time.Time) {
	rec.LatencyMS = time.Since(start).Milliseconds()
	// M4: scrub error strings that may echo keys/paths from the upstream
	// before anything is persisted or streamed. The SSE event carries the
	// scrubbed error too (it is built from rec below).
	if rec.Error != "" {
		if r := s.redactor(s.liveCfg()); r != nil {
			rec.Error = r.Redact(rec.Error)
		}
	}
	if s.opts.Store != nil && s.opts.Store.Log != nil {
		if err := s.opts.Store.Log.Append(rec); err != nil {
			log.Printf("proxy: record request: %v", err)
		}
	}
	// The durable ledger gets every finished request (budgets, local usage).
	if s.opts.Store != nil {
		s.opts.Store.Ledger.Add(rec)
	}
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{Type: EventRequestDone, Request: &rec})
	}
}
