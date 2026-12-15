package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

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
		if env, err := parseEnvelope(body); err == nil && env.seedShapeOK() {
			seed = env.Model
			if first := env.firstMessage(); first != nil {
				seed += "|" + string(first)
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
