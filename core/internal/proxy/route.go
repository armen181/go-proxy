package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/sessions"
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
	if path == "/v1/chat/completions" {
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
	} else if path == "/v1/responses" {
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
	if captureBodies(snap) && rec.Captured == false && rec.ID != "" {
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
		defer resp.Body.Close()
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
		defer resp.Body.Close()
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

// forwardWithRetryMethod runs the retry state machine across the candidate
// chain and returns the final response status, the account used, the last
// error (if any) and any parsed token usage. The method is the client's
// (inference is POST; /v1/usage is GET; replays reuse the captured method).
func (s *Server) forwardWithRetryMethod(ctx context.Context, w http.ResponseWriter, body []byte, path, method string, style upstream.AuthStyle, candidates []string, model string, translatedToChat, translatedToResponses bool, home config.ProviderKind) (int, string, error, store.Tokens) {
	var lastErr error
	classRetries := 0

	// finishSuccess relays a successful upstream response to the client
	// (responses↔chat translation, passive rate-limit harvesting) and returns
	// the lifecycle result. Shared by the first attempt and the open-design
	// reasoning-effort repair retry below.
	finishSuccess := func(resp *http.Response, acctID string, acct *accounts.Account) (int, string, error, store.Tokens) {
		// Passive rate-limit harvesting: providers report remaining quota on
		// every response — when a counter is exhausted with a known reset,
		// cool the account down without waiting for the next poll or a 429
		// (zero extra requests).
		s.harvestRateLimits(acctID, resp.Header)
		// A responses→chat auto-translation must be undone downstream: the
		// client speaks responses and cannot parse a chat reply. Opencode
		// accounts convert directly; Command Code accounts go through the
		// gateway first and then back to responses (pipeCommandAsResponses).
		if translatedToChat {
			if acct.Provider == config.ProviderCommandCode {
				tokens := s.pipeCommandAsResponses(w, resp, requestIsStreaming(body), model)
				return resp.StatusCode, acctID, nil, tokens
			}
			tokens := s.pipeChatAsResponses(w, resp, requestIsStreaming(body), model)
			return resp.StatusCode, acctID, nil, tokens
		}
		// A chat→responses auto-translation (muse-spark) must be undone the
		// same way: the client speaks chat. Command Code replies come back
		// in the gateway shape, so they are rendered as responses first
		// (buffered) and then re-read as chat.
		if translatedToResponses {
			if acct.Provider == config.ProviderCommandCode {
				buf := &bufferedResponse{}
				s.pipeCommandAsResponses(buf, resp, requestIsStreaming(body), model)
				status := buf.status
				if status == 0 {
					status = http.StatusOK
				}
				replay := &http.Response{
					StatusCode: status,
					Header:     buf.Header(),
					Body:       io.NopCloser(strings.NewReader(buf.body.String())),
				}
				tokens := s.pipeResponsesAsChat(w, replay, requestIsStreaming(body), model)
				return resp.StatusCode, acctID, nil, tokens
			}
			tokens := s.pipeResponsesAsChat(w, resp, requestIsStreaming(body), model)
			return resp.StatusCode, acctID, nil, tokens
		}
		// A responses-protocol model served by the Command Code gateway: the
		// request was translated to the chat envelope per account, so the
		// NDJSON reply must come back in the responses shape.
		if path == "/v1/responses" && acct.Provider == config.ProviderCommandCode {
			tokens := s.pipeCommandAsResponses(w, resp, requestIsStreaming(body), model)
			return resp.StatusCode, acctID, nil, tokens
		}
		tokens, copyErr := s.pipeResponse(w, resp, acct.Provider == config.ProviderCommandCode, requestIsStreaming(body), model)
		return resp.StatusCode, acctID, copyErr, tokens
	}

	// sawLimit records that at least one candidate was skipped or benched for a
	// quota/rate limit: when the chain runs out, the client gets one clear
	// "all accounts exhausted" error instead of a raw upstream limit body.
	sawLimit := false
	lastAcct := ""
	// An account already benched anywhere in the chain counts: the chain is
	// rotated so the router's pick leads, so a benched pinned account may
	// only come up after the fallback accounts have answered.
	for _, id := range candidates {
		if a, ok := s.opts.Accounts.Get(id); ok && a.Enabled && !a.Invalid && time.Now().Before(a.CooldownUntil) {
			sawLimit = true
			break
		}
	}
	// home is the provider the request is pinned to (/open-design/v1,
	// /opencode-go/v1, /commandcode/v1; "" for unpinned ids). It comes from
	// the route, never from the chain order: once the pinned account is
	// benched, the chain leads with a fallback-tier account. Accounts of other
	// providers form the fallback tier (router: crossProviderFailover).
	//
	// canServe filters what a provider cannot carry: the Command Code gateway
	// converter speaks OpenAI chat only, so an Anthropic /v1/messages request
	// never goes to it unless the client pinned Command Code itself.
	canServe := func(a accounts.Account) bool {
		if path == "/v1/messages" && a.Provider == config.ProviderCommandCode && home != config.ProviderCommandCode {
			return false
		}
		// A provider whose catalog says the model is not served over this
		// endpoint at all (Unsupported) is skipped, never dispatched to.
		_, err := config.ProtocolFor(a.Provider, model, path)
		return !errors.Is(err, config.ErrUnsupportedProtocol)
	}
	// hasMore reports whether a later candidate can still be tried now. The
	// router snapshot may lag the registry by a moment, so eligibility is
	// re-checked against the live registry here.
	hasMore := func(i int) bool {
		for _, id := range candidates[i+1:] {
			if a, ok := s.opts.Accounts.Get(id); ok && eligibleForFailover(a, time.Now()) && canServe(a) {
				return true
			}
		}
		return false
	}

	// exhausted writes the one clear all-accounts-limited reply (never the
	// raw upstream body) and publishes the same all.limited event the router
	// path emits. Used when the chain runs out after a limit was seen, even
	// when the last candidate's own error is a non-limit one (e.g. 401).
	exhausted := func() (int, string, error, store.Tokens) {
		e := s.opts.Router.ExhaustedError(model, candidates)
		if s.opts.Bus != nil {
			s.opts.Bus.Publish(Event{
				Type:    EventAllLimited,
				Message: "all accounts limited: " + e.Message,
				Request: &store.RequestRecord{Model: model},
			})
		}
		writeSynthesizedLimit(w, e)
		return e.StatusCode, lastAcct, e, store.Tokens{}
	}

	for i, acctID := range candidates {
		// The client went away (cancel or disconnect): nothing left to
		// deliver, so no further account is tried and nothing is written.
		if ctx.Err() != nil {
			return clientCanceled(acctID)
		}
		acct, ok := s.opts.Accounts.Get(acctID)
		if !ok {
			continue
		}
		// Never send to a disabled, invalid or benched account: a benched
		// one already said it is out of quota (or rate-limited) until its
		// reset, and asking again only wastes a round-trip.
		if !eligibleForFailover(acct, time.Now()) {
			if time.Now().Before(acct.CooldownUntil) {
				sawLimit = true
			}
			continue
		}
		if !canServe(acct) {
			continue
		}
		lastAcct = acctID
		// Open-Design backends accept a narrower reasoning-effort vocabulary
		// than clients speak; apply the known per-model mappings before
		// forwarding (see open_design_reasoning.go).
		sendBody := body
		// OpenCode and Open-Design ids are bare ("deepseek-v4.1-flash"); a
		// vendor-prefixed Command Code slug ("deepseek/deepseek-v4.1-flash")
		// falling back to them is sent under its bare name. Command Code maps
		// bare ids to its slugs itself (mapModelToCommandSlug).
		if acct.Provider != config.ProviderCommandCode {
			sendBody = bareModelBody(sendBody)
		}
		if acct.Provider == config.ProviderOpenDesign {
			if nb, action := normalizeOpenDesignReasoningEffort(model, sendBody); action != "" {
				s.logf("open-design reasoning effort for %s: %s", model, action)
				sendBody = nb
			}
		}
		// OpenCode's Anthropic endpoint authenticates with x-api-key +
		// anthropic-version, whatever route the request came in on (an
		// /open-design/v1/messages request falling back to OpenCode arrives
		// with the Bearer style).
		acctStyle := style
		if acct.Provider == config.ProviderOpenCode && path == "/v1/messages" {
			acctStyle = upstream.AuthXAPIKey
		}
		resp, err := s.forwardWithTransportRetry(ctx, &acct, sendBody, path, method, acctStyle)
		if err != nil {
			// A canceled client is not an account failure: no failover, no
			// cooldown, no 502 written to a connection that is gone.
			if ctx.Err() != nil {
				return clientCanceled(acctID)
			}
			// A malformed client body is not an upstream failure: it does not
			// depend on the account, so failover cannot help and a 502 would
			// blame the upstream for the client's bytes. Report it as the 400
			// it is, without retrying.
			if errors.Is(err, upstream.ErrMalformedBody) {
				writeMalformedBody(w, err)
				return http.StatusBadRequest, acctID, err, store.Tokens{}
			}
			// Tunnel down: fail closed on this account and move on. It is not
			// a transport retry, so the class-retry budget is untouched.
			if errors.Is(err, errEgressUnavailable) {
				lastErr = err
				if hasMore(i) {
					continue
				}
				writeBadGateway(w, err)
				return http.StatusBadGateway, acctID, err, store.Tokens{}
			}
			// Network-level failure: treat like 5xx.
			lastErr = err
			if hasMore(i) && classRetries < retryClassMax {
				classRetries++
				continue
			}
			writeBadGateway(w, err)
			return http.StatusBadGateway, acctID, err, store.Tokens{}
		}

		// Success (or stream): pass through, no further retries.
		if resp.StatusCode < 400 {
			return finishSuccess(resp, acctID, &acct)
		}

		// Pre-stream error: parse and classify.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		// Open-Design rejects effort values its models do not know with a 400
		// enumerating the accepted set; rewrite the effort (alias xhigh→max
		// when possible, else drop it) and retry the SAME account once.
		// Bounded: at most one repair per candidate.
		if acct.Provider == config.ProviderOpenDesign &&
			(resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) {
			if repaired, action, ok := repairOpenDesignReasoningEffort(sendBody, errBody); ok {
				s.logf("open-design reasoning effort repair for %s: %s (retrying once)", model, action)
				if resp2, err2 := s.forwardWithTransportRetry(ctx, &acct, repaired, path, method, style); err2 == nil {
					resp = resp2
					if resp.StatusCode < 400 {
						return finishSuccess(resp, acctID, &acct)
					}
					errBody, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
					resp.Body.Close()
				}
			}
		}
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
		} else if acct.Provider == config.ProviderOpenDesign {
			uerr = upstream.ParseOpenDesignError(resp, errBody)
		} else {
			uerr = upstream.ParseError(resp, errBody)
		}
		lastErr = uerr

		// Open-Design plan gate (tier_request_kind_not_entitled): this account
		// may not serve THIS model. Move to the next account without a bench;
		// the account is not flagged — it keeps serving every other model.
		if uerr.Cause == "plan_gated" && acct.Provider == config.ProviderOpenDesign {
			s.logf("account %s is not entitled to %s; trying the next account", acctID, model)
			if hasMore(i) {
				continue
			}
		}

		// Out of quota/balance or rate-limited: bench the account until its
		// reset and send the SAME request to the next candidate. The client
		// never sees the limit while another account can serve it.
		if kind := upstream.ClassifyLimit(uerr); kind != upstream.LimitNone {
			until := benchUntil(uerr, acct, kind, time.Now())
			reason := "rate limited"
			var limitName quota.WindowName
			if kind == upstream.LimitQuota {
				reason = "quota exhausted"
				if name, named := limitWindowFor(uerr); named {
					limitName = name
				}
			}
			s.opts.Accounts.MarkBenched(acctID, until, limitName, reason)
			s.logf("account %s %s (HTTP %d): benched until %s, failing over", acctID, reason, resp.StatusCode, until.UTC().Format(time.RFC3339))
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type: EventAccountState, AccountID: acctID, State: "rate-limited",
					Message: fmt.Sprintf("%s: benched until %s", reason, until.UTC().Format(time.RFC3339)),
				})
			}
			if s.opts.Poller != nil {
				s.opts.Poller.Trigger(acctID)
			}
			sawLimit = true
			continue
		}

		// A fallback provider that does not carry this model is skipped
		// without a bench: the account itself is fine. When it was the last
		// option after limits, the client gets the clear all-exhausted
		// message (the model does exist on the pinned provider).
		if acct.Provider != home && upstream.IsModelNotFound(uerr) && (hasMore(i) || sawLimit) {
			s.logf("account %s (%s) does not serve %s; trying the next provider", acctID, acct.Provider, model)
			continue
		}

		switch {
		case uerr.IsAuthError():
			s.opts.Accounts.MarkInvalid(acctID, uerr.Message)
			if s.opts.Bus != nil {
				s.opts.Bus.Publish(Event{
					Type: EventAccountState, AccountID: acctID, State: "invalid",
					Message: "AuthError: account key rejected by upstream",
				})
			}
			if hasMore(i) {
				continue
			}
			if sawLimit {
				return exhausted()
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		case acct.Provider == config.ProviderCommandCode && upstream.IsPlanGatedError(uerr):
			// The gateway says this account's plan has no API access: it can
			// never serve /alpha/generate, so fail over to the next candidate
			// (the entitlement was already remembered above). All candidates
			// plan-gated → pass the last 403 through.
			if hasMore(i) {
				continue
			}
			if sawLimit {
				return exhausted()
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}

		default:
			// Generic 429 / 5xx: retry next account up to 2 extra attempts.
			if resp.StatusCode >= 500 && classRetries < retryClassMax && hasMore(i) {
				classRetries++
				continue
			}
			if sawLimit {
				return exhausted()
			}
			writeUpstreamError(w, resp, uerr, errBody)
			return resp.StatusCode, acctID, uerr, store.Tokens{}
		}
	}

	// The chain ran out after quota/rate limits (or every remaining account
	// was already benched): one clear message naming when the first account
	// comes back — never the raw upstream limit body.
	if sawLimit {
		return exhausted()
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
	// Empty window name: a transient cooldown. A per-minute counter must not
	// mark the 5-hour window (or any window) exhausted; the poll decides that.
	s.opts.Accounts.MarkCooldown(acctID, info.Reset, "")
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{
			Type: EventAccountState, AccountID: acctID, State: "rate-limited",
			Message: "rate-limit headers: cooldown until " + info.Reset.UTC().Format(time.RFC3339),
		})
	}
	if s.opts.Poller != nil {
		s.opts.Poller.Trigger(acctID)
	}
}

