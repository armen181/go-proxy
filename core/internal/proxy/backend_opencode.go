package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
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

// openCodeUserAgent is the User-Agent sent on OpenCode requests. The Zen edge
// WAF rejects non-allowlisted agents, so keep it in sync with the installed
// opencode.
const openCodeUserAgent = "opencode/1.18.29"

// openCodeBackend is the OpenCode Go provider (and the generic default).
type openCodeBackend struct{}

func (openCodeBackend) Kind() config.ProviderKind { return config.ProviderOpenCode }

func (openCodeBackend) Prefix() string { return "opencode-go/" }

func (openCodeBackend) Classify(resp *http.Response, errBody []byte) *upstream.Error {
	return upstream.ParseError(resp, errBody)
}

func (openCodeBackend) PlanGate(*upstream.Error) planGate { return gateNone }

func (openCodeBackend) Repair([]byte, []byte) ([]byte, string, bool) { return nil, "", false }

func (openCodeBackend) Normalize(_ string, body []byte) ([]byte, string) { return body, "" }

func (openCodeBackend) WireBody(body []byte) []byte {
	return withModel(body, func(m string) string { return WireModel(config.ProviderOpenCode, m) })
}

// StyleFor: OpenCode's Anthropic endpoint authenticates with x-api-key and
// anthropic-version, whatever route the request came in on.
func (openCodeBackend) StyleFor(path string, style upstream.AuthStyle) upstream.AuthStyle {
	if path == "/v1/messages" {
		return upstream.AuthXAPIKey
	}
	return style
}

func (openCodeBackend) Accepts(string, bool) bool { return true }

func (openCodeBackend) GatewayReply() bool { return false }

func (openCodeBackend) NewRequest(s *Server, ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Request, error) {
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
	req.Header.Set("User-Agent", openCodeUserAgent)
	applyOpenCodeIdentity(req, body)
	return req, nil
}
