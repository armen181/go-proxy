package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// MaxBodyBytes caps the proxied request body (Section 5.2: 32 MB).
const MaxBodyBytes = 32 << 20

// Version is the daemon version string, set at build time.
var Version = "dev"

// Options wires the proxy to the rest of the system.
type Options struct {
	Accounts *accounts.Registry
	Router   *router.Router
	Client   *upstream.Client
	// Command is the Command Code gateway client (nil disables the
	// commandcode provider on the inference path).
	Command *upstream.CommandClient
	// Users is the API user registry used to attribute requests to users by
	// their bearer token (may be nil — requests then have no user).
	Users *users.Registry
	Store *store.Store
	Bus   *EventBus
	// Live returns the current config (settings reads, e.g. proxy token).
	Live func() *config.Config
	// Poller is used to trigger immediate re-polls after GoUsageLimitError.
	Poller *quota.Poller
	// Vision is the vision bridge (Phase A: strip-only). May be nil — the
	// proxy then never touches image parts.
	Vision *vision.Bridge
	// Aging is the tool-result aging retention state (TOOL_RESULT_AGING_
	// REQUIREMENTS.md). May be nil — aging is then inert regardless of the
	// settings. The settings themselves (enabled/minBytes/frontier) come from
	// Live().Settings.ToolResultAging on each request (live config).
	Aging *aging.State
	// VPNDial is deprecated per-provider fallback (kept for backward compat).
	VPNDial func(provider string) func(ctx context.Context, network, addr string) (net.Conn, error)
	// VPNDialAccount dials per-account VPN NetNS (per-account isolation, legacy).
	VPNDialAccount func(accountID string) func(ctx context.Context, network, addr string) (net.Conn, error)
	// VPNProxy returns the Docker-isolated HTTP proxy URL for an account (T1-T3 factory).
	// When non-nil and returning (URL, true), the request goes via that proxy (Transport.Proxy).
	VPNProxy func(accountID string) (*url.URL, bool)
}

// Server is the loopback HTTP proxy.
type Server struct {
	opts    Options
	handler http.Handler
	started time.Time
	// cache is the bounded local response cache (M1). It is created lazily at
	// most once (enabled when ResponseCache is on; size from
	// ResponseCacheMaxMB). cacheOnce guards concurrent creation.
	cache     *ResponseCache
	cacheOnce sync.Once
	// redactCache caches the M4 Redactor for the current live settings
	// (redactMu guards concurrent rebuilds).
	redactMu            sync.Mutex
	redactCache         *config.Redactor
	redactCacheSettings config.Settings
	// Responses is the in-memory ring of recently captured response bodies
	// (Inspect view). Populated only when CaptureResponses is on; entries are
	// keyed by request record id.
	Responses *ResponseCapture
}

// New builds the proxy server and its request handler.
func New(opts Options) *Server {
	s := &Server{opts: opts, started: time.Now(), Responses: NewResponseCapture()}
	s.handler = s.routes()
	return s
}

// redactor returns the cached M4 Redactor for the current live settings,
// rebuilding it when the redaction-relevant settings change. It returns nil
// when redaction is disabled.
func (s *Server) redactor() *config.Redactor {
	if s.opts.Live == nil {
		return nil
	}
	st := s.opts.Live().Settings
	if !st.RedactEnabled {
		return nil
	}
	s.redactMu.Lock()
	defer s.redactMu.Unlock()
	if s.redactCache == nil || !settingsEqualForRedaction(s.redactCacheSettings, st) {
		s.redactCache = config.NewRedactor(st)
		s.redactCacheSettings = st
	}
	return s.redactCache
}

// settingsEqualForRedaction compares only the fields the Redactor is built
// from, so unrelated settings changes don't trigger a rebuild.
func settingsEqualForRedaction(a, b config.Settings) bool {
	if a.RedactEnabled != b.RedactEnabled || a.RedactReplacement != b.RedactReplacement {
		return false
	}
	if len(a.RedactPatterns) != len(b.RedactPatterns) {
		return false
	}
	for i := range a.RedactPatterns {
		if a.RedactPatterns[i] != b.RedactPatterns[i] {
			return false
		}
	}
	return true
}

