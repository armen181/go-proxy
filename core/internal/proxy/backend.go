package proxy

import (
	"context"
	"net/http"
	"strings"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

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

// withModel returns the request body with the model id that name gives for it.
// Only the model value is re-encoded; every other byte is kept.
func withModel(body []byte, name func(model string) string) []byte {
	env, err := parseEnvelope(body)
	if err != nil || env.Model == "" {
		return body
	}
	id := name(env.Model)
	if id == env.Model || env.Set("model", id) != nil {
		return body
	}
	return env.Bytes()
}

// WireModel is the id a provider's API takes for the model a client named,
// maybe in another provider's way: the one in the provider's own list, else the
// bare name.
func WireModel(p config.ProviderKind, model string) string {
	id, has, known := config.ModelIDOn(p, model)
	if !has {
		id = model[strings.LastIndexByte(model, '/')+1:]
	}
	if to := openDesignModelUpgrades[id]; p == config.ProviderOpenDesign && to != "" {
		if listed, _, _ := config.ModelIDOn(p, to); listed == to || !known {
			return to
		}
	}
	return id
}

// planGate says which provider plan-gate answer an error is, if any. The two
// gates are handled differently by the failover loop: an Open-Design
// per-model gate fails over without benching the account; a Command Code
// entitlement gate fails over and is remembered by the caller.
type planGate int

const (
	gateNone planGate = iota
	// gateOpenDesignModel: this account may not serve this model (Task 18).
	gateOpenDesignModel
	// gateCommandEntitlement: the gateway says the plan has no API access.
	gateCommandEntitlement
)

// Backend is the per-provider behaviour the proxy dispatches to. Each
// provider implements it once (backend_opencode.go, backend_commandcode.go,
// backend_opendesign.go); the shared failover, relay and transport code asks
// the Backend instead of switching on the provider. Every method preserves the
// behaviour the provider switch had before the split.
type Backend interface {
	Kind() config.ProviderKind
	// Prefix is the model-id prefix that pins a request to this provider
	// ("" when the provider has none).
	Prefix() string
	// Classify parses a pre-stream error body with the provider's vocabulary.
	Classify(resp *http.Response, errBody []byte) *upstream.Error
	// PlanGate reports the provider's plan-gate answer for a parsed error.
	PlanGate(uerr *upstream.Error) planGate
	// Repair rewrites a request the upstream rejected for its effort values.
	// Only Open-Design repairs (ok=false elsewhere).
	Repair(body, errBody []byte) (fixed []byte, action string, ok bool)
	// Normalize maps client reasoning-effort values to what the upstream
	// accepts. action is "" when nothing changed.
	Normalize(model string, body []byte) (fixed []byte, action string)
	// WireBody prepares the body for this provider's wire model id.
	WireBody(body []byte) []byte
	// StyleFor returns the auth style this provider needs on a path.
	StyleFor(path string, style upstream.AuthStyle) upstream.AuthStyle
	// Accepts reports whether this provider can carry the path. pinned says
	// the request was pinned to this provider by its route.
	Accepts(path string, pinned bool) bool
	// GatewayReply reports whether replies arrive in the gateway's NDJSON
	// shape and must be converted before they reach the client.
	GatewayReply() bool
	// NewRequest builds the upstream request for one attempt (no send).
	NewRequest(s *Server, ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Request, error)
}

// backends maps each provider to its Backend. Backends are stateless; the
// Server is passed to NewRequest.
var backends = map[config.ProviderKind]Backend{
	config.ProviderOpenCode:    openCodeBackend{},
	config.ProviderCommandCode: commandCodeBackend{},
	config.ProviderOpenDesign:  openDesignBackend{},
}

// unclassifiedBackend serves an account whose provider is unset or unknown.
// It behaves as OpenCode (the generic path) except for the auth style: the
// provider switches never applied the OpenCode /v1/messages style to these.
type unclassifiedBackend struct{ openCodeBackend }

func (unclassifiedBackend) Kind() config.ProviderKind { return "" }

func (unclassifiedBackend) Prefix() string { return "" }

func (unclassifiedBackend) StyleFor(_ string, style upstream.AuthStyle) upstream.AuthStyle {
	return style
}

// backendFor returns the Backend for a provider.
func backendFor(kind config.ProviderKind) Backend {
	if b, ok := backends[kind]; ok {
		return b
	}
	return unclassifiedBackend{}
}
