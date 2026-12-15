package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/store"
)

// cacheGuardTurn carries one request's session identity and the client-side
// history fingerprints through serveInference.
type cacheGuardTurn struct {
	session string
	parent  string
	client  []uint64
}

// newCacheGuardTurn identifies the session: opencode sends
// x-opencode-session-id on every request (subagents add
// x-opencode-parent-session-id); other clients fall back to X-Session-Id /
// x-session-affinity, else a fingerprint of the conversation's opening.
func newCacheGuardTurn(r *http.Request, body []byte) *cacheGuardTurn {
	fps := cachewatch.Fingerprints(body)
	if fps == nil {
		return nil
	}
	g := &cacheGuardTurn{client: fps}
	if r != nil {
		for _, h := range []string{"x-opencode-session-id", "X-Session-Id", "x-session-affinity"} {
			if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
				g.session = v
				break
			}
		}
		g.parent = strings.TrimSpace(r.Header.Get("x-opencode-parent-session-id"))
	}
	if g.session == "" {
		n := len(fps)
		if n > 3 {
			n = 3 // tools + system + first message identify the conversation
		}
		g.session = fmt.Sprintf("conv-%x", fps[:n])
	}
	return g
}

func (s *Server) cacheGuardOn() bool {
	if s.opts.Live == nil {
		return true
	}
	cfg := s.opts.Live()
	return cfg == nil || cfg.Settings.CacheGuardOn()
}

// observeCacheGuard feeds a finished request to the watcher and announces a
// new block (dashboard via SSE, webhooks, desktop notification).
func (s *Server) observeCacheGuard(g *cacheGuardTurn, forwardedBody []byte, accountID, model string, status int, tokens store.Tokens) {
	out := s.opts.CacheWatch.Observe(cachewatch.Turn{
		SessionID: g.session, ParentID: g.parent, AccountID: accountID, Model: model,
		Client: g.client, Forwarded: cachewatch.Fingerprints(forwardedBody),
		Status: status, Input: tokens.Input, Cached: tokens.Cached,
		CacheObserved: tokens.Reported && tokens.CacheProvenance == store.CacheObserved,
		Time:          time.Now(),
	})
	if !out.JustBlocked {
		return
	}
	info, _ := s.opts.CacheWatch.Blocked(g.session)
	msg := fmt.Sprintf("Cache guard blocked session %s: the prompt cache missed on %d of the last %d long requests (~%s tokens re-sent uncached, cause: %s). Start a new session, or unblock it in the GoProxy dashboard.",
		g.session, info.Misses, info.Window, compactTokens(info.WastedTokens), info.Cause)
	s.logf("%s", msg)
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{Type: EventCacheBlocked, AccountID: accountID, State: "blocked", Message: msg})
	}
}

// writeCacheGuardBlocked answers a blocked session with a 400 (opencode does
// not retry 400s, so the agent stops and shows the message).
func writeCacheGuardBlocked(w http.ResponseWriter, session string, info cachewatch.BlockInfo) {
	msg := fmt.Sprintf("GoProxy stopped this session to save quota: the provider's prompt cache missed on %d of the last %d long requests "+
		"(~%s tokens re-sent at full price). Start a new session (or run /compact) to continue cheaply. "+
		"To continue this session anyway, unblock it in the GoProxy dashboard (session %s).",
		info.Misses, info.Window, compactTokens(info.WastedTokens), session)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"type": "invalid_request_error", "code": "cache_guard_blocked", "message": msg},
	})
}

func compactTokens(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprintf("%d", n)
}
