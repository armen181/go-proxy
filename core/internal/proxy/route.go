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
	model, body := extractModel(body)
	rec.Model = model

	// Attach the incoming headers to the context for upstream forwarding.
	ctx := context.WithValue(r.Context(), incomingHeadersKey{}, r.Header)

	// 2. Optional proxy token enforcement.
	if tok := s.proxyToken(); tok != "" && bearerToken(r) != tok {
		writeAuthError(w, "Invalid API key provided.")
		rec.Status = http.StatusUnauthorized
		s.finish(rec, start)
		return
	}

	// 3. Pick the first candidate.
	pick := s.opts.Router.Pick(model)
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

	// 4. Forward with transparent failover. The picked account must be first
	// in the retry chain (rotate candidates so it leads; the rest of the
	// chain order is preserved for failover).
	cands := s.opts.Router.Candidates(model)
	for i, c := range cands {
		if c == pick.AccountID {
			cands = append(append([]string(nil), cands[i:]...), cands[:i]...)
			break
		}
	}
	rec.BestEffort = pick.BestEffort
	status, accountID, finalErr, tokens := s.forwardWithRetry(ctx, w, body, path, style, cands, model)
	rec.AccountID = accountID
	rec.Status = status
	rec.Tokens = tokens
	if finalErr != nil {
		rec.Error = finalErr.Error()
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
			tokens := s.pipeResponse(w, resp)
			return resp.StatusCode, acctID, nil, tokens
		}

		// Pre-stream error: parse and classify.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		uerr := upstream.ParseError(resp, errBody)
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
// 120s response-header timeout.
func (s *Server) doForward(ctx context.Context, acct *accounts.Account, body []byte, path string, style upstream.AuthStyle) (*http.Response, error) {
	req, err := s.opts.Client.NewInferenceRequest(ctx, http.MethodPost, path, bytes.NewReader(body), acct.Key, style)
	if err != nil {
		return nil, err
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	applyAuth(req, acct.Key, style)
	req.Header.Set("Content-Type", "application/json")
	return s.opts.Client.Do(req)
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
func (s *Server) pipeResponse(w http.ResponseWriter, resp *http.Response) store.Tokens {
	defer resp.Body.Close()
	copyInferenceHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	var tokens store.Tokens
	if flusher, ok := w.(http.Flusher); ok {
		// Sniff a small prefix so we can parse usage for JSON/SSE responses
		// while still streaming transparently.
		pr := &sniffReader{r: resp.Body}
		_, _ = io.Copy(&flushWriter{w: w, f: flusher}, pr)
		tokens = pr.tokens
	} else {
		_, _ = io.Copy(w, resp.Body)
	}
	return tokens
}

// sniffReader wraps an io.Reader, buffering a prefix to parse token usage
// (estimator data only — Section 5.5).
type sniffReader struct {
	r      io.Reader
	buf    []byte
	tokens store.Tokens
	parsed bool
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
		if !s.parsed && len(s.buf) >= 256 {
			s.tokens = parseUsageTokens(s.buf)
			s.parsed = true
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
