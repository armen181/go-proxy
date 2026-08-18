package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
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
	routeModel, model, body := extractModel(body)
	rec.Model = model

	// Attribute the request to an API user by its bearer token (when the
	// users registry is configured and the token matches an enabled user).
	if s.opts.Users != nil {
		if uid := s.opts.Users.ByToken(bearerToken(r)); uid != "" {
			rec.UserID = uid
			if u, ok := s.opts.Users.Get(uid); ok {
				rec.UserName = u.Name
			}
		}
	}

	// Attach the incoming headers to the context for upstream forwarding.
	ctx := context.WithValue(r.Context(), incomingHeadersKey{}, r.Header)

	// 2. Optional proxy token enforcement.
	if tok := s.proxyToken(); tok != "" && bearerToken(r) != tok {
		writeAuthError(w, "Invalid API key provided.")
		rec.Status = http.StatusUnauthorized
		s.finish(rec, start)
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
				recs, err = s.opts.Store.Log.Recent(0)
				if err != nil {
					log.Printf("proxy: read request log for budget check: %v", err)
				}
			}
			if s.opts.Users.MonthlySpend(recs, rec.UserID, start) >= u.MonthlyBudget {
				writeBudgetExceeded(w)
				rec.Status = http.StatusTooManyRequests
				rec.Error = "user monthly budget exceeded"
				s.finish(rec, start)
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
			s.finish(rec, start)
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
			s.finish(rec, start)
			return
		}
	}

	// 3d. Response cache (M1): when enabled, a non-streaming request with an
	// identical normalized identity is served from memory — no upstream call,
	// no token usage, no re-billing. Cache hits are recorded with Status=200
	// and CacheHit=true; tokens stay zero (unknown). The cache stays nil for
	// streaming requests (never cached, per the safety rule).
	var cache *ResponseCache
	if s.cacheEnabled() && !requestIsStreaming(body) {
		cache = s.responseCache()
		key := cacheKey(r.Method, path, routeModel, body)
		if hit, ok := cache.Get(key); ok {
			w.Header().Set("Content-Type", hit.ct)
			w.Header().Set("X-GoProxy-Cache", "hit")
			w.WriteHeader(hit.status)
			_, _ = w.Write(hit.body)
			rec.Status = http.StatusOK
			rec.CacheHit = true
			rec.Error = ""
			s.finish(rec, start)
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
			s.finish(rec, start)
		} else {
			http.Error(w, "no eligible account", http.StatusServiceUnavailable)
			rec.Status = http.StatusServiceUnavailable
			s.finish(rec, start)
		}
		return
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
	var cw *cacheCaptureWriter
	if cache != nil {
		cw = &cacheCaptureWriter{ResponseWriter: w}
		w = cw
	}
	status, accountID, finalErr, tokens := s.forwardWithRetry(ctx, w, body, path, style, cands, model)
	rec.AccountID = accountID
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
		cache.Put(cacheKey(r.Method, path, routeModel, body), cw.status, cw.ct, cw.body)
	}
	s.finish(rec, start)
}

