package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/imageshrink"
	"github.com/goproxy/goproxy-core/internal/netguard"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/sessions"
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
	// CacheWatch tracks per-session prompt-cache misses and blocks sessions
	// that keep missing (nil disables the cache guard).
	CacheWatch *cachewatch.Watcher
	// Sessions lists recent opencode sessions (names, stats, peak-pause
	// switch); nil disables session tracking and the peak-hour pause.
	Sessions *sessions.Registry
	// PeakSchedule returns the current peak-hour schedule (nil: no pause).
	PeakSchedule func() peak.Schedule
	Accounts     *accounts.Registry
	Router       *router.Router
	Client       *upstream.Client
	// Command is the Command Code gateway client (nil disables the
	// commandcode provider on the inference path).
	Command *upstream.CommandClient
	// OpenDesign is the Open-Design AMR link client (nil disables the
	// open-design provider on the inference path).
	OpenDesign *upstream.OpenDesignClient
	// Users is the API user registry used to attribute requests to users by
	// their bearer token (may be nil — requests then have no user).
	Users *users.Registry
	// ProxyBind is the effective listen address (after config.EffectiveBind).
	// Anything other than loopback requires auth for every request.
	ProxyBind string
	Store     *store.Store
	Bus       *EventBus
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
	// GlobalVPNEnabled reports whether the global VPN is on. When it is, every
	// account must egress through its tunnel (fail closed). May be nil.
	GlobalVPNEnabled func() bool
	// Console serves /console/* and /zen/go/v1/usage (the opencode sign-in
	// and usage routes). May be nil: those paths then 404. SetConsole can
	// install it later, once the handler's collaborators exist.
	Console http.Handler
	// MCPEnabled reports whether the MCP server (Remote PCs) is on. Nil
	// means off: the Remote PCs skill is then not served or listed.
	MCPEnabled func() bool
}

// Server is the loopback HTTP proxy.
type Server struct {
	opts    Options
	handler http.Handler
	started time.Time
	// redactCache caches the M4 Redactor for the current live settings
	// (redactMu guards concurrent rebuilds).
	redactMu            sync.Mutex
	redactCache         *config.Redactor
	redactCacheSettings config.Settings
	// Responses is the in-memory ring of recently captured response bodies
	// (Inspect view). Populated only when CaptureResponses is on; entries are
	// keyed by request record id.
	Responses *ResponseCapture
	// egress caches the per-tunnel HTTP clients used by send.
	egress transportCache
	// console is the opencode sign-in and usage handler (nil: 404).
	console atomic.Pointer[http.Handler]
	// mcp is the MCP server for Remote PCs (nil: 404). See SetMCP.
	mcp atomic.Pointer[http.Handler]
	// ocModels memoizes the opencode model list served to the console
	// handler (see opencode_models.go).
	ocModels opencodeModelCache
	// shrink keeps the shrunk screenshots (settings.shrinkImages) in memory.
	shrink *imageshrink.Cache
	// odSlots caps in-flight Open-Design requests per account; requests above
	// the cap wait here for a free account (concurrency.go).
	odSlots slotPool
	// limited holds the models whose accounts are all out of quota, as already
	// announced (publishAllLimited).
	limitedMu sync.Mutex
	limited   map[string]bool
	// clockOffset is set by noteClock (nil until a provider has answered).
	clockOffset atomic.Pointer[time.Duration]
	// shutdownCh is closed by BeginShutdown so held streams can end with a
	// retryable error during graceful shutdown.
	shutdownOnce sync.Once
	shutdownCh   chan struct{}
	// ctxRatios learns the real prompt-token / guard-estimate ratio per model
	// from reported usage (see context_ratio.go).
	ctxRatioMu sync.Mutex
	ctxRatios  map[contextRatioKey]*contextRatioState
	// active lists open requests for the Now panel and /api/requests/active.
	active *activeRegistry
}

// shrinkCacheBytes is the memory limit of the screenshot shrink cache.
const shrinkCacheBytes = 32 << 20

// New builds the proxy server and its request handler.
func New(opts Options) *Server {
	s := &Server{opts: opts, started: time.Now(), Responses: NewResponseCapture(),
		shrink: imageshrink.NewCache(shrinkCacheBytes, 0), shutdownCh: make(chan struct{}), active: newActiveRegistry()}
	if opts.Console != nil {
		s.SetConsole(opts.Console)
	}
	s.handler = netguard.Guard(s.routes(), netguard.AllowLocal(s.allowedHosts))
	return s
}