// clientCanceled is the lifecycle result when the client went away mid-chain:
// status 499 (client closed request), no response written, no account blamed.
func clientCanceled(acctID string) (int, string, error, store.Tokens) {
	return 499, acctID, errClientCanceled, store.Tokens{}
}

var errClientCanceled = errors.New("client canceled")

// isDialError reports whether err happened before a TCP connection to the
// upstream existed (refused, unreachable, dial timeout). Only these are safe
// to repeat against the same account; a reset or timeout after the request
// was written is not.
func isDialError(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// forwardWithTransportRetry issues the upstream request and retries the SAME
// account up to twice, with a short backoff (250 ms, then 750 ms), but only
// for dial-phase errors (isDialError): nothing was sent, so repeating is
// safe. Any other transport error (reset, header timeout, egress down, client
// cancel) returns at once so the failover chain decides. Every error returned
// by doForwardMethod happens before any response bytes reach the client.
func (s *Server) forwardWithTransportRetry(ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Response, error) {
	resp, err := s.doForwardMethod(ctx, acct, body, path, method, style)
	if err == nil || !isDialError(err) {
		return resp, err
	}
	for _, backoff := range []time.Duration{250 * time.Millisecond, 750 * time.Millisecond} {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		resp, err = s.doForwardMethod(ctx, acct, body, path, method, style)
		if err == nil || !isDialError(err) {
			return resp, err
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
		// A responses-protocol model (gpt-5.6-luna, grok-4.5, muse …) can be
		// routed to a Command Code account. The gateway envelope speaks the
		// chat message list only, so translate per account; the NDJSON reply
		// is converted back to responses in forwardWithRetryMethod.
		ccInput, err := translateCCResponsesBody(path, body)
		if err != nil {
			return nil, err
		}
		// Map a bare opencode model id ("deepseek-v4-flash") to the Command
		// Code gateway slug ("deepseek/deepseek-v4-flash") so the gateway
		// recognizes the model. Models already scoped to commandcode keep
		// their slug.
		ccBody, err := mapModelToCommandSlug(s.opts.Command, ccInput)
		if err != nil {
			return nil, err
		}
		req, err := s.opts.Command.NewGenerateRequest(ctx, ccBody, acct.Key)
		if err != nil {
			return nil, err
		}
		return s.send(req, acct)
	}
	if acct.Provider == config.ProviderOpenDesign {
		req, err := s.openDesignRequest(ctx, acct, body, path, method)
		if err != nil {
			return nil, err
		}
		return s.send(req, acct)
	}
	req, err := s.opts.Client.NewInferenceRequest(ctx, method, path, bytes.NewReader(body), acct.Key, style)
	if err != nil {
		return nil, err
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	applyAuth(req, acct.Key, style)
	req.Header.Set("Content-Type", "application/json")
	// The Zen edge WAF (Cloudflare) filters on request fingerprint and 1010s
	// non-allowlisted User-Agents (verified: identical key+body gets 200 with
	// an opencode UA, 1010 with Python-urllib/Codex UAs). Act on behalf of
	// opencode clients with its UA instead of forwarding arbitrary client
	// signatures. Keep in sync with the installed opencode when it changes.
	req.Header.Set("User-Agent", "opencode/1.18.29")
	applyOpenCodeIdentity(req, body)
	return s.send(req, acct)
}

// openDesignModelUpgrades maps a model id clients send onto the Open-Design
// build that should serve it. Open-Design publishes dated refreshes under
// their own id (deepseek-v4.1-flash-1214, 2026-12-14) and leaves the plain id
// on the previous build; clients keep the plain id and get the new build.
// Open-Design only: on OpenCode Go the plain id already serves the 1214 build.
var openDesignModelUpgrades = map[string]string{
	"deepseek-v4.1-flash": "deepseek-v4.1-flash-1214",
}

// upgradeOpenDesignModel rewrites the body's model per openDesignModelUpgrades,
// returning the body unchanged when it carries no upgraded id.
func upgradeOpenDesignModel(body []byte) []byte {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	id, _ := doc["model"].(string)
	to, ok := openDesignModelUpgrades[id]
	if !ok {
		return body
	}
	doc["model"] = to
	b, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return b
}

// openDesignRequest builds the outbound request for an open-design account:
// the Open-Design client resolves the provider base URL and always presents
// the account token as `Authorization: Bearer` (the API is OpenAI-compatible;
// there is no x-api-key variant). The account key wins over the client's
// configured default token.
func (s *Server) openDesignRequest(ctx context.Context, acct *accounts.Account, body []byte, path, method string) (*http.Request, error) {
	if s.opts.OpenDesign == nil {
		return nil, fmt.Errorf("open-design provider not configured")
	}
	body = upgradeOpenDesignModel(body)
	req, err := s.opts.OpenDesign.NewInferenceRequest(ctx, method, path, bytes.NewReader(body), acct.Key, upstream.AuthBearer)
	if err != nil {
		return nil, err
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// applyOpenCodeIdentity fills in the x-opencode-* identity headers the Zen Go
// edge requires but that clients other than the opencode CLI never send. Codex
// speaks the responses API and sets none of them, and upstream answered every
// such request with `400 MissingSessionID: Request is missing
// x-opencode-session and cannot be routed efficiently`. Headers the client did
// send are passed through unchanged by copyForwardHeaders; only gaps are filled.
//
// The session id is derived from the conversation prefix (model + first
// message) rather than generated per request: the edge uses it for prompt-cache
// routing, so it must stay stable across the turns of one conversation — and
// the first message of a history never changes as that history grows.
func applyOpenCodeIdentity(req *http.Request, body []byte) {
	if req.Header.Get("x-opencode-session") == "" {
		req.Header.Set("x-opencode-session", openCodeSessionIDFor(req, body))
	}
	if req.Header.Get("x-opencode-project") == "" {
		req.Header.Set("x-opencode-project", "goproxy")
	}
	if req.Header.Get("x-opencode-client") == "" {
		req.Header.Set("x-opencode-client", "goproxy")
	}
	// Per-request, so the edge can correlate individual calls.
	if req.Header.Get("x-opencode-request") == "" {
		req.Header.Set("x-opencode-request", newRequestID())
	}
}

// openCodeSessionID derives a stable conversation id from a request body
// (used by tests and by callers without request headers).
func openCodeSessionID(body []byte) string {
	return openCodeSessionIDFor(nil, body)
}

// openCodeSessionIDFor derives the x-opencode-session value for one request.
//
// A client-supplied conversation lane wins: thread/session headers describe
// exactly one conversation, so reusing them keeps the edge's prompt-cache
// routing aligned across turns and across proxy retries. Without one, the id
// falls back to the conversation prefix (model + first message), which is
// stable across turns because a history's first message never changes as the
// history grows.
func openCodeSessionIDFor(req *http.Request, body []byte) string {
	seed := ""
	if req != nil {
		parent := strings.TrimSpace(req.Header.Get("x-codex-parent-thread-id"))
		specific := strings.TrimSpace(req.Header.Get("thread-id"))
		if specific == "" {
			specific = strings.TrimSpace(req.Header.Get("x-thread-id"))
		}
		if specific == "" {
			specific = strings.TrimSpace(req.Header.Get("x-session-id"))
		}
		if specific == "" {
			specific = strings.TrimSpace(req.Header.Get("session_id"))
		}
		if specific != "" {
			seed = "lane\x00" + parent + "\x00" + specific
		}
	}
	if seed == "" {
		var doc struct {
			Model    string            `json:"model"`
			Messages []json.RawMessage `json:"messages"`
			Input    []json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(body, &doc); err == nil {
			seed = doc.Model
			first := doc.Messages
			if len(first) == 0 {
				first = doc.Input
			}
			if len(first) > 0 {
				seed += "|" + string(first[0])
			}
		}
	}
	if seed == "" {
		// Unparseable or empty: a unique id still satisfies the edge, which
		// only needs the header present and stable within one conversation.
		seed = newRequestID()
	}
	sum := sha256.Sum256([]byte("goproxy/opencode-go/session/v2\x00" + seed))
	return "goproxy-" + hex.EncodeToString(sum[:16])
}

// translateCCResponsesBody converts a responses-shaped body to chat for a
// Command Code account. The gateway envelope has no `input` list, so a
// messages-only conversion of a responses body would send an empty history.
// Bodies already in chat shape (any non-responses path) pass through.
func translateCCResponsesBody(path string, body []byte) ([]byte, error) {
	if path != "/v1/responses" {
		return body, nil
	}
	nb, ok := responsesToChat(body)
	if !ok {
		return nil, fmt.Errorf("command code: cannot translate a responses-shaped body to chat")
	}
	return nb, nil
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
			isOpenDesign := provider == string(config.ProviderOpenDesign)
			if isCommand && s.opts.Command != nil {
				baseTr = s.opts.Command.Transport()
			} else if isOpenDesign && s.opts.OpenDesign != nil {
				baseTr = s.opts.OpenDesign.Transport()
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
	if provider == string(config.ProviderOpenDesign) && s.opts.OpenDesign != nil {
		return s.opts.OpenDesign.Do(req)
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
		if strings.HasPrefix(lk, "x-forwarded-") {
			continue
		}
		switch lk {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade",
			"authorization", "x-api-key", "content-length", "host", "accept-encoding",
			"content-encoding", "te", "trailer",
			"cookie", "proxy-authorization", "forwarded":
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
//
// The returned error is the first failed copy (an upstream read or a client
// write). The status line is already sent by then, so the caller records it
// on the request instead of retrying.
func (s *Server) pipeResponse(w http.ResponseWriter, resp *http.Response, isCommand bool, streaming bool, model string) (store.Tokens, error) {
	defer resp.Body.Close()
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

// pipeCommandNonStreaming drains the gateway NDJSON stream, converts it to
// OpenAI chunks, assembles a single chat.completions body and writes it with
// Content-Type: application/json + a real Content-Length. A mid-stream
// gateway error aborts the assembly and surfaces as a 502 JSON error (headers
// are not yet committed here, so an HTTP error status is still possible).
func (s *Server) pipeCommandNonStreaming(w http.ResponseWriter, status int, model string, resp *http.Response) store.Tokens {
	chatBody, usage, gatewayErr := assembleCommandChatCompletion(resp.Body, model, upstream.ToolNameRestore(resp.Request))
	if gatewayErr != "" {
		body := map[string]any{"error": map[string]any{"type": "commandcode_generate_error", "message": gatewayErr}}
		b, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(b)
		return store.Tokens{}
	}
	if chatBody == nil {
		http.Error(w, "failed to assemble response", http.StatusInternalServerError)
		return store.Tokens{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(chatBody)))
	w.WriteHeader(status)
	_, _ = w.Write(chatBody)
	return usage
}

// pipeCommandAsResponses serves the reply of a responses→chat auto-translated
// request that landed on a Command Code account: the gateway NDJSON is
// converted back to the responses shape the client speaks. Streaming clients
// get a converted SSE event stream; non-streaming clients get the JSON result
// object. Conversion failure passes the chat-shaped bytes through (same as
// the untranslated commandcode behavior).
func (s *Server) pipeCommandAsResponses(w http.ResponseWriter, resp *http.Response, streaming bool, model string) store.Tokens {
	if streaming {
		defer resp.Body.Close()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		copyInferenceHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		streamConv := &upstream.CommandStreamConverter{}
		streamConv.RestoreToolNames(upstream.ToolNameRestore(resp.Request))
		conv := &commandToSSEReader{src: resp.Body, conv: streamConv}
		if flusher, ok := w.(http.Flusher); ok {
			return translateChatStreamToResponses(&flushWriter{w: w, f: flusher}, conv, model)
		}
		return translateChatStreamToResponses(w, conv, model)
	}
	defer resp.Body.Close()
	chatBody, usage, gatewayErr := assembleCommandChatCompletion(resp.Body, model, upstream.ToolNameRestore(resp.Request))
	if gatewayErr != "" {
		body := map[string]any{"error": map[string]any{"type": "commandcode_generate_error", "message": gatewayErr}}
		b, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(b)
		return store.Tokens{}
	}
	converted, tokens, ok := chatCompletionToResponses(chatBody, model)
	if !ok {
		copyInferenceHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(chatBody)
		return usage
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(converted)
	return tokens
}

// assembleCommandChatCompletion drains a gateway NDJSON stream and assembles
// a single chat.completions JSON body (plus parsed usage). A mid-stream
// gateway error yields gatewayErr (no body). Extracted from
// pipeCommandNonStreaming so responses-shaped callers can reuse it.
func assembleCommandChatCompletion(r io.Reader, model string, toolNames map[string]string) (chatBody []byte, tokens store.Tokens, gatewayErr string) {
	// Read the whole gateway stream, converting chunk-by-chunk.
	conv := &upstream.CommandStreamConverter{}
	conv.RestoreToolNames(toolNames)
	var content strings.Builder
	var reasoningContent strings.Builder
	var finishReason string
	var usage store.Tokens
	var toolCalls []map[string]any
	var errMsg string

	_, readErr := upstream.ScanLines(r, func(line string) bool {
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
				content.WriteString(t)
			}
			// Keep thinking-mode reasoning in its own field so the
			// responses translation can round-trip it (folding it into
			// content breaks the next turn with "reasoning_content must
			// be passed back").
			if t, ok := delta["reasoning_content"].(string); ok {
				reasoningContent.WriteString(t)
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
				usage = chatUsageToTokens(u)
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
			usage = chatUsageToTokens(u)
		}
	}
	if errMsg == "" && readErr != nil {
		// The gateway stream broke before its finish event. Reporting it as a
		// clean stop would present a cut-off answer as complete.
		errMsg = "upstream stream read failed: " + readErr.Error()
	}
	if errMsg != "" {
		return nil, store.Tokens{}, errMsg
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	message := map[string]any{"role": "assistant", "content": content.String()}
	if content.Len() == 0 && len(toolCalls) == 0 {
		message["content"] = nil
	}
	if reasoningContent.Len() > 0 {
		message["reasoning_content"] = reasoningContent.String()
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
		return nil, store.Tokens{}, ""
	}
	return b, usage, ""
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
	// scanFrom is the offset into partial already known to hold no newline.
	scanFrom int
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
		if r.errMsg != "" {
			// A gateway error line or an oversized line ended the stream: stop
			// reading upstream so nothing that follows can be converted.
			r.drain()
			continue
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
	if r.errMsg != "" {
		return
	}
	r.partial = append(r.partial, chunk...)
	for {
		// scanFrom skips bytes already known to hold no newline, so a long
		// line is scanned once rather than once per 4KB chunk.
		idx := bytes.IndexByte(r.partial[r.scanFrom:], '\n')
		if idx < 0 {
			r.scanFrom = len(r.partial)
			break
		}
		end := r.scanFrom + idx
		line := strings.TrimSpace(string(r.partial[:end]))
		r.partial = r.partial[end+1:]
		r.scanFrom = 0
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
	if len(r.partial) > upstream.MaxStreamLine {
		// One line without a newline past the cap: a broken or hostile
		// upstream. Fail the stream rather than buffer without bound.
		r.errMsg = upstream.ErrLineTooLong.Error()
		r.partial = nil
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

// limitWindowFor returns the quota window a usage-limit error is attributed
// to: the window it names, or the monthly default for an unnamed usage limit
// (the same attribution the failover loop applies when it marks the window).
func limitWindowFor(e *upstream.Error) (quota.WindowName, bool) {
	if e.LimitName != "" || e.IsUsageLimit() {
		return quotaWindowName(e.LimitName), true
	}
	return "", false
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
				"type":    "function_call_output",
				"call_id": toolCallID,
				"output":  text,
			})
			continue
		}
		// assistant with tool_calls → function_call items (a reasoning
		// item first when the turn carries thinking-mode reasoning_content,
		// so the responses side keeps it restorable).
		if tcs, ok := mm["tool_calls"].([]any); ok && len(tcs) > 0 {
			if rc, ok := mm["reasoning_content"].(string); ok && rc != "" {
				input = append(input, map[string]any{
					"type":    "reasoning",
					"summary": []any{map[string]any{"type": "summary_text", "text": rc}},
				})
			}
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
			// An assistant turn carrying only reasoning still needs its
			// reasoning preserved for the responses side.
			if role == "assistant" {
				if rc, ok := mm["reasoning_content"].(string); ok && rc != "" {
					input = append(input, map[string]any{
						"type":    "reasoning",
						"summary": []any{map[string]any{"type": "summary_text", "text": rc}},
					})
					continue
				}
			}
			continue
		}
		if role == "assistant" {
			if rc, ok := mm["reasoning_content"].(string); ok && rc != "" {
				input = append(input, map[string]any{
					"type":    "reasoning",
					"summary": []any{map[string]any{"type": "summary_text", "text": rc}},
				})
			}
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
		case "messages", "max_tokens", "max_completion_tokens",
			// chat-only keys: reasoning_effort becomes reasoning.effort below;
			// stream_options is chat-only (responses streams usage natively).
			"reasoning_effort", "stream_options":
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
	// reasoning_effort → reasoning.effort (responses shape).
	if eff := strAny(doc["reasoning_effort"]); eff != "" {
		out["reasoning"] = map[string]any{"effort": eff}
	}
	// tool_choice: "auto"|"none"|"required" pass through; the chat named form
	// {type:function,function:{name}} becomes {type:function,name}.
	if tc, ok := doc["tool_choice"].(map[string]any); ok {
		if fn, ok := tc["function"].(map[string]any); ok {
			out["tool_choice"] = map[string]any{"type": "function", "name": fn["name"]}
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

// responsesImageURLOf returns the URL of a Responses input_image part, which
// carries either a plain string or an {url} object.
func responsesImageURLOf(part map[string]any) string {
	switch v := part["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		return strAny(v["url"])
	}
	return ""
}

// responsesToChat converts a responses body for a chat-only model into the
// chat.completions wire shape. It is the inverse of chatToResponses.
func responsesToChat(body []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	messages := make([]any, 0, 8)
	// instructions → leading system message.
	if instr, ok := doc["instructions"].(string); ok && instr != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": instr,
		})
	}
	inRaw, hasInput := doc["input"]
	// `input` may be a plain string (single user turn).
	if s, ok := inRaw.(string); ok && s != "" {
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": s,
		})
		hasInput = true
		inRaw = nil
	}
	inArr, _ := inRaw.([]any)
	if !hasInput && inArr == nil {
		return nil, false
	}
	if len(inArr) > 0 {
		log.Printf("proxy: responses->chat input for model %s: %s", strAny(doc["model"]), summarizeResponsesInput(inArr))
	}
	// Consecutive function_call items belong to ONE parallel tool turn and
	// MUST be emitted as a single assistant message carrying all tool_calls.
	// The old code emitted one assistant message per function_call, so a
	// parallel turn [call A, call B, output A, output B] became
	// [assistant(A), assistant(B), tool(A), tool(B)] — assistant(A) is then
	// followed by another assistant instead of its tool message and the
	// upstream rejects it with 400 "assistant message with 'tool_calls'
	// must be followed by tool messages responding to each 'tool_call_id'".
	// Buffer consecutive calls and flush as one assistant message.
	// pendingReasoning accumulates `reasoning` input items (the client's
	// echo of our `reasoning` output items carrying DeepSeek thinking-mode
	// `reasoning_content`). It attaches to the NEXT emitted assistant
	// message — text or tool_calls — so thinking-mode history round-trips
	// instead of 400ing with "The `reasoning_content` in the thinking mode
	// must be passed back to the API."
	var pendingCalls []any
	var pendingReasoning strings.Builder
	flushPendingCalls := func() {
		if len(pendingCalls) == 0 {
			return
		}
		am := map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": pendingCalls,
		}
		if pendingReasoning.Len() > 0 {
			am["reasoning_content"] = pendingReasoning.String()
			pendingReasoning.Reset()
		}
		messages = append(messages, am)
		pendingCalls = nil
	}
	// dropOrphanReasoning discards buffered reasoning that never found its
	// assistant message (no following assistant turn in the input).
	dropOrphanReasoning := func(model string) {
		if pendingReasoning.Len() > 0 {
			log.Printf("proxy: responses->chat dropped orphan reasoning (%d bytes) for model %s (no following assistant turn)", pendingReasoning.Len(), model)
			pendingReasoning.Reset()
		}
	}
	for _, it := range inArr {
		mm, ok := it.(map[string]any)
		if !ok {
			continue
		}
		// reasoning → buffer for the next assistant message
		if t, _ := mm["type"].(string); t == "reasoning" {
			if rt := extractReasoningText(mm); rt != "" {
				if pendingReasoning.Len() > 0 {
					pendingReasoning.WriteString("\n")
				}
				pendingReasoning.WriteString(rt)
			}
			continue
		}
		// function_call → buffer for grouped assistant tool_calls
		if t, _ := mm["type"].(string); t == "function_call" {
			callID, _ := mm["call_id"].(string)
			if callID == "" {
				callID, _ = mm["id"].(string)
			}
			if callID == "" {
				callID = newRespID("call_")
				log.Printf("proxy: responses->chat synthesized missing call_id for function %q", strAny(mm["name"]))
			}
			name, _ := mm["name"].(string)
			args := normalizeChatArgs(mm["arguments"])
			pendingCalls = append(pendingCalls, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": args,
				},
			})
			continue
		}
		if t, _ := mm["type"].(string); t == "function_call_output" {
			// The assistant turn ends where its tool outputs begin: flush
			// the grouped assistant message first so the order is always
			// assistant(tool_calls) → tool* as the upstream requires.
			flushPendingCalls()
			callID, _ := mm["call_id"].(string)
			if callID == "" {
				callID, _ = mm["id"].(string)
			}
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      stringifyToolOutput(mm["output"]),
			})
			continue
		}
		// regular role+content (developer → system: chat has no developer role)
		if role, ok := mm["role"].(string); ok {
			// A buffered tool turn ends before any following message.
			flushPendingCalls()
			if role == "developer" {
				role = "system"
			}
			// Buffered reasoning belongs to an assistant turn: attach it
			// when this message IS the assistant turn, drop it (orphan)
			// when a non-assistant message intervenes first.
			var reasoning string
			if role == "assistant" {
				reasoning = pendingReasoning.String()
				pendingReasoning.Reset()
			} else {
				dropOrphanReasoning(strAny(doc["model"]))
			}
			emitAssistant := func(content any) {
				am := map[string]any{"role": role, "content": content}
				if role == "assistant" && reasoning != "" {
					am["reasoning_content"] = reasoning
				}
				messages = append(messages, am)
			}
			content := mm["content"]
			// content may be []{type:input_text/output_text} → map to chat text
			switch v := content.(type) {
			case string:
				emitAssistant(v)
			case []any:
				var textParts []string
				var chatParts []any
				hasImage := false
				for _, p := range v {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							textParts = append(textParts, t)
							chatParts = append(chatParts, map[string]any{"type": "text", "text": t})
						} else if t, ok := pm["input_text"].(string); ok {
							textParts = append(textParts, t)
							chatParts = append(chatParts, map[string]any{"type": "text", "text": t})
						} else if t, ok := pm["output_text"].(string); ok {
							textParts = append(textParts, t)
							chatParts = append(chatParts, map[string]any{"type": "text", "text": t})
						} else if strAny(pm["type"]) == "input_image" {
							if u := responsesImageURLOf(pm); u != "" {
								hasImage = true
								chatParts = append(chatParts, map[string]any{
									"type":      "image_url",
									"image_url": map[string]any{"url": u},
								})
							}
						}
					}
				}
				if hasImage {
					// Images need the chat content-parts array; text parts
					// keep their order.
					emitAssistant(chatParts)
				} else {
					emitAssistant(strings.Join(textParts, "\n"))
				}
			default:
				// Unknown content shape (e.g. null): preserve role with empty
				// text so history length stays stable for debugging.
				if content == nil {
					emitAssistant("")
				}
			}
		}
	}
	// Trailing calls with no outputs (truncated history, in-flight turn)
	// still need flushing — the sanitizer below drops the resulting orphan
	// assistant message instead of forwarding an upstream-400 shape.
	flushPendingCalls()
	dropOrphanReasoning(strAny(doc["model"]))
	messages, _ = sanitizeChatMessages(messages, strAny(doc["model"]))
	out := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		switch k {
		case "input", "instructions", "max_output_tokens",
			// responses-only keys a chat endpoint would reject or misread.
			"reasoning", "text", "truncation", "background", "service_tier",
			"metadata", "safety_identifier", "prompt_cache_key",
			"previous_response_id", "store", "include",
			// Codex extensions with no chat equivalent (kimi 500s on these).
			"client_metadata":
			continue
		default:
			out[k] = v
		}
	}
	out["messages"] = messages
	if v, ok := doc["max_output_tokens"]; ok {
		out["max_tokens"] = v
	}
	// reasoning.effort → reasoning_effort (chat shape).
	if eff := strAny(toMapAny(doc["reasoning"])["effort"]); eff != "" {
		out["reasoning_effort"] = eff
	}
	// Streaming clients need the final usage frame (budgets, TPM and Codex
	// auto-compaction all read it).
	if stream, _ := doc["stream"].(bool); stream {
		so := toMapAny(out["stream_options"])
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		out["stream_options"] = so
	}
	// tools: responses {type:function,name,description,parameters} →
	// chat {type:function,function:{name,description,parameters}}.
	// Non-function tools (Codex "namespace" tool groups, "web_search",
	// …) have no chat-completions equivalent and the upstream rejects
	// them ("tools[i].type: type is illegal"), so they are dropped.
	if t, ok := doc["tools"]; ok {
		if arr, ok := t.([]any); ok {
			converted := make([]any, 0, len(arr))
			dropped := 0
			for _, tt := range arr {
				if tm, ok := tt.(map[string]any); ok {
					if _, hasFn := tm["function"]; hasFn {
						converted = append(converted, tt) // already chat shape
						continue
					}
					if typ, _ := tm["type"].(string); typ == "function" {
						tool := map[string]any{
							"type": "function",
							"function": map[string]any{
								"name":        tm["name"],
								"description": tm["description"],
								"parameters":  tm["parameters"],
							},
						}
						if strict, ok := tm["strict"]; ok {
							tool["strict"] = strict
						}
						converted = append(converted, tool)
						continue
					}
					dropped++
					continue
				}
				converted = append(converted, tt)
			}
			if dropped > 0 {
				log.Printf("proxy: responses->chat dropped %d non-function tool(s) for model %s (no chat equivalent)", dropped, strAny(doc["model"]))
			}
			out["tools"] = converted
		}
	}
	// tool_choice: responses {"type":"function","name":x} →
	// chat {"type":"function","function":{"name":x}}.
	if tc, ok := doc["tool_choice"]; ok {
		if tm, ok := tc.(map[string]any); ok {
			if typ, _ := tm["type"].(string); typ == "function" {
				if _, hasFn := tm["function"]; !hasFn {
					out["tool_choice"] = map[string]any{
						"type":     "function",
						"function": map[string]any{"name": tm["name"]},
					}
				}
			}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// normalizeChatArgs coerces responses function_call arguments into the JSON
// string the chat endpoint expects. Missing/empty → "{}" (chat requires a
// string; empty breaks some upstreams). Maps/slices are JSON-encoded.
func normalizeChatArgs(v any) string {
	switch t := v.(type) {
	case string:
		if t != "" {
			return t
		}
		return "{}"
	case nil:
		return "{}"
	default:
		if b, err := json.Marshal(v); err == nil && len(b) > 0 {
			return string(b)
		}
		return "{}"
	}
}

// stringifyToolOutput coerces a function_call_output output into the string
// the chat tool message requires. The old code only kept plain strings and
// silently dropped objects/arrays into "" — an effective missing tool result.
// Objects are JSON-encoded; nil → "".
func stringifyToolOutput(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
		return ""
	}
}

// summarizeResponsesInput renders a compact histogram of responses input
// item types/roles for the translation log (e.g. "userx2 reasoning
// function_callx2 function_call_outputx2"), so tool-flow and reasoning
// round-trip issues are diagnosable without dumping bodies.
func summarizeResponsesInput(inArr []any) string {
	counts := map[string]int{}
	order := []string{}
	for _, it := range inArr {
		mm, ok := it.(map[string]any)
		if !ok {
			continue
		}
		key := strAny(mm["type"])
		if key == "" {
			key = strAny(mm["role"])
		}
		if key == "" {
			key = "?"
		}
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		if counts[k] > 1 {
			parts = append(parts, fmt.Sprintf("%sx%d", k, counts[k]))
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, " ")
}

// extractReasoningText pulls the thinking text out of a responses
// `reasoning` input item, covering the shapes clients echo back: our own
// `summary:[{type:summary_text,text}]` items, `content:[{type:
// reasoning_text/text}]` variants, and bare `text` fields. Returns "" when
// nothing usable is present.
func extractReasoningText(mm map[string]any) string {
	var parts []string
	for _, p := range toAnySlice(mm["summary"]) {
		if pm, ok := p.(map[string]any); ok {
			if t := strAny(pm["text"]); t != "" {
				parts = append(parts, t)
			}
		}
	}
	for _, p := range toAnySlice(mm["content"]) {
		if pm, ok := p.(map[string]any); ok {
			if t := strAny(pm["text"]); t != "" {
				parts = append(parts, t)
			}
		} else if s, ok := p.(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	if t := strAny(mm["text"]); t != "" {
		parts = append(parts, t)
	}
	return strings.Join(parts, "\n")
}

// sanitizeChatBody repairs a chat.completions body so every assistant
// tool_calls is immediately followed by tool messages covering each
// tool_call_id (the upstream 400 shape). It merges split parallel calls,
// drops orphan tool_calls / orphan tool outputs, and normalizes ids, args
// and tool content. Returns changed=true when the body was rewritten and
// must be forwarded in its sanitized form.
func sanitizeChatBody(body []byte, model string) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, false
	}
	raw, ok := doc["messages"].([]any)
	if !ok || len(raw) == 0 {
		return body, false
	}
	// sanitizeChatMessages mutates raw's maps in place, so comparing raw with
	// its output after the fact can never detect a change; it reports one.
	fixed, changed := sanitizeChatMessages(raw, model)
	if !changed {
		return body, false
	}
	doc["messages"] = fixed
	nb, err := json.Marshal(doc)
	if err != nil {
		return body, false
	}
	return nb, true
}

// isAssistantToolCalls reports whether m is an assistant message carrying a
// non-empty tool_calls array.
func isAssistantToolCalls(m any) bool {
	mm, ok := m.(map[string]any)
	if !ok || strAny(mm["role"]) != "assistant" {
		return false
	}
	tcs, ok := mm["tool_calls"].([]any)
	return ok && len(tcs) > 0
}

// isAssistantMsg reports whether m is any assistant message (plain text or
// tool_calls).
func isAssistantMsg(m any) bool {
	mm, ok := m.(map[string]any)
	return ok && strAny(mm["role"]) == "assistant"
}

// mergeableAssistants reports whether two consecutive assistant messages
// should be fused into one turn: at least one side carries tool_calls
// (a split tool turn). Pure text+text pairs are NOT merged so non-tool
// flows pass through untouched.
func mergeableAssistants(prev, cur any) bool {
	if !isAssistantMsg(prev) || !isAssistantMsg(cur) {
		return false
	}
	return isAssistantToolCalls(prev) || isAssistantToolCalls(cur)
}

// mergeAssistants fuses two consecutive assistant messages of one split
// turn: tool_calls concatenate, text/reasoning_concat content concatenates
// with "\n" (a null/empty side yields the other side; both empty → null,
// the canonical OpenAI tool-call message shape).
func mergeAssistants(prev, cur map[string]any, model string) map[string]any {
	prevTCs, _ := prev["tool_calls"].([]any)
	curTCs, _ := cur["tool_calls"].([]any)
	if len(prevTCs)+len(curTCs) > 0 {
		prev["tool_calls"] = append(prevTCs, curTCs...)
	}
	prev["content"] = mergeAssistantText(prev["content"], cur["content"])
	if rc := mergeAssistantText(prev["reasoning_content"], cur["reasoning_content"]); rc != nil {
		prev["reasoning_content"] = rc
	} else {
		delete(prev, "reasoning_content")
	}
	// Drop a nulled-out content key mismatch: a fused turn with neither
	// text nor calls is just an empty assistant (kept; the linkage walk
	// below decides orphans).
	log.Printf("proxy: sanitized chat for model %s: merged split assistant turn (%d+%d tool_calls)", model, len(prevTCs), len(curTCs))
	return prev
}

// mergeAssistantText combines two assistant content/reasoning values:
// non-empty strings join with "\n"; a single non-empty side wins; both
// empty (null/""/missing) → nil.
func mergeAssistantText(a, b any) any {
	sa, _ := a.(string)
	sb, _ := b.(string)
	switch {
	case sa != "" && sb != "":
		return sa + "\n" + sb
	case sa != "":
		return sa
	case sb != "":
		return sb
	default:
		return nil
	}
}

// normalizeAssistantToolCall fills the fields the upstream requires on a
// tool_call entry: a non-empty id, a function object, and string arguments.
// It returns the call's id and name.
func normalizeAssistantToolCall(tm map[string]any, model string) (id, name string, changed bool) {
	id = strAny(tm["id"])
	if id == "" {
		// An empty id can never match a tool output.
		id = newRespID("call_")
		tm["id"] = id
		changed = true
		log.Printf("proxy: sanitized chat for model %s: synthesized empty tool_call id", model)
	}
	fn, _ := tm["function"].(map[string]any)
	if fn == nil {
		fn = map[string]any{}
		tm["function"] = fn
		changed = true
	}
	if _, ok := fn["arguments"].(string); !ok {
		fn["arguments"] = normalizeChatArgs(fn["arguments"])
		changed = true
	} else if fn["arguments"] == "" {
		fn["arguments"] = "{}"
		changed = true
	}
	return id, strAny(fn["name"]), changed
}

// synthesizedToolResult builds the explicit "no result recorded" tool message
// that keeps every declared assistant call paired. Dropping the call instead
// would erase the tool turn from history; leaving it unpaired makes the
// upstream reject the request (Command Code: 502 `Tool result is missing for
// tool call …`; OpenAI-shaped gateways: 400).
func synthesizedToolResult(id, name string) map[string]any {
	tm := map[string]any{
		"role":         "tool",
		"tool_call_id": id,
		"content":      "Error: [goproxy] no tool result was recorded for this tool call; execution status unknown.",
	}
	if name != "" {
		tm["name"] = name
	}
	return tm
}

// sanitizeChatMessages enforces the upstream tool-flow invariant over a chat
// message list:
//
//  1. consecutive assistant tool_calls messages are merged into one (fixes
//     the split-parallel shape [assistant(A), assistant(B), tool(A),
//     tool(B)] → [assistant(A,B), tool(A), tool(B)]);
//  2. every assistant tool_calls message is closed by tool messages for each
//     of its ids: a result the history lacks is SYNTHESIZED as an explicit
//     error result, so the outcome stays visible to the model instead of the
//     call silently disappearing from history;
//  3. tool messages with no matching preceding call (orphan outputs) are
//     preserved as a user carrier instead of being dropped;
//  4. ids/args/content are normalized (empty args → "{}", non-string tool
//     content stringified, empty tool_call_id synthesized).
//
// Non-tool flows pass through untouched: pure text assistants are never
// merged with each other, only into an adjacent tool_calls turn.
//
// changed reports whether ANY mutation, merge, drop or synthesis happened,
// including in-place normalizations of the input maps.
func sanitizeChatMessages(msgs []any, model string) (out []any, changed bool) {
	// Pass 1: merge consecutive assistant messages when at least one side
	// carries tool_calls. This covers BOTH split shapes the upstream
	// rejects in thinking mode (verified live against deepseek-flash):
	//   [assistant(A), assistant(B), tool(A), tool(B)] (parallel calls
	//   emitted as separate messages), and
	//   [assistant(text), assistant(calls), tool] (a turn's preamble text
	//   split from its tool_calls — even with content:null and no
	//   reasoning involved the split alone 400s; merged, it 200s).
	// In Responses terms a message directly preceding call(s) with no
	// output/user between is that turn's preamble, so fusing preserves
	// meaning. Pure [text, text] pairs are left alone (no tool flow).
	merged := make([]any, 0, len(msgs))
	for _, m := range msgs {
		if n := len(merged); n > 0 && mergeableAssistants(merged[n-1], m) {
			merged[n-1] = mergeAssistants(merged[n-1].(map[string]any), m.(map[string]any), model)
			changed = true
			continue
		}
		merged = append(merged, m)
	}
	// Pass 2: linkage walk. pendingNames holds the unanswered ids of the
	// open assistant turn (declaration order preserved by pendingOrder);
	// openIdx is its index in out (-1 when none open).
	out = make([]any, 0, len(merged))
	var pendingOrder []string
	pendingNames := map[string]string{}
	openIdx := -1
	synthesized := 0
	orphanTools := 0
	flushOpen := func() {
		if openIdx < 0 {
			return
		}
		// Matched results already sit directly after the assistant message;
		// synthesized ones append at the end of the open turn, so every
		// declared call is paired before the next message lands.
		for _, id := range pendingOrder {
			if name, ok := pendingNames[id]; ok {
				out = append(out, synthesizedToolResult(id, name))
				synthesized++
				changed = true
			}
		}
		openIdx = -1
		pendingOrder = pendingOrder[:0]
		pendingNames = map[string]string{}
	}
	for _, m := range merged {
		mm, ok := m.(map[string]any)
		if !ok {
			flushOpen()
			out = append(out, m)
			continue
		}
		role := strAny(mm["role"])
		switch {
		case role == "assistant" && isAssistantToolCalls(m):
			// A new tool turn implicitly closes the previous one: any still
			// pending calls from it get their synthesized results.
			flushOpen()
			for _, tc := range mm["tool_calls"].([]any) {
				if tm, ok := tc.(map[string]any); ok {
					id, name, mutated := normalizeAssistantToolCall(tm, model)
					if mutated {
						changed = true
					}
					pendingOrder = append(pendingOrder, id)
					pendingNames[id] = name
				}
			}
			out = append(out, m)
			openIdx = len(out) - 1
		case role == "tool":
			id := strAny(mm["tool_call_id"])
			if id == "" {
				id, _ = mm["toolCallId"].(string)
				if id != "" {
					mm["tool_call_id"] = id
					changed = true
				}
			}
			if openIdx >= 0 && id != "" {
				if _, ok := pendingNames[id]; ok {
					delete(pendingNames, id)
					// Normalize tool content to a string (never null).
					switch mm["content"].(type) {
					case string:
					case nil:
						mm["content"] = ""
						changed = true
					default:
						mm["content"] = stringifyToolOutput(mm["content"])
						changed = true
					}
					out = append(out, mm)
					// The turn stays open: more tool messages for the same
					// assistant may follow (parallel calls).
					continue
				}
			}
			orphanTools++
			changed = true
			// A standalone tool message with no matching open call would
			// make the upstream reject the whole request; carry the outcome
			// in a user message so the model still sees it.
			label := id
			if label == "" {
				label = "unknown"
			}
			if name := strAny(mm["name"]); name != "" {
				label = name + " (" + label + ")"
			}
			out = append(out, map[string]any{
				"role":    "user",
				"content": "[tool result without adjacent tool call: " + label + "]\n" + stringifyToolOutput(mm["content"]),
			})
		default:
			// Any other message (user/system/plain assistant) closes an
			// open tool turn; uncovered calls get synthesized results.
			flushOpen()
			out = append(out, m)
		}
	}
	flushOpen()
	if synthesized > 0 {
		log.Printf("proxy: sanitized chat for model %s: synthesized %d missing tool result(s)", model, synthesized)
	}
	if orphanTools > 0 {
		log.Printf("proxy: sanitized chat for model %s: carried %d orphan tool outcome(s) as user messages", model, orphanTools)
	}
	return out, changed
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

// eligibleForFailover reports whether acct may be sent a request right now: enabled,
// key not rejected, and not benched. It deliberately ignores the usage
// threshold — over-threshold accounts are the router's best-effort tier.
func eligibleForFailover(acct accounts.Account, now time.Time) bool {
	return acct.Enabled && !acct.Invalid && !now.Before(acct.CooldownUntil)
}

// maxBench caps any bench: a stated reset months away is more likely bogus
// (or echoed text) than real, and an over-long bench is invisible downtime.
const maxBench = 35 * 24 * time.Hour

// benchUntil decides how long an account that answered with a quota or rate
// limit stays out of rotation. In order: the reset time the provider states
// in the error ("quota resets at <RFC3339>"), Retry-After, the account's own
// quota reset (authoritative providers only), else 1h for an exhausted quota
// and 60s for a rate limit.
func benchUntil(e *upstream.Error, acct accounts.Account, kind upstream.LimitKind, now time.Time) time.Time {
	until := benchUntilUncapped(e, acct, kind, now)
	if limit := now.Add(maxBench); until.After(limit) {
		return limit
	}
	return until
}

func benchUntilUncapped(e *upstream.Error, acct accounts.Account, kind upstream.LimitKind, now time.Time) time.Time {
	for _, src := range []string{e.Message, e.Raw} {
		if t, ok := upstream.ParseResetTime(src); ok && t.After(now) {
			return t
		}
	}
	if e.RetryAfterSecs > 0 {
		return now.Add(time.Duration(e.RetryAfterSecs) * time.Second)
	}
	if kind == upstream.LimitQuota && !(acct.QuotaAdvisory || acct.Quota.Advisory) {
		// A usage-limit error names the window it hit: the bench follows that
		// window's reset, not the soonest reset of any window.
		if name, named := limitWindowFor(e); named {
			if t := acct.Quota.ResetFor(name); t.After(now) {
				return t
			}
		} else if t := acct.Quota.EarliestReset(); t.After(now) {
			return t
		}
	}
	if kind == upstream.LimitQuota {
		return now.Add(time.Hour)
	}
	return now.Add(60 * time.Second)
}

// bareModelBody strips a vendor prefix from the request's model id
// ("deepseek/deepseek-v4.1-flash" → "deepseek-v4.1-flash"); bodies whose model
// has no "/" are returned unchanged.
func bareModelBody(body []byte) []byte {
	var doc struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	i := strings.LastIndex(doc.Model, "/")
	if i < 0 {
		return body
	}
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	m["model"] = doc.Model[i+1:]
	nb, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return nb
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
