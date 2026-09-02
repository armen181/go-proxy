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
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// retryClassMax is the max extra attempts per request for the generic
// 429/5xx class (Section 5.2: "up to 2 extra attempts").
const retryClassMax = 2

// routeInference implements the Section 5.2 request lifecycle:
//
//	parse body (≤32MB) → extract model → router.Pick → rewrite auth for the
//	target format → forward (no context timeout for streaming; 120s response
//	header timeout) → on pre-stream error: fail over to the next account;
//	after the first byte → pure byte-pipe with flush-per-chunk, no retries →
//	record outcome → store + SSE event.
func (s *Server) routeInference(w http.ResponseWriter, r *http.Request, path string, style upstream.AuthStyle) {
	start := time.Now()
	var rec store.RequestRecord
	rec.Time = start.UTC()

	// 1. Body (capped).
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if len(body) > MaxBodyBytes {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	s.serveInference(w, r, path, r.Method, style, body, &rec)
}

// serveInference runs the full request lifecycle over an explicit body +
// method + path, filling in rec (the caller seeds Time and, for replays,
// ReplayID). It is the shared path for live requests (routeInference),
// admin-initiated replays (M2) and traffic mirroring (M2).
func (s *Server) serveInference(w http.ResponseWriter, r *http.Request, path, method string, style upstream.AuthStyle, body []byte, rec *store.RequestRecord) {
	start := rec.Time
	if start.IsZero() {
		start = time.Now()
		rec.Time = start.UTC()
	}
	routeModel, model, body := extractModel(body)
	rec.Model = model

	// Auto-translate between chat and responses for muse-spark (responses-only)
	// when a stale opencode provider still sends it via /v1/chat. This makes
	// the proxy robust to provider configs that lag behind model moves
	// (muse-spark moved chat→responses 2026-09-02). Other ProtocolResponses
	// models (grok, gpt-5.6-luna) are intentionally not auto-translated to
	// keep tests deterministic.
	if strings.Contains(model, "muse-spark") {
		if proto := config.ProtocolForModel(model); proto == config.ProtocolResponses && path == "/v1/chat/completions" {
			origLen := len(body)
			if nb, ok := chatToResponses(body); ok {
				body = nb
				path = "/v1/responses"
				style = upstream.AuthBearer
				log.Printf("proxy: translated chat->responses for model %s: %d->%d bytes", model, origLen, len(nb))
			}
		} else if proto == config.ProtocolChat && path == "/v1/responses" {
			origLen := len(body)
			if nb, ok := responsesToChat(body); ok {
				body = nb
				path = "/v1/chat/completions"
				style = upstream.AuthBearer
				log.Printf("proxy: translated responses->chat for model %s: %d->%d bytes", model, origLen, len(nb))
			}
		}
	}
	// Correct muse-spark output limit 32k→64k (opencode go subscription is 64k,
	// hovhannis: limit.output 64000). Some clients/proxies send 32000 (mimo
	// default) and hit max_output_tokens → incomplete at 32k → stop.
	if strings.Contains(model, "muse-spark") {
		var m map[string]any
		if err := json.Unmarshal(body, &m); err == nil {
			if v, ok := m["max_output_tokens"]; ok {
				if n, ok := v.(float64); ok && n == 32000 {
					m["max_output_tokens"] = 64000
					if b, err := json.Marshal(m); err == nil {
						body = b
						log.Printf("proxy: corrected max_output_tokens 32000->64000 for %s", model)
					}
				}
			} else if v, ok := m["max_tokens"]; ok {
				if n, ok := v.(float64); ok && n == 32000 {
					m["max_tokens"] = 64000
					if b, err := json.Marshal(m); err == nil {
						body = b
						log.Printf("proxy: corrected max_tokens 32000->64000 for %s", model)
					}
				}
			} else {
				// No limit set → ensure 64k for muse-spark so it doesn't default to 32k.
				// Only for responses path; chat will be handled via translation above.
				if path == "/v1/responses" {
					m["max_output_tokens"] = 64000
					if b, err := json.Marshal(m); err == nil {
						body = b
					}
				}
			}
		}
	}

	// Attribute the request to an API user by its bearer token (when the
	// users registry is configured and the token matches an enabled user).
	if s.opts.Users != nil && r != nil {
		if uid := s.opts.Users.ByToken(bearerToken(r)); uid != "" {
			rec.UserID = uid
			if u, ok := s.opts.Users.Get(uid); ok {
				rec.UserName = u.Name
			}
		}
	}

	// Attach the incoming headers to the context for upstream forwarding.
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
		ctx = context.WithValue(ctx, incomingHeadersKey{}, r.Header)
	}

	// 2. Optional proxy token enforcement (skipped for admin-initiated
	// replays — the admin API is already authenticated).
	if tok := s.proxyToken(); tok != "" && rec.ReplayID == "" && r != nil && bearerToken(r) != tok {
		writeAuthError(w, "Invalid API key provided.")
		rec.Status = http.StatusUnauthorized
		s.finish(*rec, start)
		return
	}

	// 3. Per-user monthly budget enforcement: a user already over their
	// calendar-month budget is rejected before routing. The check runs on the
	// accumulated spend from the request log (estimated costs); a single
	// request may still push the total slightly past the cap.
	if rec.UserID != "" && s.opts.Users != nil {
		if u, ok := s.opts.Users.Get(rec.UserID); ok && u.MonthlyBudget > 0 {
			var recs []store.RequestRecord
			if s.opts.Store != nil && s.opts.Store.Log != nil {
				var err error
				if recs, err = s.opts.Store.Log.Recent(0); err != nil {
					log.Printf("proxy: read request log for budget check: %v", err)
				}
			}
			if s.opts.Users.MonthlySpend(recs, rec.UserID, start) >= u.MonthlyBudget {
				writeBudgetExceeded(w)
				rec.Status = http.StatusTooManyRequests
				rec.Error = "user monthly budget exceeded"
				s.finish(*rec, start)
				return
			}
		}
	}

	// 3b. Per-user rate limits (requests/minute + tokens/minute): the request
	// is rejected with 429 before routing when the user's RPM or TPM cap for
	// the current minute is exhausted. The token count is a cheap estimate
	// derived from the request body (see estimateInputTokens).
	if rec.UserID != "" && s.opts.Users != nil {
		if allowed, retryAfter := s.opts.Users.Allow(rec.UserID, estimateInputTokens(body)); !allowed {
			writeRateLimitExceeded(w, retryAfter)
			rec.Status = http.StatusTooManyRequests
			rec.Error = fmt.Sprintf("user rate limit exceeded (retry in %ds)", retryAfter)
			s.finish(*rec, start)
			return
		}
	}

	// 3c. Per-user model access control: a user whose allow/deny model lists
	// reject the requested model is refused with 403 before any routing or
	// upstream call. routeModel keeps the provider-scoped id (e.g.
	// "commandcode/deepseek/deepseek-v4-flash"); the registry matches it
	// normalized (vendor prefix stripped, lowercase, non-alphanumerics
	// removed), so a bare "deepseek-v4-flash" entry covers it. Unknown users
	// are always allowed (no model lists on an unattributed request).
	if rec.UserID != "" && s.opts.Users != nil {
		if !s.opts.Users.ModelAllowed(rec.UserID, routeModel) {
			writeModelAccessDenied(w)
			rec.Status = http.StatusForbidden
			rec.Error = "model not allowed for this user"
			s.finish(*rec, start)
			return
		}
	}

	// 3d. Tool-result aging (TOOL_RESULT_AGING_REQUIREMENTS.md §3.2): after
	// the user checks (a 403/429 must not be preceded by work) and BEFORE the
	// vision bridge (order per the doc: aging first, bridge second — aged
	// receipts are plain text, so the bridge sees smaller payloads). When
	// enabled, old large tool results the model already acted on are replaced
	// by compact receipts in the forwarded body; the aged body flows through
	// the retry/failover machinery unchanged (one aging pass per request, not
	// per candidate). Disabled / never-configured → no-op, body unchanged.
	if s.opts.Aging != nil {
		st := s.opts.Live().Settings.ToolResultAging
		if st != nil && st.Enabled {
			out, ast, changed := aging.MaybeAge(body, aging.Options{MinBytes: st.MinBytes, Frontier: st.Frontier}, s.opts.Aging.MaybeRetain)
			if changed {
				body = out
				rec.ToolResultsAged = ast.Aged
				rec.ToolResultBytesSaved = ast.BytesSaved
			}
		}
	}

	// 3e. Response cache (M1): when enabled, a non-streaming request with an
	// identical normalized identity is served from memory — no upstream call,
	// no token usage, no re-billing. Cache hits are recorded with Status=200
	// and CacheHit=true; tokens stay zero (unknown). The cache stays nil for
	// streaming requests (never cached, per the safety rule). Replays (M2)
	// bypass the cache WRITE (they are real requests) but may still read.
	var cache *ResponseCache
	if s.cacheEnabled() && !requestIsStreaming(body) {
		cache = s.responseCache()
		key := cacheKey(method, path, routeModel, body)
		if hit, ok := cache.Get(key); ok {
			w.Header().Set("Content-Type", hit.ct)
			w.Header().Set("X-GoProxy-Cache", "hit")
			w.WriteHeader(hit.status)
			_, _ = w.Write(hit.body)
			if s.captureResponsesEnabled() && rec.ID != "" {
				s.captureResponse(rec.ID, hit.status, hit.ct, hit.body, false)
			}
			rec.Status = http.StatusOK
			rec.CacheHit = true
			rec.Error = ""
			s.finish(*rec, start)
			return
		}
	}

	// 3f. Capture the request body (M2) when enabled: assign the record a
	// unique id and write {id, time, method, path, requestJSON} to the bodies
	// ring. requests.log itself stays content-free. When the M4 redaction
	// layer is enabled the stored JSON is scrubbed first (the forwarded body
	// is never touched — redaction only affects what is persisted).
	// Also assign an ID when response capture is enabled (so request and
	// response can be correlated via Inspect even if request bodies are not
	// captured — the ID is still needed for the response ring).
	if rec.ID == "" && (s.captureBodies() || s.captureResponsesEnabled()) {
		rec.ID = newRequestID()
	}
	if s.captureBodies() && rec.Captured == false && rec.ID != "" {
		if s.opts.Store != nil {
			stored := append([]byte(nil), body...)
			if r := s.redactor(); r != nil {
				stored = []byte(r.Redact(string(stored)))
			}
			// Only append the body once per request (first time we have an ID).
			// Re-check that we haven't already captured for this ID by seeing
			// if the body for this ID already exists — but simpler: just append
			// if we just created the ID and captureBodies is on.
			if err := s.opts.Store.AppendBody(store.BodyRecord{
				ID:          rec.ID,
				Time:        start.UTC(),
				Method:      method,
				Path:        path,
				RequestJSON: stored,
			}); err != nil {
				log.Printf("proxy: capture request body: %v", err)
			} else {
				rec.Captured = true
			}
		}
	}

	// 3g. Vision bridge: run the decision ladder after the user checks (a 403
	// for a disallowed model must not spend a vision read) and before
	// Pick/forward. When the target model cannot see images and the request
	// carries image parts, the bridge either reads each image with a vision
	// engine and substitutes fenced evidence (enabled) or strips into a
	// readable placeholder (off) — the rewritten body flows through the
	// existing retry/failover machinery unchanged, so a failover retry reuses
	// it (the vision read is never repeated per retry).
	if s.opts.Vision != nil {
		// R6.3: each bridged read is recorded as its own request record
		// (model = engine, account = engine's account, replayed:false) so the
		// request log + dashboard show vision usage like any other account
		// usage. The callback is attached to the context; the bridge invokes
		// it once per engine call (success or failure). Synthetic records —
		// never re-entered into the bridge.
		vctx := vision.WithReadRecorder(ctx, func(ru vision.ReadUsage) {
			s.recordVisionRead(*rec, ru)
		})
		if bridged, stats := s.opts.Vision.MaybeBridge(vctx, routeModel, body); stats.Bridged || stats.Stripped || stats.ReadErrors > 0 {
			body = bridged
			rec.VisionReads = stats.EvidenceReplaced
			if stats.Bridged {
				rec.VisionEngine = stats.Engine
			}
		}
	}

	// 4. Pick the first candidate.
	pick := s.opts.Router.Pick(routeModel)
	if pick.AccountID == "" {
		if pick.Error != nil {
			// Synthesized GoUsageLimitError — the router found no eligible
			// account. Publish an "all-limited" event so the UI/notifications
			// layer can react (ARCHITECTURE.md §7).
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type:    EventAllLimited,
					Message: "all accounts limited: " + pick.Error.Message,
					Request: &store.RequestRecord{Model: model},
				})
			}
			writeSynthesizedLimit(w, pick.Error)
			rec.Status = pick.Error.StatusCode
			rec.Error = pick.Error.Message
			s.finish(*rec, start)
		} else {
			http.Error(w, "no eligible account", http.StatusServiceUnavailable)
			rec.Status = http.StatusServiceUnavailable
			s.finish(*rec, start)
		}
		return
	}

	// 4b. Traffic mirroring (M2): when enabled, a non-streaming request that
	// is not itself a replay or a mirror is also forwarded to the mirror
	// account. The mirrored copy is fire-and-forget: failures only land on
	// the mirror's own record and never affect the primary response.
	if s.mirrorEnabled() && rec.ReplayID == "" && !rec.Mirrored && !requestIsStreaming(body) {
		if mrec := s.mirrorRequest(ctx, body, path, method, style, routeModel, model, rec); mrec != nil {
			s.finish(*mrec, mrec.Time)
			rec.Mirrored = true
		}
	}

	// 5. Forward with transparent failover. The picked account must be first
	// in the retry chain (rotate candidates so it leads; the rest of the
	// chain order is preserved for failover).
	cands := s.opts.Router.Candidates(routeModel)
	for i, c := range cands {
		if c == pick.AccountID {
			cands = append(append([]string(nil), cands[i:]...), cands[:i]...)
			break
		}
	}
	rec.BestEffort = pick.BestEffort
	// Wrap the writer so a cacheable (non-streaming, 200, JSON) response body
	// is captured for the cache (M1) while streaming unchanged to the client.
	// Replays (M2) bypass the cache write so a replay never poisons the
	// shared cache with its own response.
	var cw *cacheCaptureWriter
	if cache != nil && rec.ReplayID == "" {
		cw = &cacheCaptureWriter{ResponseWriter: w}
		w = cw
	}
	// Wrap for response capture (Inspect) when enabled — captures the final
	// bytes sent to the client (including cache hits and streamed responses).
	var rtw *respTeeWriter
	if s.captureResponsesEnabled() && rec.ID != "" {
		rtw = &respTeeWriter{ResponseWriter: w}
		w = rtw
	}
	status, accountID, finalErr, tokens := s.forwardWithRetry(ctx, w, body, path, style, cands, model)
	rec.AccountID = accountID
	// Record which provider group served the request (the picked account's
	// owning group; "" when the request resolved through flat routing).
	if pick.GroupID != "" && pick.AccountID == accountID {
		rec.GroupID = pick.GroupID
	} else if accountID != "" {
		rec.GroupID = s.opts.Router.GroupOf(accountID)
	}
	// Record which provider actually served the request (for stats).
	if accountID != "" {
		if a, ok := s.opts.Accounts.Get(accountID); ok {
			rec.Provider = string(a.Provider)
		}
	}
	rec.Status = status
	rec.Tokens = tokens
	// Estimated cost from the parsed tokens via the per-model price table
	// (estimator-only data; Section 5.5). The live config's price table wins
	// when present, else the built-in defaults.
	prices := config.DefaultPriceTable()
	if s.opts.Live != nil {
		if live := s.opts.Live(); live != nil && len(live.Prices) > 0 {
			prices = live.Prices
		}
	}
	rec.EstimatedCost = estimateCost(model, tokens, prices)
	if finalErr != nil {
		rec.Error = finalErr.Error()
	}
	// Store the response in the cache for the next identical request (M1):
	// only non-streaming 200 JSON responses are cached (the capture wrapper
	// recorded the body during the pipeResponse copy). Tool-calling responses
	// are excluded inside Put (replaying one without executing the tool is
	// wrong).
	if cache != nil && cw != nil && cw.cacheable && len(cw.body) > 0 {
		cache.Put(cacheKey(method, path, routeModel, body), cw.status, cw.ct, cw.body)
	}
	if rtw != nil {
		s.captureResponse(rec.ID, rtw.status, rtw.ct, rtw.body, rtw.truncated)
	}
	s.finish(*rec, start)
}