// BeginShutdown tells held peak-hour and quota-wait streams to end with a
// retryable error instead of being cut silently when the process exits.
func (s *Server) BeginShutdown() {
	s.shutdownOnce.Do(func() {
		if s.shutdownCh == nil {
			s.shutdownCh = make(chan struct{})
		}
		close(s.shutdownCh)
	})
}

// ShutdownCh is closed once BeginShutdown was called.
func (s *Server) ShutdownCh() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.shutdownCh
}

func (s *Server) shuttingDown() bool {
	select {
	case <-s.ShutdownCh():
		return true
	default:
		return false
	}
}

// SetConsole installs the opencode sign-in and usage handler. It may be called
// after New; requests before the call see 404.
func (s *Server) SetConsole(h http.Handler) {
	s.console.Store(&h)
}

// SetMCP installs the MCP server handler on /mcp. It owns its own checks (method,
// key, on/off); nil or unset means 404.
func (s *Server) SetMCP(h http.Handler) {
	s.mcp.Store(&h)
}

// handleMCP forwards /mcp to the installed MCP handler. MCP keys work only here.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	h := s.mcp.Load()
	if h == nil {
		handleNotFound(w, r)
		return
	}
	(*h).ServeHTTP(w, r)
}

// handleConsole forwards the console paths to the installed handler. They are
// never proxied upstream.
func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request) {
	h := s.console.Load()
	if h == nil {
		handleNotFound(w, r)
		return
	}
	(*h).ServeHTTP(w, r)
}

// redactor returns the cached M4 Redactor for the current live settings,
// rebuilding it when the redaction-relevant settings change. Redaction has no
// off switch: whatever settings.redactEnabled says, captured bodies, inspected
// responses and stored error texts are scrubbed. Only a nil config gives nil.
func (s *Server) redactor(snap *config.Config) *config.Redactor {
	if snap == nil {
		return nil
	}
	st := snap.Settings
	st.RedactEnabled = true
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

// liveCfg returns the current live config, or nil when none is wired. Request
// paths take one snapshot and pass it down instead of re-reading (each read
// deep-clones the config).
func (s *Server) liveCfg() *config.Config {
	if s.opts.Live == nil {
		return nil
	}
	return s.opts.Live()
}

// Handler returns the http.Handler (used by httptest and the daemon).
func (s *Server) Handler() http.Handler { return s.handler }

// routes wires paths per Section 5.1.
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	// Agent skills: discoverable documentation any coding agent can fetch to
	// understand and configure itself against this proxy.
	mux.HandleFunc("/skills", s.handleSkillsIndex)
	mux.HandleFunc("/skills.json", s.handleSkillsIndex)
	mux.HandleFunc("/skill.md", s.handleSkillMD)
	mux.HandleFunc("/llms.txt", s.handleLLMsTxt)
	mux.HandleFunc("/.well-known/skills/index.json", s.handleWellKnownIndex)
	mux.HandleFunc("/.well-known/skills/", s.handleWellKnownSkill)
	// Provider-scoped base URLs: each provider gets its own /v1 surface (model
	// list + inference) so a client can configure one base URL per provider and
	// routing is pinned by the path. The merged /v1 surface stays for clients
	// that want the whole catalog in one place.
	mux.HandleFunc("/opencode-go/v1/models", s.handleProviderModels(config.ProviderOpenCode))
	mux.HandleFunc("/opencode-go/models", s.handleProviderModels(config.ProviderOpenCode))
	mux.HandleFunc("/opencode-go/v1/responses", s.handleProviderInference(config.ProviderOpenCode, upstream.AuthBearer))
	mux.HandleFunc("/opencode-go/v1/chat/completions", s.handleProviderInference(config.ProviderOpenCode, upstream.AuthBearer))
	mux.HandleFunc("/opencode-go/v1/messages", s.handleProviderInference(config.ProviderOpenCode, upstream.AuthXAPIKey))
	mux.HandleFunc("/opencode-go/responses", s.handleProviderInference(config.ProviderOpenCode, upstream.AuthBearer))
	mux.HandleFunc("/opencode-go/chat/completions", s.handleProviderInference(config.ProviderOpenCode, upstream.AuthBearer))
	mux.HandleFunc("/opencode-go/messages", s.handleProviderInference(config.ProviderOpenCode, upstream.AuthXAPIKey))
	mux.HandleFunc("/commandcode/v1/models", s.handleProviderModels(config.ProviderCommandCode))
	mux.HandleFunc("/commandcode/models", s.handleProviderModels(config.ProviderCommandCode))
	mux.HandleFunc("/commandcode/v1/responses", s.handleProviderInference(config.ProviderCommandCode, upstream.AuthBearer))
	mux.HandleFunc("/commandcode/v1/chat/completions", s.handleProviderInference(config.ProviderCommandCode, upstream.AuthBearer))
	mux.HandleFunc("/commandcode/v1/messages", s.handleProviderInference(config.ProviderCommandCode, upstream.AuthXAPIKey))
	mux.HandleFunc("/commandcode/responses", s.handleProviderInference(config.ProviderCommandCode, upstream.AuthBearer))
	mux.HandleFunc("/commandcode/chat/completions", s.handleProviderInference(config.ProviderCommandCode, upstream.AuthBearer))
	mux.HandleFunc("/commandcode/messages", s.handleProviderInference(config.ProviderCommandCode, upstream.AuthXAPIKey))
	mux.HandleFunc("/open-design/v1/models", s.handleProviderModels(config.ProviderOpenDesign))
	mux.HandleFunc("/open-design/models", s.handleProviderModels(config.ProviderOpenDesign))
	mux.HandleFunc("/open-design/v1/responses", s.handleProviderInference(config.ProviderOpenDesign, upstream.AuthBearer))
	mux.HandleFunc("/open-design/v1/chat/completions", s.handleProviderInference(config.ProviderOpenDesign, upstream.AuthBearer))
	mux.HandleFunc("/open-design/v1/messages", s.handleProviderInference(config.ProviderOpenDesign, upstream.AuthBearer))
	mux.HandleFunc("/open-design/responses", s.handleProviderInference(config.ProviderOpenDesign, upstream.AuthBearer))
	mux.HandleFunc("/open-design/chat/completions", s.handleProviderInference(config.ProviderOpenDesign, upstream.AuthBearer))
	mux.HandleFunc("/open-design/messages", s.handleProviderInference(config.ProviderOpenDesign, upstream.AuthBearer))
	mux.HandleFunc("/v1/models", s.handleModels)
	// Legacy clients that point a provider baseURL at the proxy without /v1
	// fetch <base>/models; serve the merged catalog instead of forwarding the
	// unknown path upstream (which answered 404 HTML).
	mux.HandleFunc("/models", s.handleModels)
	mux.HandleFunc("/v1/usage", s.handleUsage)
	// opencode sign-in (device flow) and its usage meters. Served locally by
	// the console handler; the paths are never forwarded upstream.
	mux.HandleFunc("/console/", s.handleConsole)
	mux.HandleFunc("/zen/go/v1/usage", s.handleConsole)
	// MCP server for Remote PCs (its own key, method and on/off checks).
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("/v1/responses", s.handleInference(upstream.AuthBearer, true))
	mux.HandleFunc("/v1/chat/completions", s.handleInference(upstream.AuthBearer, true))
	mux.HandleFunc("/v1/messages", s.handleInference(upstream.AuthXAPIKey, true))
	// Anything else is not a proxy route: answer locally and never forward it
	// (a catch-all would relay arbitrary paths with the live account key).
	mux.HandleFunc("/", handleNotFound)
	return mux
}