// responseCache returns the shared response cache, creating it on first use
// from the live settings (enabled + size). It stays disabled when the setting
// is off.
func (s *Server) responseCache() *ResponseCache {
	s.cacheOnce.Do(func() {
		if !s.cacheEnabled() {
			return
		}
		s.cache = NewResponseCache(int64(s.cacheMaxMB()) << 20)
	})
	return s.cache
}

// cacheEnabled reads the live response-cache setting (nil Live → off).
func (s *Server) cacheEnabled() bool {
	if s.opts.Live == nil {
		return false
	}
	return s.opts.Live().Settings.ResponseCache
}

// cacheMaxMB reads the live cache size setting, falling back to the default.
func (s *Server) cacheMaxMB() int {
	if s.opts.Live == nil {
		return config.DefaultResponseCacheMaxMB
	}
	if mb := s.opts.Live().Settings.ResponseCacheMaxMB; mb > 0 {
		return mb
	}
	return config.DefaultResponseCacheMaxMB
}

// Handler returns the http.Handler (used by httptest and the daemon).
func (s *Server) Handler() http.Handler { return s.handler }

// routes wires paths per Section 5.1.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/responses", s.handleInference(upstream.AuthBearer, true))
	mux.HandleFunc("/v1/chat/completions", s.handleInference(upstream.AuthBearer, true))
	mux.HandleFunc("/v1/messages", s.handleInference(upstream.AuthXAPIKey, true))
	mux.HandleFunc("/", s.handleInference(upstream.AuthBearer, false))
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"activeAccounts": s.opts.Router.HealthyCount(),
		"proxyVersion":   Version,
		"proxyPort":      s.opts.Live().Settings.ProxyPort,
		"uptime":         time.Since(s.started).Truncate(time.Second).String(),
	})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	models, err := s.opts.Client.Models(r.Context())
	if err != nil {
		http.Error(w, "upstream model catalog unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   models,
	})
}

// handleInference builds the handler for one inference path.
func (s *Server) handleInference(style upstream.AuthStyle, _ bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.routeInference(w, r, r.URL.Path, style)
	}
}

// extractModel pulls the model id from a JSON body, normalizes the
// opencode-go/ and commandcode/ prefixes away, and returns both the ORIGINAL
// model id (provider-scoped, used for routing so opencode and commandcode
// resolve to different accounts) and the normalized body for forwarding.
func extractModel(body []byte) (original string, normalized string, out []byte) {
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", "", body
	}
	original = doc.Model
	normalized = normalizeModel(doc.Model)
	if normalized != original {
		var m map[string]any
		if json.Unmarshal(body, &m) == nil {
			m["model"] = normalized
			if b, err := json.Marshal(m); err == nil {
				return original, normalized, b
			}
		}
	}
	return original, normalized, body
}

// normalizeModel strips known provider prefixes from the model id.
func normalizeModel(m string) string {
	for _, p := range []string{"opencode-go/", "commandcode/"} {
		m = strings.TrimPrefix(m, p)
	}
	return m
}

// writeSynthesizedLimit renders a router-synthesized GoUsageLimitError as an
// HTTP response with retry-after preserved.
func writeSynthesizedLimit(w http.ResponseWriter, err *upstream.Error) {
	h := w.Header()
	h.Set("Content-Type", "text/plain;charset=UTF-8")
	if err.RetryAfterSecs > 0 {
		h.Set("Retry-After", fmt.Sprintf("%d", err.RetryAfterSecs))
	}
	w.WriteHeader(err.StatusCode)
	payload := map[string]any{
		"type":  "error",
		"error": map[string]any{"type": err.Type, "message": err.Message},
		"metadata": map[string]any{
			"workspace": err.Workspace,
			"limitName": err.LimitName,
		},
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// bearerToken extracts the bearer token from the incoming Authorization
// header.
func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[len("bearer "):])
	}
	return ""
}

// copyInferenceHeaders copies upstream response headers we care about to the
// client (preserving content-type incl. text/event-stream and retry-after).
func copyInferenceHeaders(dst, src http.Header) {
	for _, k := range []string{
		"Content-Type",
		"Retry-After",
		"Cache-Control",
		"X-Request-Id",
		"OpenAI-Processing-Ms",
	} {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
}

// flushWriter flushes after every write so SSE chunks reach opencode promptly.
type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (fw *flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if err == nil {
		fw.f.Flush()
	}
	return n, err
}

var _ io.Writer = (*flushWriter)(nil)