// captureBodies reads the live captureBodies setting.
func (s *Server) captureBodies() bool {
	if s.opts.Live == nil {
		return false
	}
	return s.opts.Live().Settings.CaptureBodies
}

// ReplayRequest replays a captured request body (M2). It returns the replayed
// request's outcome record (already stored + published) or an error when the
// body is missing. Replays are attributed to the original record's user (or
// "admin" when unknown), carry ReplayID=<original id>, and bypass the
// response cache WRITE so a replay never poisons the shared cache.
func (s *Server) ReplayRequest(body store.BodyRecord) (*store.RequestRecord, error) {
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
	s.serveInference(recw, nil, body.Path, body.Method, s.styleForPath(body.Path), body.RequestJSON, rec)
	return rec, nil
}

// styleForPath resolves the auth style for a replayed path.
func (s *Server) styleForPath(path string) upstream.AuthStyle {
	if path == "/v1/messages" {
		return upstream.AuthXAPIKey
	}
	return upstream.AuthBearer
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
func (s *Server) mirrorSettings() *mirrorConfig {
	if s.opts.Live == nil {
		return nil
	}
	st := s.opts.Live().Settings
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
func (s *Server) mirrorEnabled() bool {
	return s.mirrorSettings() != nil
}

// mirrorConfig is the resolved mirror target for one request.
type mirrorConfig struct {
	accountID string
	model     string // empty = same model
	endpoint  string // empty = account's default upstream
}

// mirrorRequest forwards a copy of body to the mirror account and returns a
// finished (but not yet recorded) RequestRecord for the mirrored call, or nil
// when the mirror is misconfigured. The record carries Mirrored=true,
// ReplayID unset, and the same user attribution as the primary. Errors land
// on the returned record's Error field — the primary path is never affected.
func (s *Server) mirrorRequest(ctx context.Context, body []byte, path, method string, style upstream.AuthStyle, routeModel, model string, primary *store.RequestRecord) *store.RequestRecord {
	cfg := s.mirrorSettings()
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
		var m map[string]any
		if json.Unmarshal(body, &m) == nil {
			m["model"] = cfg.model
			if b, err := json.Marshal(m); err == nil {
				mirrorBody = b
			}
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
		ccBody, err := mapModelToCommandSlug(s.opts.Command, body)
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
		resp, err := s.opts.Command.Do(req)
		if err != nil {
			return 0, acct.ID, err, store.Tokens{}
		}
		defer resp.Body.Close()
		if resp.StatusCode < 400 {
			tokens := parseStreamingUsage(resp)
			return resp.StatusCode, acct.ID, nil, tokens
		}
		// Drain and classify the error.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, acct.ID, upstream.ParseCommandError(resp, errBody), store.Tokens{}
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
	applyAuth(req, acct.Key, style)
	req.Header.Set("Content-Type", "application/json")
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	resp, err := client.Do(req)
	if err != nil {
		return 0, acct.ID, err, store.Tokens{}
	}
	defer resp.Body.Close()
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
				CacheReadTokens int `json:"cacheReadTokens"`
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
			cached := 0
			if t.InputTokenDetails != nil {
				cached = t.InputTokenDetails.CacheReadTokens
			}
			return store.Tokens{Input: t.InputTokens, Output: t.OutputTokens, Cached: cached, Total: t.TotalTokens}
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

// forwardWithRetry runs the retry state machine across the candidate chain and
// returns the final response status, the account used, the last error (if any)
// and any parsed token usage.
func (s *Server) forwardWithRetry(ctx context.Context, w http.ResponseWriter, body []byte, path string, style upstream.AuthStyle, candidates []string, model string) (int, string, error, store.Tokens) {
	return s.forwardWithRetryMethod(ctx, w, body, path, http.MethodPost, style, candidates, model)
}

// forwardWithRetryMethod is forwardWithRetry with an explicit method (replays
// reuse the captured method).
func (s *Server) forwardWithRetryMethod(ctx context.Context, w http.ResponseWriter, body []byte, path, method string, style upstream.AuthStyle, candidates []string, model string) (int, string, error, store.Tokens) {
	var lastErr error
	classRetries := 0

	for i, acctID := range candidates {
		acct, ok := s.opts.Accounts.Get(acctID)
		if !ok {
			continue
		}
		resp, err := s.forwardWithTransportRetry(ctx, &acct, body, path, method, style)
		if err != nil {
			// Network-level failure: treat like 5xx.
			lastErr = err
			if i < len(candidates)-1 && classRetries < retryClassMax {
				classRetries++
				continue
			}
			writeBadGateway(w, err)
			return http.StatusBadGateway, acctID, err, store.Tokens{}
		}

		// Success (or stream): pass through, no further retries.
		if resp.StatusCode < 400 {
			// Passive rate-limit harvesting: providers report remaining quota
			// on every response — when a counter is exhausted with a known
			// reset, cool the account down without waiting for the next poll
			// or a 429 (zero extra requests).
			s.harvestRateLimits(acctID, resp.Header)
			tokens := s.pipeResponse(w, resp, acct.Provider == config.ProviderCommandCode, requestIsStreaming(body), model)
			return resp.StatusCode, acctID, nil, tokens
		}

		// Pre-stream error: parse and classify.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var uerr *upstream.Error
		if acct.Provider == config.ProviderCommandCode {
			uerr = upstream.ParseCommandError(resp, errBody)
			// A 403 with the plan-gate shape ("upgrade_required" / "Your Go
			// plan doesn't include API access") is the gateway's honest
			// entitlement answer: remember it so the UI surfaces the account
			// as "no API access" and later requests can short-circuit.
			if s.opts.Command != nil && resp.StatusCode == http.StatusForbidden && upstream.IsPlanGatedError(uerr) {
				s.opts.Command.RememberNotEntitled(acct.Key)
				s.opts.Accounts.MarkNoApiAccess(acctID)
			}
		} else {
			uerr = upstream.ParseError(resp, errBody)
		}
		lastErr = uerr

		switch {
		case uerr.IsUsageLimit():
			// Mark the offending window rate-limited until retry-after (or
			// the usage API's resetsAt), then retry the next account.
			until := time.Now().Add(time.Duration(uerr.RetryAfterSecs) * time.Second)
			if uerr.RetryAfterSecs <= 0 {
				if a, ok2 := s.opts.Accounts.Get(acctID); ok2 {
					if er := a.Quota.EarliestReset(); !er.IsZero() {
						until = er
					}
				}
			}
			limitName := quotaWindowName(uerr.LimitName)
			s.opts.Accounts.MarkCooldown(acctID, until, limitName)
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type: EventAccountState, AccountID: acctID, State: "rate-limited",
					Message: fmt.Sprintf("GoUsageLimitError: cooldown until %s", until.UTC().Format(time.RFC3339)),
				})
			}
			if s.opts.Poller != nil {
				s.opts.Poller.Trigger(acctID)
			}
			if i < len(candidates)-1 {
				continue // transparent failover
			}
			// All accounts tried: pass the error through as-is.
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		case uerr.IsAuthError():
			s.opts.Accounts.MarkInvalid(acctID, uerr.Message)
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type: EventAccountState, AccountID: acctID, State: "invalid",
					Message: "AuthError: account key rejected by upstream",
				})
			}
			if i < len(candidates)-1 {
				continue
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		case acct.Provider == config.ProviderCommandCode && upstream.IsPlanGatedError(uerr):
			// The gateway says this account's plan has no API access: it can
			// never serve /alpha/generate, so fail over to the next candidate
			// (the entitlement was already remembered above). All candidates
			// plan-gated → pass the last 403 through.
			if i < len(candidates)-1 {
				continue
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		default:
			// Generic 429 / 5xx: retry next account up to 2 extra attempts.
			if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) &&
				classRetries < retryClassMax && i < len(candidates)-1 {
				classRetries++
				continue
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}
		}
	}

	// Unreachable when candidates is non-empty; defensive. Guard against a nil
	// lastErr (every candidate vanished via Accounts.Get between resolving the
	// chain and forwarding) so writeBadGateway never dereferences nil.
	if lastErr == nil {
		lastErr = fmt.Errorf("no eligible account candidates")
	}
	writeBadGateway(w, lastErr)
	return http.StatusBadGateway, "", lastErr, store.Tokens{}
}

