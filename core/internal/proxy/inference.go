package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// routeInference implements the Section 5.2 request lifecycle:
//
//	parse body (≤32MB) → extract model → router.Pick → rewrite auth for the
//	target format → forward (no context timeout for streaming; 120s response
//	header timeout) → on pre-stream error: fail over to the next account;
//	after the first byte → pure byte-pipe with flush-per-chunk, no retries →
//	record outcome → store + SSE event.
func (s *Server) routeInference(w http.ResponseWriter, r *http.Request, path string, style upstream.AuthStyle) {
	s.routeInferencePinned(w, r, path, style, "")
}

// routeInferencePinned is routeInference with an optional provider pin: the
// body's model id is prefixed so the router resolves THAT provider's accounts.
// It backs the provider-scoped base URLs (/opencode-go/v1, /commandcode/v1).
func (s *Server) routeInferencePinned(w http.ResponseWriter, r *http.Request, path string, style upstream.AuthStyle, pin config.ProviderKind) {
	start := time.Now()
	var rec store.RequestRecord
	rec.Time = start.UTC()

	// 0. Authenticate before the body is read or parsed: a rejected caller
	// costs no CPU or memory.
	auth, ok := s.authorize(r)
	if !ok {
		writeAuthError(w, "Invalid API key provided.")
		rec.Status = http.StatusUnauthorized
		rec.Error = "auth: missing or unknown API key"
		// Keep the rejection in its opencode session (not "Other traffic").
		if id := strings.TrimSpace(r.Header.Get("x-opencode-session-id")); id != "" && len(id) <= 128 {
			rec.SessionID = id
		} else if id := strings.TrimSpace(r.Header.Get("X-Session-Id")); id != "" && len(id) <= 128 {
			rec.SessionID = id
		}
		rec.ParentSessionID = strings.TrimSpace(r.Header.Get("x-opencode-parent-session-id"))
		s.finish(rec, start)
		return
	}
	rec.UserID, rec.UserName = auth.UserID, auth.UserName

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
	if pin != "" {
		body = pinModel(body, pin)
	}
	s.serveInference(w, r, path, r.Method, style, body, &rec)
}