// forwardWithRetry runs the retry state machine across the candidate chain and
// returns the final response status, the account used, the last error (if any)
// and any parsed token usage.
func (s *Server) forwardWithRetry(ctx context.Context, w http.ResponseWriter, body []byte, path string, style upstream.AuthStyle, candidates []string, model string) (int, string, error, store.Tokens) {
	var lastErr error
	classRetries := 0

	for i, acctID := range candidates {
		acct, ok := s.opts.Accounts.Get(acctID)
		if !ok {
			continue
		}
		resp, err := s.doForward(ctx, &acct, body, path, style)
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
			tokens := s.pipeResponse(w, resp, acct.Provider == config.ProviderCommandCode)
			return resp.StatusCode, acctID, nil, tokens
		}

		// Pre-stream error: parse and classify.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		var uerr *upstream.Error
		if acct.Provider == config.ProviderCommandCode {
			uerr = upstream.ParseCommandError(resp, errBody)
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

	// Unreachable when candidates is non-empty; defensive.
	writeBadGateway(w, lastErr)
	return http.StatusBadGateway, "", lastErr, store.Tokens{}
}

// doForward rewrites auth for the target format and issues the upstream
// request. The context has no deadline (streaming); the transport enforces a
// 120s response-header timeout. Command Code accounts are converted to the
// gateway envelope and forwarded to /alpha/generate; the returned response
// body is the gateway NDJSON stream (converted back in pipeResponse).
func (s *Server) doForward(ctx context.Context, acct *accounts.Account, body []byte, path string, style upstream.AuthStyle) (*http.Response, error) {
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
		return s.opts.Command.Do(req)
	}
	req, err := s.opts.Client.NewInferenceRequest(ctx, http.MethodPost, path, bytes.NewReader(body), acct.Key, style)
	if err != nil {
		return nil, err
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	applyAuth(req, acct.Key, style)
	req.Header.Set("Content-Type", "application/json")
	return s.opts.Client.Do(req)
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
// fly.
func (s *Server) pipeResponse(w http.ResponseWriter, resp *http.Response, isCommand bool) store.Tokens {
	defer resp.Body.Close()
	copyInferenceHeaders(w.Header(), resp.Header)
	if isCommand {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.WriteHeader(resp.StatusCode)

	var tokens store.Tokens
	if flusher, ok := w.(http.Flusher); ok {
		fw := &flushWriter{w: w, f: flusher}
		if isCommand {
			// Convert gateway NDJSON → OpenAI SSE and sniff usage from the
			// converted stream (usage arrives in the finish event).
			pr := &sniffReader{r: &commandToSSEReader{src: resp.Body}}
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

// commandToSSEReader adapts the gateway NDJSON stream into an io.Reader of
// OpenAI SSE frames (data: {...}\n\n ... data: [DONE]). The conversion runs
// exactly once (on the first Read); subsequent reads drain the buffer.
type commandToSSEReader struct {
	src  io.Reader
	buf  []byte // converted SSE bytes pending delivery
	done bool
}

func (r *commandToSSEReader) Read(p []byte) (int, error) {
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		return n, nil
	}
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	var sb strings.Builder
	conv := &upstream.CommandStreamConverter{}
	sc := &lineScanner{r: r.src}
	sc.scan(func(line string) bool {
		for _, ev := range conv.FeedLine(line) {
			sb.WriteString(sseFrame(ev))
		}
		return false
	})
	for _, ev := range conv.Finish() {
		sb.WriteString(sseFrame(ev))
	}
	sb.WriteString("data: [DONE]\n\n")
	out := sb.String()
	if out == "" {
		return 0, io.EOF
	}
	n := copy(p, out)
	r.buf = []byte(out[n:])
	return n, nil
}

// sseFrame renders one chunk as a data: frame.
func sseFrame(chunk map[string]any) string {
	b, err := json.Marshal(chunk)
	if err != nil {
		return ""
	}
	return "data: " + string(b) + "\n\n"
}

// lineScanner splits an io.Reader into lines.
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
		head := len(s.buf) + n
		if head > 64*1024 {
			head = 64 * 1024
		}
		if len(s.buf) < head {
			s.buf = append(s.buf, p[:n]...)
			if len(s.buf) > head {
				s.buf = s.buf[len(s.buf)-head:]
			}
		}
		// Re-parse on every read: the usage (incl. cached tokens) arrives in
		// the final SSE chunk, which only shows up once the stream progresses.
		// Parsing once at 256 bytes misses it for any non-trivial response.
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
func estimateInputTokens(body []byte) int {
	var doc struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 1000
	}
	if len(doc.Messages) == 0 {
		return 1000
	}
	var chars int
	for _, m := range doc.Messages {
		chars += len(m.Content)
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

// finish records the outcome to the store and SSE bus.
func (s *Server) finish(rec store.RequestRecord, start time.Time) {
	rec.LatencyMS = time.Since(start).Milliseconds()
	if s.opts.Store != nil && s.opts.Store.Log != nil {
		if err := s.opts.Store.Log.Append(rec); err != nil {
			log.Printf("proxy: record request: %v", err)
		}
	}
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{Type: EventRequestDone, Request: &rec})
	}
}