// harvestRateLimits reads the upstream's rate-limit headers from a successful
// response and, when a quota counter is exhausted with a known reset time,
// places the account in cooldown until then. This reacts to an exhausted
// window faster than the interval poller and without spending an extra
// request. The window is attributed to the 5-hour rolling window (the
// shortest shared-plan window these headers describe); the next poll
// reconciles the exact per-window state.
func (s *Server) harvestRateLimits(acctID string, h http.Header) {
	if s.opts.Accounts == nil {
		return
	}
	info := upstream.ParseRateLimitHeaders(h)
	if !info.HasData || !info.Exhausted || info.Reset.IsZero() {
		return
	}
	if !info.Reset.After(time.Now()) {
		return
	}
	s.opts.Accounts.MarkCooldown(acctID, info.Reset, quota.WindowRolling)
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{
			Type: EventAccountState, AccountID: acctID, State: "rate-limited",
			Message: "rate-limit headers: cooldown until " + info.Reset.UTC().Format(time.RFC3339),
		})
	}
}

// forwardWithTransportRetry issues the upstream request and, on a
// connection-level failure, retries the SAME account up to twice with a short
// backoff (250 ms, then 750 ms) before reporting failure — a transient
// connect reset then costs ~1 s instead of burning an account switch
// (codex-router upstream-retry.mjs). Every error returned by doForwardMethod
// happens before any response bytes are relayed to the client, so retrying is
// structurally safe for the downstream side.
func (s *Server) forwardWithTransportRetry(ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Response, error) {
	resp, err := s.doForwardMethod(ctx, acct, body, path, method, style)
	if err == nil {
		return resp, nil
	}
	for _, backoff := range []time.Duration{250 * time.Millisecond, 750 * time.Millisecond} {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		resp, err = s.doForwardMethod(ctx, acct, body, path, method, style)
		if err == nil {
			return resp, nil
		}
	}
	return resp, err
}