// providerPathPrefix is the URL prefix of a provider-scoped base URL.
func providerPathPrefix(kind config.ProviderKind) string {
	switch kind {
	case config.ProviderCommandCode:
		return "/commandcode"
	case config.ProviderOpenDesign:
		return "/open-design"
	default:
		return "/opencode-go"
	}
}

// handleProviderModels serves GET {prefix}/v1/models: only that provider's
// models, with bare ids (the base URL already pins the provider, so no scoped
// prefix is needed and opencode displays clean ids).
func (s *Server) handleProviderModels(kind config.ProviderKind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if _, ok := s.authorize(r); !ok {
			writeAuthError(w, "Invalid API key provided.")
			return
		}
		var data []any
		switch kind {
		case config.ProviderCommandCode:
			for _, row := range commandModelRowsForBaseURL(s.opts.Command) {
				data = append(data, row)
			}
		case config.ProviderOpenDesign:
			models, err := s.openDesignModels(r.Context())
			if err != nil {
				http.Error(w, "open-design model catalog unavailable: "+err.Error(), http.StatusBadGateway)
				return
			}
			for _, row := range enrichOpenModelRows(models) {
				data = append(data, row)
			}
		default:
			models, err := s.opts.Client.Models(r.Context())
			if err != nil {
				http.Error(w, "upstream model catalog unavailable: "+err.Error(), http.StatusBadGateway)
				return
			}
			for _, row := range enrichOpenModelRows(models) {
				data = append(data, row)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	}
}

// handleProviderInference serves the inference paths under a provider-scoped
// base URL: the provider prefix is stripped from the upstream path and the
// request's model id is pinned to that provider so routing cannot fall through
// to the other provider's accounts.
//
// The legacy base form without the /v1 segment (for example
// /opencode-go/chat/completions) is normalized to /v1/<endpoint> so the
// upstream always sees the versioned path.
func (s *Server) handleProviderInference(kind config.ProviderKind, style upstream.AuthStyle) http.HandlerFunc {
	prefix := providerPathPrefix(kind)
	return func(w http.ResponseWriter, r *http.Request) {
		if !requirePOST(w, r) {
			return
		}
		path := strings.TrimPrefix(r.URL.Path, prefix)
		if !strings.HasPrefix(path, "/") {
			path = r.URL.Path
		}
		if !strings.HasPrefix(path, "/v1/") {
			path = "/v1" + path
		}
		s.routeInferencePinned(w, r, path, style, kind)
	}
}

// requirePOST answers 405 (with Allow: POST) unless the request is a POST.
func requirePOST(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", http.MethodPost)
	writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed; use POST")
	return false
}

// handleNotFound answers any path that is not a proxy route. Nothing is
// forwarded upstream.
func handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSONError(w, http.StatusNotFound, "not_found", "unknown path")
}