// serveInference runs the full request lifecycle over an explicit body +
// method + path, filling in rec (the caller seeds Time and, for replays,
// ReplayID). It is the shared path for live requests (routeInference),
// admin-initiated replays (M2) and traffic mirroring (M2).
func (s *Server) serveInference(w http.ResponseWriter, r *http.Request, path, method string, style upstream.AuthStyle, body []byte, rec *store.RequestRecord) {
	// One settings snapshot per request: every live-setting read below uses
	// it, so a mid-request settings change cannot split the request's view.
	snap := s.liveCfg()
	start := rec.Time
	if start.IsZero() {
		start = time.Now()
		rec.Time = start.UTC()
	}
	routeModel, model, body := extractModel(body)
	rec.Model = model
	// Cache guard: identify the session and fingerprint the history as the
	// client sent it (before any proxy rewrite).
	// opencode session (Sessions page, peak-hour pause, title capture).
	var sc *sessionCtx
	if rec.ReplayID == "" {
		sc = s.newSessionCtx(r, body)
	}
	// Session attribution and the stream flag are set before any early return
	// below, so rejected requests (context overflow, proxy token, cache guard)
	// still land in their opencode session instead of "Other traffic".
	if sc != nil {
		rec.SessionID, rec.ParentSessionID = sc.id, sc.parent
	}
	rec.Stream = requestIsStreaming(body)
	var guard *cacheGuardTurn
	// Title requests carry the session id but different messages; they
	// would reset the cache guard's turn-to-turn comparison.
	if s.opts.CacheWatch != nil && rec.ReplayID == "" && cacheGuardOn(snap) && (sc == nil || !sc.title) {
		guard = newCacheGuardTurn(r, body)
	}

	// Protocol decision (facts registry): the model's facts for the provider
	// the request is pinned to (else OpenCode, the bare-id home) say which
	// protocol the upstream speaks. A client on another shape is translated
	// (chat <-> responses); a model served only over non-proxyable APIs is
	// refused with 400 before any work is spent on it.
	translatedToChat := false
	// translatedToResponses: a chat client was converted to the responses
	// shape; the reply must come back as chat (finishSuccess).
	translatedToResponses := false
	home := pinnedProvider(routeModel)
	if home == "" {
		home = config.ProviderOpenCode
	}
	facts := config.FactsFor(home, model)
	upProto, perr := config.ProtocolFor(home, model, path)
	if errors.Is(perr, config.ErrUnsupportedProtocol) {
		writeUnsupportedProtocol(w, model, path)
		rec.Status = http.StatusBadRequest
		rec.Error = "model is not served over " + path
		s.finish(*rec, start)
		return
	}
	// Auto-translate between chat and responses when the client speaks a
	// different shape than the upstream model serves. The reply is converted
	// back in forwardWithRetryMethod (finishSuccess).
	if path == "/v1/chat/completions" && upProto == config.ProtocolResponses {
		origLen := len(body)
		if nb, ok := chatToResponses(body); ok {
			body = nb
			path = "/v1/responses"
			style = upstream.AuthBearer
			translatedToResponses = true
			log.Printf("proxy: translated chat->responses for model %s: %d->%d bytes", model, origLen, len(nb))
		}
	}
	// The catalog output cap clamps explicit client values (it never fills an
	// absent one). It runs before the context guard so the guard budgets the
	// real cap.
	body = clampMaxOutput(body, facts.MaxOutput)
	if path == "/v1/responses" && upProto == config.ProtocolChat {
		origLen := len(body)
		if nb, ok := responsesToChat(body); ok {
			body = nb
			path = "/v1/chat/completions"
			style = upstream.AuthBearer
			translatedToChat = true
			log.Printf("proxy: translated responses->chat for model %s: %d->%d bytes", model, origLen, len(nb))
		}
	}
	// Sanitize native chat histories (and double-guard translated ones): the
	// upstream (Console Go) rejects any assistant tool_calls that is not
	// immediately followed by tool messages for EACH tool_call_id with 400
	// invalid_request_error. responsesToChat already groups + sanitizes, but
	// a chat-native client can send the same broken shape directly (split
	// parallel calls, trailing orphan calls, orphan tool outputs), so repair
	// every chat body before forwarding.
	switch path {
	case "/v1/chat/completions":
		if nb, changed := sanitizeChatBody(body, model); changed {
			log.Printf("proxy: sanitized chat tool flow for model %s: %d->%d bytes", model, len(body), len(nb))
			body = nb
		}
		// Context guard: histories grow unbounded and a codex session on
		// deepseek-flash 400d upstream at 1722542 tokens (window 1048576).
		// Truncate oldest-first (system + newest + tool-turn atomicity
		// kept) so upstream never sees >max; reject only when a single
		// turn alone exceeds the window.
		if nb, trunc, over := enforceChatContextLimitFacts(body, model, facts); over != nil {
			writeContextOverflow(w, path, model, over)
			rec.Status = http.StatusBadRequest
			rec.Error = over.Error()
			s.finish(*rec, start)
			return
		} else if trunc != nil && trunc.Truncated {
			log.Printf("proxy: context guard truncated chat for model %s: est ~%d->~%d tokens (limit %d, budget ~%d, dropped %d msgs in %d turns)",
				model, trunc.EstBefore, trunc.EstAfter, trunc.Limit, trunc.Budget, trunc.DroppedMsgs, trunc.DroppedUnits)
			w.Header().Set("X-GoProxy-Context-Truncated", fmt.Sprintf("msgs-dropped=%d est-before=%d est-after=%d limit=%d", trunc.DroppedMsgs, trunc.EstBefore, trunc.EstAfter, trunc.Limit))
			body = nb
		}
	case "/v1/responses":
		// Same guard for responses-native models (muse-spark, grok,
		// gpt-5.6-luna): their input lists grow the same unbounded way.
		if nb, trunc, over := enforceResponsesContextLimitFacts(body, model, facts); over != nil {
			writeContextOverflow(w, path, model, over)
			rec.Status = http.StatusBadRequest
			rec.Error = over.Error()
			s.finish(*rec, start)
			return
		} else if trunc != nil && trunc.Truncated {
			log.Printf("proxy: context guard truncated responses input for model %s: est ~%d->~%d tokens (limit %d, budget ~%d, dropped %d items in %d turns)",
				model, trunc.EstBefore, trunc.EstAfter, trunc.Limit, trunc.Budget, trunc.DroppedMsgs, trunc.DroppedUnits)
			w.Header().Set("X-GoProxy-Context-Truncated", fmt.Sprintf("items-dropped=%d est-before=%d est-after=%d limit=%d", trunc.DroppedMsgs, trunc.EstBefore, trunc.EstAfter, trunc.Limit))
			body = nb
		}
	}
	// Attach the incoming headers to the context for upstream forwarding.
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
		ctx = context.WithValue(ctx, incomingHeadersKey{}, r.Header)
	}

	// 2b. Cache guard: a session whose prompt cache kept missing is stopped
	// before it burns more quota (until the user starts a new session or
	// unblocks it in the dashboard).
	if guard != nil {
		if info, blocked := s.opts.CacheWatch.Blocked(guard.session); blocked {
			writeCacheGuardBlocked(w, guard.session, info)
			rec.Status = http.StatusBadRequest
			rec.Error = "cache guard: session blocked (prompt cache keeps missing)"
			s.finish(*rec, start)
			return
		}
	}

	// 2c. Peak-hour pause: a session marked "Pause in peak hours" waits for
	// off-peak. The request is held just under opencode's header timeout,
	// then answered 429 + Retry-After; opencode retries by itself. If the
	// window ends during the hold, the request simply goes through.
	if paused, end := s.peakPaused(sc, model, time.Now()); paused && requestIsStreaming(body) {
		// Streaming (opencode's main requests): hold the connection open
		// until the pause ends, then forward on the same response.
		chatClient := (path == "/v1/chat/completions" || translatedToResponses) && !translatedToChat
		held := time.Now()
		ok := s.holdStreamForOffPeak(ctx, w, sc, model, end, chatClient)
		rec.PausedMS = time.Since(held).Milliseconds()
		if !ok {
			rec.Status = 499
			rec.Error = "paused for peak hours: client left or hold limit reached"
			s.finish(*rec, start)
			return
		}
		w = &committedSSE{ResponseWriter: w}
	} else if paused {
		held := time.Now()
		ok := waitForOffPeak(ctx, end)
		rec.PausedMS = time.Since(held).Milliseconds()
		if !ok {
			if ctx.Err() == nil {
				writePeakPause(w, end, s.pauseLabel(sc))
			}
			s.opts.Sessions.Observe(sessions.Request{ID: sc.id, ParentID: sc.parent, Model: model,
				FirstPrompt: sc.firstPrompt, Time: time.Now(), Paused: true})
			rec.Status = http.StatusTooManyRequests
			rec.Error = "paused for peak hours"
			s.finish(*rec, start)
			return
		}
	}

	// 3. Per-user monthly budget enforcement: a user already over their
	// UTC calendar-month budget is rejected before routing. The spend comes
	// from the durable usage ledger (never the 5 MB request log), so it is
	// complete and survives restarts. A single request may still push the
	// total slightly past the cap.
	if rec.UserID != "" && s.opts.Users != nil {
		if u, ok := s.opts.Users.Get(rec.UserID); ok && u.MonthlyBudget > 0 {
			var spent float64
			if s.opts.Store != nil {
				spent = s.opts.Store.Ledger.MonthSpend(rec.UserID, start)
			}
			if spent >= u.MonthlyBudget {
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
	// The retention state may be nil (retention TTL 0): MaybeRetain is nil-safe
	// and then reports "no retention needed", so aging still applies.
	if snap != nil {
		st := snap.Settings.ToolResultAging
		if st != nil && st.Enabled {
			out, ast, changed := aging.MaybeAge(body, aging.Options{MinBytes: st.MinBytes, Frontier: st.Frontier}, s.opts.Aging.MaybeRetain)
			if changed {
				body = out
				rec.ToolResultsAged = ast.Aged
				rec.ToolResultBytesSaved = ast.BytesSaved
			}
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
	if rec.ID == "" && (captureBodies(snap) || captureResponsesEnabled(snap)) {
		rec.ID = newRequestID()
	}
	if captureBodies(snap) && !rec.Captured && rec.ID != "" {
		if s.opts.Store != nil {
			stored := append([]byte(nil), body...)
			redacted := false
			if r := s.redactor(snap); r != nil {
				if red := r.Redact(string(stored)); red != string(stored) {
					stored = []byte(red)
					redacted = true
				}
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
				RouteModel:  routeModel,
				Redacted:    redacted,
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

	// 3e. Response cache (M1), placed after every body rewrite (aging, vision
	// bridge) so the key is computed once from the body that is actually
	// forwarded: a later identical request then hits the entry this request
	// stores. When enabled, a non-streaming request with an identical
	// normalized identity is served from memory — no upstream call, no token
	// usage, no re-billing. Cache hits are recorded with Status=200 and
	// CacheHit=true; tokens stay zero (unknown). The cache stays nil for
	// streaming requests (never cached, per the safety rule). Replays (M2)
	// bypass the cache WRITE (they are real requests) but may still read.
	var cache *ResponseCache
	var cKey [32]byte
	if !requestIsStreaming(body) {
		cache = s.responseCache(snap)
	}
	if cache != nil {
		cKey = cacheKey(method, path, routeModel, body)
		if hit, ok := cache.Get(cKey); ok {
			w.Header().Set("Content-Type", hit.ct)
			w.Header().Set("X-GoProxy-Cache", "hit")
			w.WriteHeader(hit.status)
			_, _ = w.Write(hit.body)
			if captureResponsesEnabled(snap) && rec.ID != "" {
				s.captureResponse(rec.ID, hit.status, hit.ct, hit.body, false)
			}
			rec.Status = http.StatusOK
			rec.CacheHit = true
			rec.Error = ""
			s.finish(*rec, start)
			return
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
	if mirrorEnabled(snap) && rec.ReplayID == "" && !rec.Mirrored && !requestIsStreaming(body) {
		if s.startMirror(ctx, body, path, method, style, routeModel, model, rec) {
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
	if captureResponsesEnabled(snap) && rec.ID != "" {
		rtw = &respTeeWriter{ResponseWriter: w}
		w = rtw
	}
	var tcap *titleCapture
	if sc != nil && sc.title {
		tcap = &titleCapture{ResponseWriter: w}
		w = tcap
	}
	fbw := &firstByteWriter{ResponseWriter: w}
	status, accountID, finalErr, tokens := s.forwardWithRetryMethod(ctx, fbw, body, path, method, style, cands, model, translatedToChat, translatedToResponses, pinnedProvider(routeModel))
	if !fbw.first.IsZero() {
		rec.FirstTokenMS = fbw.first.Sub(start).Milliseconds()
	}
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
	if guard != nil {
		s.observeCacheGuard(guard, body, accountID, model, status, tokens)
	}
	if sc != nil {
		title := ""
		if tcap != nil && status == http.StatusOK {
			title = extractCompletionText(tcap.buf.Bytes())
		}
		s.recordSession(sc, model, accountID, tokens, title)
	}
	// Estimated cost from the parsed tokens via the per-model price table
	// (estimator-only data; Section 5.5). The live config's price table wins
	// when present, else the built-in defaults.
	prices := livePrices(snap)
	// What the provider charges against the plan (list price, DeepSeek peak
	// doubling where charged, Open-Design credit multipliers); models
	// without a price keep the conservative flat estimate.
	sched, ok := s.peakSchedule()
	if !ok {
		sched = peak.DeepSeek()
	}
	pr := pricing.Pricer{Prices: pricing.Table(prices), Peak: sched}
	if _, charged, known := pr.Cost(config.ProviderKind(rec.Provider), model, tokens, start); known {
		rec.EstimatedCost = charged
	} else {
		rec.EstimatedCost = estimateCost(model, tokens, prices)
	}
	if finalErr != nil {
		rec.Error = finalErr.Error()
	}
	// Store the response in the cache for the next identical request (M1):
	// only non-streaming 200 JSON responses are cached (the capture wrapper
	// recorded the body during the pipeResponse copy). Tool-calling responses
	// are excluded inside Put (replaying one without executing the tool is
	// wrong).
	// A response cut short by a copy error (finalErr) is never stored.
	if cache != nil && cw != nil && cw.cacheable && finalErr == nil && len(cw.body) > 0 && json.Valid(cw.body) {
		cache.Put(cKey, cw.status, cw.ct, cw.body)
	}
	if rtw != nil {
		s.captureResponse(rec.ID, rtw.status, rtw.ct, rtw.body, rtw.truncated)
	}
	s.finish(*rec, start)
}

// livePrices returns the live config's price table when it has one, else the
// built-in default. It copies only when the live table is absent.
func livePrices(snap *config.Config) config.PriceTable {
	if snap != nil && len(snap.Prices) > 0 {
		return snap.Prices
	}
	return config.DefaultPriceTable()
}

// captureBodies reports the captureBodies setting of the snapshot.
func captureBodies(snap *config.Config) bool {
	return snap != nil && snap.Settings.CaptureBodies
}

// styleForPath resolves the auth style for a replayed path.
func (s *Server) styleForPath(path string) upstream.AuthStyle {
	if path == "/v1/messages" {
		return upstream.AuthXAPIKey
	}
	return upstream.AuthBearer
}

// pinnedProvider reports the provider a scoped model id pins
// ("open-design/…", "opencode-go/…", "commandcode/…"); "" for bare ids.
func pinnedProvider(routeModel string) config.ProviderKind {
	switch {
	case strings.HasPrefix(routeModel, "commandcode/"):
		return config.ProviderCommandCode
	case strings.HasPrefix(routeModel, "opencode-go/"):
		return config.ProviderOpenCode
	case strings.HasPrefix(routeModel, "open-design/"):
		return config.ProviderOpenDesign
	}
	return ""
}