// doForward rewrites auth for the target format and issues the upstream
// request. The context has no deadline (streaming); the transport enforces a
// 120s response-header timeout. Command Code accounts are converted to the
// gateway envelope and forwarded to /alpha/generate; the returned response
// body is the gateway NDJSON stream (converted back in pipeResponse).
func (s *Server) doForward(ctx context.Context, acct *accounts.Account, body []byte, path string, style upstream.AuthStyle) (*http.Response, error) {
	return s.doForwardMethod(ctx, acct, body, path, http.MethodPost, style)
}

// doForwardMethod is doForward with an explicit method (replays reuse the
// captured method).
func (s *Server) doForwardMethod(ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Response, error) {
	if acct.Provider == config.ProviderCommandCode {
		if s.opts.Command == nil {
			return nil, fmt.Errorf("commandcode provider not configured")
		}
		// Map a bare opencode model id ("deepseek-v4-flash") to the Command
		// Code gateway slug ("deepseek/deepseek-v4-flash") so the gateway
		// recognizes the model. Models already scoped to commandcode keep
		// their slug.
		ccBody, err := mapModelToCommandSlug(s.opts.Command, body)
		if err != nil {
			return nil, err
		}
		req, err := s.opts.Command.NewGenerateRequest(ctx, ccBody, acct.Key)
		if err != nil {
			return nil, err
		}
		return s.doWithVPNForAccount(req, acct)
	}
	req, err := s.opts.Client.NewInferenceRequest(ctx, method, path, bytes.NewReader(body), acct.Key, style)
	if err != nil {
		return nil, err
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	applyAuth(req, acct.Key, style)
	req.Header.Set("Content-Type", "application/json")
	return s.doWithVPNForAccount(req, acct)
}

// mapModelToCommandSlug rewrites the request body's model field to the
// Command Code gateway slug when a matching GOAT catalog entry exists.
func mapModelToCommandSlug(cmd *upstream.CommandClient, body []byte) ([]byte, error) {
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, nil // not JSON / no model — pass through
	}
	if doc.Model == "" {
		return body, nil
	}
	slug := cmd.MapModelToSlug(doc.Model)
	if slug == doc.Model {
		return body, nil
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body, nil
	}
	m["model"] = slug
	return json.Marshal(m)
}