// writeJSONError writes the OpenAI-style error envelope used by the proxy.
func writeJSONError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": typ, "message": msg}})
}

// handleUsage serves GET /v1/usage: the OpenCode quota endpoint, forwarded
// upstream with the client's method (GET). Other methods get 405.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed; use GET")
		return
	}
	s.routeInference(w, r, "/v1/usage", upstream.AuthBearer)
}

// openDesignModels fetches the Open-Design catalog using an enabled
// open-design account's key, falling back to the client's configured default
// token (--open-design-api-key / OD_API_TOKEN).
func (s *Server) openDesignModels(ctx context.Context) ([]upstream.Model, error) {
	if s.opts.OpenDesign == nil {
		return nil, fmt.Errorf("open-design provider not configured")
	}
	return s.opts.OpenDesign.Models(ctx, s.openDesignKey())
}

// openDesignKey picks the credential for open-design catalog fetches: the
// first enabled open-design account's key, else the client's default token.
func (s *Server) openDesignKey() string {
	if s.opts.Accounts != nil {
		for _, a := range s.opts.Accounts.List() {
			if a.Provider == config.ProviderOpenDesign && a.Key != "" {
				return a.Key
			}
		}
	}
	if s.opts.OpenDesign != nil {
		return s.opts.OpenDesign.DefaultKey()
	}
	return ""
}

// commandKeys are the keys of the enabled Command Code accounts.
func (s *Server) commandKeys() []string {
	if s.opts.Accounts == nil {
		return nil
	}
	var out []string
	for _, a := range s.opts.Accounts.List() {
		if a.Provider == config.ProviderCommandCode && a.Enabled && a.Key != "" {
			out = append(out, a.Key)
		}
	}
	return out
}

// pinModel prefixes the request body's model with the provider-scoped prefix
// (unless it already carries one) so the router resolves that provider's
// accounts. The body keeps the bare id — each upstream maps it itself.
func pinModel(body []byte, pin config.ProviderKind) []byte {
	env, err := parseEnvelope(body)
	if err != nil || env.Model == "" {
		return body
	}
	for _, p := range []string{"commandcode/", "opencode-go/", "open-design/"} {
		if strings.HasPrefix(env.Model, p) {
			return body
		}
	}
	prefix := "opencode-go/"
	switch pin {
	case config.ProviderCommandCode:
		prefix = "commandcode/"
	case config.ProviderOpenDesign:
		prefix = "open-design/"
	}
	if err := env.Set("model", prefix+env.Model); err != nil {
		return body
	}
	return env.Bytes()
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var port int
	if snap := s.liveCfg(); snap != nil {
		port = snap.Settings.ProxyPort
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":         "ok",
		"activeAccounts": s.opts.Router.HealthyCount(),
		"proxyVersion":   Version,
		"proxyPort":      port,
		"uptime":         time.Since(s.started).Truncate(time.Second).String(),
	})
}