// doWithVPNForAccount dispatches via Docker HTTP proxy (VPNProxy) when configured,
// falling back to per-account NetNS dial, then per-provider dial, then direct.
// Docker path clones the provider's transport and sets Proxy = ProxyURL.
func (s *Server) doWithVPNForAccount(req *http.Request, acct *accounts.Account) (*http.Response, error) {
	if s.opts.VPNProxy != nil {
		if u, ok := s.opts.VPNProxy(acct.ID); ok && u != nil {
			baseTr := s.clientTransportForProvider(acct.Provider)
			if baseTr != nil {
				tr := baseTr.Clone()
				tr.Proxy = http.ProxyURL(u)
				cli := &http.Client{Transport: tr}
				resp, err := cli.Do(req)
				if err == nil {
					return resp, nil
				}
				// Fallback to direct on proxy failure (never crash the request).
				s.logf("vpn proxy %s for %s failed (%v), falling back to direct", u, acct.ID, err)
			}
		}
	}
	if s.opts.VPNDialAccount != nil {
		if dialFn := s.opts.VPNDialAccount(acct.ID); dialFn != nil {
			baseTr := s.clientTransportForProvider(acct.Provider)
			if baseTr != nil {
				tr := baseTr.Clone()
				tr.DialContext = dialFn
				cli := &http.Client{Transport: tr}
				return cli.Do(req)
			}
		}
	}
	return s.doWithVPN(req, string(acct.Provider))
}

func (s *Server) clientTransportForProvider(p config.ProviderKind) *http.Transport {
	isCommand := p == config.ProviderCommandCode
	if isCommand && s.opts.Command != nil {
		return s.opts.Command.Transport()
	}
	if s.opts.Client != nil {
		return s.opts.Client.Transport()
	}
	return nil
}

func (s *Server) logf(format string, args ...any) {
	log.Printf("proxy: "+format, args...)
}

// doWithVPN dispatches via provider dial (deprecated per-provider path).
// Kept for backward compat; doWithVPNForAccount is the preferred entry.
func (s *Server) doWithVPN(req *http.Request, provider string) (*http.Response, error) {
	// Honor VPNDial provider fallback if configured (e.g. tests or legacy).
	if s.opts.VPNDial != nil {
		if dialFn := s.opts.VPNDial(provider); dialFn != nil {
			var baseTr *http.Transport
			isCommand := provider == string(config.ProviderCommandCode)
			if isCommand && s.opts.Command != nil {
				baseTr = s.opts.Command.Transport()
			} else if s.opts.Client != nil {
				baseTr = s.opts.Client.Transport()
			}
			if baseTr != nil {
				tr := baseTr.Clone()
				tr.DialContext = dialFn
				cli := &http.Client{Transport: tr}
				return cli.Do(req)
			}
		}
	}
	if provider == string(config.ProviderCommandCode) && s.opts.Command != nil {
		return s.opts.Command.Do(req)
	}
	if s.opts.Client != nil {
		return s.opts.Client.Do(req)
	}
	return nil, fmt.Errorf("no upstream client for provider %q", provider)
}



// lastIncomingHeaders returns the client headers from the current request
// stored on the context by the handler (see routeInference). Kept simple:
// routeInference stores them via context.WithValue.
func (s *Server) lastIncomingHeaders(ctx context.Context, path string) http.Header {
	if v, ok := ctx.Value(incomingHeadersKey{}).(http.Header); ok {
		return v
	}
	return http.Header{}
}

type incomingHeadersKey struct{}

// copyForwardHeaders copies client headers onto the upstream request,
// skipping hop-by-hop headers, auth headers (rewritten by applyAuth) and
// body framing headers.
func copyForwardHeaders(dst, src http.Header) {
	for k, vs := range src {
		lk := strings.ToLower(k)
		switch lk {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade",
			"authorization", "x-api-key", "content-length", "host", "accept-encoding",
			"content-encoding", "te", "trailer":
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// applyAuth rewrites the authentication headers for the target endpoint
// format: Bearer for responses/chat; x-api-key (+ anthropic-version) for
// messages (Bearer is rejected there with 401).
func applyAuth(req *http.Request, key string, style upstream.AuthStyle) {
	req.Header.Del("Authorization")
	req.Header.Del("x-api-key")
	switch style {
	case upstream.AuthXAPIKey:
		req.Header.Set("x-api-key", key)
		if req.Header.Get("anthropic-version") == "" {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
	default:
		req.Header.Set("Authorization", "Bearer "+key)
	}
}

// pipeResponse streams an upstream response to the client byte-for-byte,
// flushing after every chunk. It returns parsed token usage if available.
// Command Code responses (gateway NDJSON) are converted to OpenAI SSE on the
// fly; a caller that asked for a whole response (stream:false) gets one JSON
// body assembled from the stream instead of an SSE stream it never asked for.
func (s *Server) pipeResponse(w http.ResponseWriter, resp *http.Response, isCommand bool, streaming bool, model string) store.Tokens {
	defer resp.Body.Close()
	copyInferenceHeaders(w.Header(), resp.Header)
	if isCommand && !streaming {
		// Non-streaming caller: assemble the chat.completions body from the
		// converted chunks and write it once, with a real Content-Length
		// (codex-router relay.mjs:111-130). Headers are not yet committed,
		// so a mid-stream gateway error can still surface as a 502.
		return s.pipeCommandNonStreaming(w, resp.StatusCode, model, resp.Body)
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
			pr := &sniffReader{r: &commandToSSEReader{src: resp.Body, conv: &upstream.CommandStreamConverter{}}}
			_, _ = io.Copy(fw, pr)
			tokens = pr.tokens
			return tokens
		}
		// Sniff a small prefix so we can parse usage for JSON/SSE responses
		// while still streaming transparently.
		pr := &sniffReader{r: resp.Body}
		_, _ = io.Copy(fw, pr)
		tokens = pr.tokens
	} else {
		_, _ = io.Copy(w, resp.Body)
	}
	return tokens
}

// pipeCommandNonStreaming drains the gateway NDJSON stream, converts it to
// OpenAI chunks, assembles a single chat.completions body and writes it with
// Content-Type: application/json + a real Content-Length. A mid-stream
// gateway error aborts the assembly and surfaces as a 502 JSON error (headers
// are not yet committed here, so an HTTP error status is still possible).
func (s *Server) pipeCommandNonStreaming(w http.ResponseWriter, status int, model string, r io.Reader) store.Tokens {
	// Read the whole gateway stream, converting chunk-by-chunk.
	conv := &upstream.CommandStreamConverter{}
	var content string
	var finishReason string
	var usage store.Tokens
	var toolCalls []map[string]any
	var errMsg string

	sc := &lineScanner{r: r}
	sc.scan(func(line string) bool {
		for _, ev := range conv.FeedLine(line) {
			if e, ok := ev["error"].(map[string]any); ok {
				errMsg = strAny(e["message"])
				return true // stop conversion on error
			}
			choices, _ := ev["choices"].([]any)
			if len(choices) == 0 {
				continue
			}
			c0, _ := choices[0].(map[string]any)
			delta, _ := c0["delta"].(map[string]any)
			if t, ok := delta["content"].(string); ok {
				content += t
			}
			if t, ok := delta["reasoning_content"].(string); ok {
				content += t
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, tc := range tcs {
					tm, _ := tc.(map[string]any)
					args, _ := tm["function"].(map[string]any)
					toolCalls = append(toolCalls, map[string]any{
						"id":   strAny(tm["id"]),
						"type": "function",
						"function": map[string]any{
							"name":      strAny(args["name"]),
							"arguments": strAny(args["arguments"]),
						},
					})
				}
			}
			if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
				finishReason = fr
			}
			if u, ok := ev["usage"].(map[string]any); ok {
				usage = store.Tokens{
					Input:  intAny(u["prompt_tokens"]),
					Output: intAny(u["completion_tokens"]),
					Total:  intAny(u["total_tokens"]),
				}
				if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
					usage.Cached = intAny(d["cached_tokens"])
				}
			}
		}
		return false
	})
	// Any unconverted remainder is a finish chunk.
	for _, ev := range conv.Finish() {
		choices, _ := ev["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		c0, _ := choices[0].(map[string]any)
		if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
			finishReason = fr
		}
		if u, ok := ev["usage"].(map[string]any); ok {
			usage = store.Tokens{
				Input:  intAny(u["prompt_tokens"]),
				Output: intAny(u["completion_tokens"]),
				Total:  intAny(u["total_tokens"]),
			}
		}
	}
	if errMsg != "" {
		body := map[string]any{"error": map[string]any{"type": "commandcode_generate_error", "message": errMsg}}
		b, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(b)
		return store.Tokens{}
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	message := map[string]any{"role": "assistant", "content": content}
	if content == "" && len(toolCalls) == 0 {
		message["content"] = nil
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	body := map[string]any{
		"id":      "chatcmpl-commandcode",
		"object":  "chat.completion",
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finishReason}},
	}
	if usage.Total > 0 || usage.Input > 0 || usage.Output > 0 {
		body["usage"] = map[string]any{
			"prompt_tokens":     usage.Input,
			"completion_tokens": usage.Output,
			"total_tokens":      usage.Total,
		}
		if usage.Cached > 0 {
			body["usage"].(map[string]any)["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.Cached}
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "failed to assemble response", http.StatusInternalServerError)
		return store.Tokens{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
	return usage
}

// commandToSSEReader adapts the gateway NDJSON stream into an io.Reader of
// OpenAI SSE frames (data: {...}\n\n ... data: [DONE]). It is an incremental
// pull-reader: each Read consumes only as many upstream bytes as needed to
// produce the next SSE frame, so the first token reaches the client before
// the upstream stream has finished (codex-router's readGenerateEvents
// behavior). A partial line at a chunk boundary is carried in the partial
// buffer across reads. When the upstream reports EOF the remaining buffer is
// drained, the converter is finished and the stream terminates with
// data: [DONE].
type commandToSSEReader struct {
	src io.Reader
	// partial holds bytes that do not yet form a complete NDJSON line.
	partial []byte
	conv    *upstream.CommandStreamConverter
	// frames is the queue of pre-rendered SSE frames pending delivery.
	frames []string
	// errMsg is a mid-stream gateway error (emitted as an error frame before
	// the stream ends, codex-router relay.mjs:138-151).
	errMsg string
	// errorFrameQueued reports whether the error frame came from a gateway
	// error line (as opposed to being synthesized at EOF in drain).
	errorFrameQueued bool
	// contentSeen is true once any converted chunk carried content,
	// reasoning, or a tool call — the stream produced a real completion
	// (the empty-completion guard synthesizes an error frame when a 200
	// stream finishes with none).
	contentSeen bool
	// done is set once upstream EOF has been seen and the terminal frames
	// have been queued; finished marks that Read returned io.EOF.
	done     bool
	finished bool
}

func (r *commandToSSEReader) Read(p []byte) (int, error) {
	if r.conv == nil {
		r.conv = &upstream.CommandStreamConverter{}
	}
	if len(r.frames) > 0 {
		return r.frameNext(p)
	}
	if r.finished {
		return 0, io.EOF
	}
	for {
		if r.done {
			r.finished = true
			if len(r.frames) == 0 {
				return 0, io.EOF
			}
			return r.frameNext(p)
		}
		// Pull the next upstream chunk (4KB) — blocking read.
		chunk := make([]byte, 4096)
		n, err := r.src.Read(chunk)
		if n > 0 {
			r.ingest(chunk[:n])
		}
		if err == io.EOF {
			r.drain()
			continue // loop back: pending now has the terminal frames
		}
		if err != nil {
			// Upstream transport error mid-stream: surface an error frame,
			// then terminate cleanly (codex-router relay.mjs:138-151).
			if r.errMsg == "" {
				r.errMsg = err.Error()
			}
			r.drain()
			continue
		}
		if len(r.frames) > 0 {
			return r.frameNext(p)
		}
	}
}

// ingest feeds one upstream chunk into the partial-line buffer and the
// converter, queueing any produced frames.
func (r *commandToSSEReader) ingest(chunk []byte) {
	r.partial = append(r.partial, chunk...)
	for {
		idx := bytes.IndexByte(r.partial, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(string(r.partial[:idx]))
		r.partial = r.partial[idx+1:]
		if line == "" {
			continue
		}
		for _, ev := range r.conv.FeedLine(line) {
			r.queue(ev)
		}
		if r.errMsg != "" {
			// A gateway error line was seen: stop consuming further lines.
			r.partial = nil
			return
		}
	}
}

// drain handles upstream EOF: convert any trailing partial line, finish the
// converter (terminal chunk + usage) and append data: [DONE].
func (r *commandToSSEReader) drain() {
	if r.done {
		return
	}
	r.done = true
	if len(r.partial) > 0 {
		line := strings.TrimSpace(string(r.partial))
		r.partial = nil
		if line != "" {
			for _, ev := range r.conv.FeedLine(line) {
				r.queue(ev)
			}
		}
	}
	if r.errMsg == "" && !r.contentSeen {
		// Empty-completion guard: a 200 stream that produced no content would
		// otherwise surface as a confusing empty success (some gateways do
		// this). Synthesize an error frame instead (codex-router's
		// empty-completion-guard) so the client reports a clean failure.
		r.queue(map[string]any{
			"error": map[string]any{"type": "api_error", "message": "upstream returned an empty completion"},
		})
		return
	}
	if r.errMsg == "" {
		for _, ev := range r.conv.Finish() {
			r.queue(ev)
		}
		r.frames = append(r.frames, "data: [DONE]\n\n")
		return
	}
	if !r.errorFrameQueued {
		// Mid-stream gateway error: emit an error frame instead of the
		// normal finish chunk + [DONE]. The AI SDK surfaces error.message to
		// the caller. (When the gateway error line itself already queued an
		// error chunk, that one is delivered and nothing more is appended.)
		r.queue(map[string]any{
			"error": map[string]any{"type": "api_error", "message": r.errMsg},
		})
	}
}

// queue appends a converted chunk as a pending SSE frame, tracking a
// mid-stream gateway error so the stream can terminate with an error frame.
func (r *commandToSSEReader) queue(ev map[string]any) {
	if e, ok := ev["error"].(map[string]any); ok {
		if r.errMsg == "" {
			r.errMsg = strAny(e["message"])
		}
		r.errorFrameQueued = true
	} else if !r.contentSeen {
		r.contentSeen = frameHasContent(ev)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	r.frames = append(r.frames, "data: "+string(b)+"\n\n")
}

// frameHasContent reports whether a converted chunk carries any content,
// reasoning text, or tool calls (the empty-completion guard's signal that the
// stream produced a real completion).
func frameHasContent(ev map[string]any) bool {
	choices, _ := ev["choices"].([]any)
	for _, c := range choices {
		c0, _ := c.(map[string]any)
		delta, _ := c0["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, _ := delta["content"].(string); s != "" {
			return true
		}
		if s, _ := delta["reasoning_content"].(string); s != "" {
			return true
		}
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
			return true
		}
	}
	return false
}

// frameNext copies the next pending frame into p, splitting delivery when the
// frame is larger than p.
func (r *commandToSSEReader) frameNext(p []byte) (int, error) {
	frame := r.frames[0]
	if len(frame) <= len(p) {
		r.frames = r.frames[1:]
		return copy(p, frame), nil
	}
	// Frame larger than p: deliver a prefix, keep the rest queued.
	n := copy(p, frame)
	r.frames[0] = frame[n:]
	return n, nil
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

// lineScanner splits an io.Reader into lines, calling fn per non-empty
// trimmed line. It returns true as soon as fn returns true.
type lineScanner struct {
	r   io.Reader
	buf []byte
}

func (s *lineScanner) scan(fn func(line string) bool) bool {
	if s == nil || s.r == nil {
		return false
	}
	chunk := make([]byte, 4096)
	for {
		n, err := s.r.Read(chunk)
		s.buf = append(s.buf, chunk[:n]...)
		for {
			idx := bytes.IndexByte(s.buf, '\n')
			if idx < 0 {
				break
			}
			line := strings.TrimSpace(string(s.buf[:idx]))
			s.buf = s.buf[idx+1:]
			if line == "" {
				continue
			}
			if fn(line) {
				return true
			}
		}
		if err != nil {
			return false
		}
	}
}

// sniffReader wraps an io.Reader, buffering a prefix to parse token usage
// (estimator data only — Section 5.5).
type sniffReader struct {
	r      io.Reader
	buf    []byte
	tokens store.Tokens
}

func (s *sniffReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		// Sliding TAIL window: usage (incl. cached tokens) arrives in the
		// final SSE chunk / end of the JSON body, so keep the last 64 KB, not
		// the first. (The old head window froze at 64 KB — once len(buf) hit
		// the cap the append guard `len(buf) < head` stayed false forever and
		// usage beyond 64 KB was never parsed, silently zeroing token counts
		// and per-user budget enforcement for every non-trivial response.)
		s.buf = append(s.buf, p[:n]...)
		if len(s.buf) > 64*1024 {
			s.buf = s.buf[len(s.buf)-64*1024:]
		}
		// Re-parse on every read: the usage chunk only shows up once the
		// stream progresses. Parsing once at 256 bytes misses it.
		if len(s.buf) >= 256 {
			tokens := parseUsageTokens(s.buf)
			if tokens.Input > 0 || tokens.Output > 0 || tokens.Total > 0 || tokens.Cached > 0 {
				s.tokens = tokens
			}
		}
	}
	return n, err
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
	if s.opts.Live == nil {
		return ""
	}
	return s.opts.Live().Settings.ProxyToken
}

// quotaWindowName maps an upstream limitName to a quota.WindowName.
func quotaWindowName(name string) quota.WindowName {
	switch name {
	case "rolling":
		return quota.WindowRolling
	case "weekly":
		return quota.WindowWeekly
	default:
		return quota.WindowMonthly
	}
}

// chatToResponses converts a chat.completions body for a responses-only model
// (e.g. muse-spark-1.2-contributor) into the responses wire shape. It returns
// false when the body is not a chat shape or conversion fails — the caller
// then forwards unchanged and lets upstream error honestly.
func chatToResponses(body []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	msgsRaw, ok := doc["messages"]
	if !ok {
		return nil, false
	}
	msgs, ok := msgsRaw.([]any)
	if !ok {
		return nil, false
	}
	input := make([]any, 0, len(msgs))
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		// tool role → function_call_output
		if role == "tool" {
			toolCallID, _ := mm["tool_call_id"].(string)
			if toolCallID == "" {
				toolCallID, _ = mm["toolCallId"].(string)
			}
			content := mm["content"]
			text := ""
			switch v := content.(type) {
			case string:
				text = v
			case []any:
				var sb strings.Builder
				for _, p := range v {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							sb.WriteString(t)
						}
					}
				}
				text = sb.String()
			}
			input = append(input, map[string]any{
				"type":   "function_call_output",
				"call_id": toolCallID,
				"output": text,
			})
			continue
		}
		// assistant with tool_calls → function_call items
		if tcs, ok := mm["tool_calls"].([]any); ok && len(tcs) > 0 {
			for _, tc := range tcs {
				tm, ok := tc.(map[string]any)
				if !ok {
					continue
				}
				id, _ := tm["id"].(string)
				fn, _ := tm["function"].(map[string]any)
				name := ""
				args := "{}"
				if fn != nil {
					name, _ = fn["name"].(string)
					if a, ok := fn["arguments"].(string); ok && a != "" {
						args = a
					}
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   id,
					"name":      name,
					"arguments": args,
				})
			}
			// assistant content may also have text alongside tool calls
			if content, ok := mm["content"]; ok && content != nil {
				if s, ok := content.(string); ok && s != "" {
					input = append(input, map[string]any{
						"role":    "assistant",
						"content": []any{map[string]any{"type": "output_text", "text": s}},
					})
				}
			}
			continue
		}
		// regular roles: system/user/assistant
		content := mm["content"]
		var parts []any
		switch v := content.(type) {
		case string:
			if v != "" {
				t := "input_text"
				if role == "assistant" {
					t = "output_text"
				}
				parts = []any{map[string]any{"type": t, "text": v}}
			}
		case []any:
			for _, p := range v {
				if pm, ok := p.(map[string]any); ok {
					pt, _ := pm["type"].(string)
					if pt == "text" {
						t := "input_text"
						if role == "assistant" {
							t = "output_text"
						}
						parts = append(parts, map[string]any{"type": t, "text": pm["text"]})
					} else if pt == "image_url" {
						// preserve image as input_image for vision bridge later
						if iu, ok := pm["image_url"].(map[string]any); ok {
							if u, ok := iu["url"].(string); ok {
								parts = append(parts, map[string]any{"type": "input_image", "image_url": u})
							}
						}
					}
				}
			}
		default:
			continue
		}
		if len(parts) == 0 {
			continue
		}
		// system/user/assistant keep role
		input = append(input, map[string]any{
			"role":    role,
			"content": parts,
		})
	}
	// Build responses body, preserving model/tools/stream and mapping max_tokens
	out := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		switch k {
		case "messages", "max_tokens", "max_completion_tokens":
			continue
		default:
			out[k] = v
		}
	}
	out["input"] = input
	if v, ok := doc["max_tokens"]; ok {
		out["max_output_tokens"] = v
	} else if v, ok := doc["max_completion_tokens"]; ok {
		out["max_output_tokens"] = v
	}
	// Correct muse-spark output limit: opencode go subscription is 64k
	// (hovhannis: limit.output 64000), but stale goproxy chat clients send
	// 32000 (mimo limit) and hit max_output_tokens → stop at 32k.
	if strings.Contains(fmt.Sprint(doc["model"]), "muse-spark") {
		if v, ok := out["max_output_tokens"].(float64); ok && v == 32000 {
			out["max_output_tokens"] = 64000
		} else if v, ok := out["max_output_tokens"].(int); ok && v == 32000 {
			out["max_output_tokens"] = 64000
		} else if out["max_output_tokens"] == nil {
			out["max_output_tokens"] = 64000
		}
	}
	// tools: chat wraps as {type:function,function:{name,description,parameters}}
	// responses expects {type:function,name,description,parameters}
	if t, ok := doc["tools"]; ok {
		if arr, ok := t.([]any); ok {
			converted := make([]any, 0, len(arr))
			for _, tt := range arr {
				if tm, ok := tt.(map[string]any); ok {
					if fn, ok := tm["function"].(map[string]any); ok {
						// chat shape
						tool := map[string]any{
							"type":        "function",
							"name":        fn["name"],
							"description": fn["description"],
							"parameters":  fn["parameters"],
						}
						if strict, ok := tm["strict"]; ok {
							tool["strict"] = strict
						}
						converted = append(converted, tool)
					} else {
						converted = append(converted, tt)
					}
				}
			}
			out["tools"] = converted
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// responsesToChat converts a responses body for a chat-only model into the
// chat.completions wire shape. It is the inverse of chatToResponses.
func responsesToChat(body []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	inRaw, ok := doc["input"]
	if !ok {
		return nil, false
	}
	inArr, ok := inRaw.([]any)
	if !ok {
		return nil, false
	}
	messages := make([]any, 0, len(inArr))
	for _, it := range inArr {
		mm, ok := it.(map[string]any)
		if !ok {
			continue
		}
		// function_call → assistant tool_calls
		if t, _ := mm["type"].(string); t == "function_call" {
			callID, _ := mm["call_id"].(string)
			name, _ := mm["name"].(string)
			args, _ := mm["arguments"].(string)
			if args == "" {
				if a, ok := mm["arguments"].(map[string]any); ok {
					if b, err := json.Marshal(a); err == nil {
						args = string(b)
					}
				}
			}
			messages = append(messages, map[string]any{
				"role": "assistant",
				"tool_calls": []any{map[string]any{
					"id":   callID,
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				}},
			})
			continue
		}
		if t, _ := mm["type"].(string); t == "function_call_output" {
			callID, _ := mm["call_id"].(string)
			output, _ := mm["output"].(string)
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      output,
			})
			continue
		}
		// regular role+content
		if role, ok := mm["role"].(string); ok {
			content := mm["content"]
			// content may be []{type:input_text/output_text} → map to chat text
			switch v := content.(type) {
			case string:
				messages = append(messages, map[string]any{
					"role":    role,
					"content": v,
				})
			case []any:
				var textParts []string
				for _, p := range v {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							textParts = append(textParts, t)
						} else if t, ok := pm["input_text"].(string); ok {
							textParts = append(textParts, t)
						} else if t, ok := pm["output_text"].(string); ok {
							textParts = append(textParts, t)
						}
					}
				}
				messages = append(messages, map[string]any{
					"role":    role,
					"content": strings.Join(textParts, "\n"),
				})
			}
		}
	}
	out := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		switch k {
		case "input", "max_output_tokens":
			continue
		default:
			out[k] = v
		}
	}
	out["messages"] = messages
	if v, ok := doc["max_output_tokens"]; ok {
		out["max_tokens"] = v
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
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
		Time:      start.UTC(),
		Model:     ru.Model,
		AccountID: ru.AccountID,
		Provider:  ru.Engine,
		UserID:    main.UserID,
		UserName:  main.UserName,
		Status:    ru.Status,
		Tokens:    ru.Tokens,
	}
	if ru.Error != "" {
		rec.Error = ru.Error
	}
	// Estimated cost from the parsed tokens via the per-model price table
	// (estimator-only data, same as the main request path).
	prices := config.DefaultPriceTable()
	if s.opts.Live != nil {
		if live := s.opts.Live(); live != nil && len(live.Prices) > 0 {
			prices = live.Prices
		}
	}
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
		if r := s.redactor(); r != nil {
			rec.Error = r.Redact(rec.Error)
		}
	}
	if s.opts.Store != nil && s.opts.Store.Log != nil {
		if err := s.opts.Store.Log.Append(rec); err != nil {
			log.Printf("proxy: record request: %v", err)
		}
	}
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{Type: EventRequestDone, Request: &rec})
	}
}