// handleModels serves the OpenAI-compatible model list. It merges the upstream
// (OpenCode) catalog with the Command Code GOAT catalog so any
// OpenAI-compatible coding agent can auto-configure against this proxy: the
// Command Code entries carry the provider-scoped id clients must send
// (commandcode/<slug>), plus display name, vision flag and pricing hints as
// extra fields (OpenAI clients ignore unknown keys).
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.authorize(r); !ok {
		writeAuthError(w, "Invalid API key provided.")
		return
	}
	models, err := s.opts.Client.Models(r.Context())
	if err != nil {
		http.Error(w, "upstream model catalog unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	data := make([]any, 0, len(models)+32)
	for _, row := range enrichOpenModelRows(models) {
		data = append(data, row)
	}
	for _, row := range commandModelRows(s.opts.Command) {
		data = append(data, row)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

// enrichOpenModelRows renders the upstream (OpenCode) catalog as OpenAI-shaped
// rows plus the configuration facts a client needs to choose a model:
// context_length (input context tokens), vision, pricing stays provider-side.
func enrichOpenModelRows(models []upstream.Model) []map[string]any {
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		row := map[string]any{"id": m.ID, "object": "model"}
		if m.Created > 0 {
			row["created"] = m.Created
		}
		if m.OwnedBy != "" {
			row["owned_by"] = m.OwnedBy
		}
		if m.Vision || config.VisionCapable(config.ProviderOpenCode, m.ID) {
			row["vision"] = true
		}
		if ctx := config.FactsFor(config.ProviderOpenCode, m.ID).ContextWindow; ctx > 0 {
			row["context_length"] = ctx
		}
		out = append(out, row)
	}
	return out
}

// commandModelRows renders the GOAT catalog as OpenAI-shaped model entries under
// the provider-scoped id this proxy routes (commandcode/<slug>). Bare slugs are
// deliberately NOT exported on the merged surface: a bare id may resolve to
// either provider, and an auto-configured client must be able to address
// Command Code deterministically.
func commandModelRows(cmd *upstream.CommandClient) []map[string]any {
	return commandModelRowsWith(cmd, func(slug string) string { return "commandcode/" + slug })
}

// commandModelRowsForBaseURL renders the same rows with BARE slugs: the
// provider-scoped base URL (/commandcode/v1) already pins the provider, so the
// client's model picker shows clean ids.
func commandModelRowsForBaseURL(cmd *upstream.CommandClient) []map[string]any {
	return commandModelRowsWith(cmd, func(slug string) string { return slug })
}

func commandModelRowsWith(cmd *upstream.CommandClient, idOf func(string) string) []map[string]any {
	if cmd == nil {
		return nil
	}
	entries := cmd.CommandCatalog()
	now := time.Now().Unix()
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		row := map[string]any{
			"id":       idOf(e.Slug),
			"object":   "model",
			"created":  now,
			"owned_by": "commandcode",
			"name":     e.Name,
		}
		if e.Vision {
			row["vision"] = true
		}
		if e.ContextWindow > 0 {
			row["context_length"] = e.ContextWindow
		}
		if e.MaxOutput > 0 {
			row["max_output_tokens"] = e.MaxOutput
		}
		if e.Input > 0 || e.Output > 0 || e.Monthly > 0 {
			pricing := map[string]any{
				"input":           e.Input,
				"output":          e.Output,
				"cache_read":      e.CacheRead,
				"monthly_credits": e.Monthly,
			}
			if e.CacheWrite > 0 {
				pricing["cache_write"] = e.CacheWrite
			}
			if e.PeakInput > 0 {
				pricing["peak_input"] = e.PeakInput
			}
			if e.PeakOutput > 0 {
				pricing["peak_output"] = e.PeakOutput
			}
			row["pricing"] = pricing
		}
		out = append(out, row)
	}
	return out
}

// handleInference builds the handler for one inference path.
func (s *Server) handleInference(style upstream.AuthStyle, _ bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !requirePOST(w, r) {
			return
		}
		s.routeInference(w, r, r.URL.Path, style)
	}
}

// extractModel pulls the model id from a JSON body, normalizes the
// opencode-go/ and commandcode/ prefixes away, and returns both the ORIGINAL
// model id (provider-scoped, used for routing so opencode and commandcode
// resolve to different accounts) and the normalized body for forwarding.
func extractModel(body []byte) (original string, normalized string, out []byte) {
	original, normalized, out, _ = extractModelInfo(body)
	return original, normalized, out
}

// extractModelInfo is extractModel plus the request's stream flag, read from
// the same envelope parse so the body is not unmarshalled again per stage.
func extractModelInfo(body []byte) (original string, normalized string, out []byte, stream bool) {
	env, err := parseEnvelope(body)
	if err != nil {
		return "", "", body, false
	}
	stream = env.Stream
	original = env.Model
	normalized = normalizeModel(original)
	if normalized != original {
		if err := env.Set("model", normalized); err == nil {
			return original, normalized, env.Bytes(), stream
		}
	}
	return original, normalized, body, stream
}

// normalizeModel strips known provider prefixes from the model id.
func normalizeModel(m string) string {
	for _, p := range []string{"opencode-go/", "commandcode/", "open-design/"} {
		m = strings.TrimPrefix(m, p)
	}
	return m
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
