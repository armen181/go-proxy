// Package admin implements the loopback REST + SSE API (Section 5.6) that the
// GoProxy desktop app uses to manage accounts, routing, settings and to stream
// live events. It is token-authenticated: the token is generated at core start
// and handed to the app via stdin/env, so the app is the sole legitimate
// client.
package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/netguard"
	"github.com/goproxy/goproxy-core/internal/notify"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/vision"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// Options wires the admin API to the rest of the system.
type Options struct {
	Token    string
	Registry *accounts.Registry
	Router   *router.Router
	Client   *upstream.Client
	// Command is the Command Code gateway client (used for the provider
	// catalog in /api/state; may be nil).
	Command *upstream.CommandClient
	// OpenDesign is the Open-Design AMR link client (used by the on-demand
	// amr-probe account action; may be nil — open-design then is not
	// configured).
	OpenDesign *upstream.OpenDesignClient
	// Users is the API user registry (may be nil when user management is
	// disabled).
	Users  *users.Registry
	Store  *store.Store
	Bus    *proxy.EventBus
	Poller *quota.Poller
	// CacheWatch is the prompt-cache guard (nil: feature off; the cache
	// guard endpoints then report it disabled).
	CacheWatch *cachewatch.Watcher
	// Sessions / PeakSchedule back the Sessions page and the peak-hour
	// pause (nil: off).
	Sessions     *sessions.Registry
	PeakSchedule func() peak.Schedule
	Live         *config.LiveConfig
	// Proxy is the proxy server, wired so admin replays (M2) can re-forward a
	// captured body through the normal proxy path. May be nil (replay then
	// returns 503).
	Proxy *proxy.Server
	// Save persists the config (called after admin mutations).
	Save    func() error
	Version string
	// Warnings are startup warnings shown in the web UI (for example a bind
	// that fell back to loopback because no auth is configured).
	Warnings []string
	Logger   *log.Logger
	// DataDir is the goproxy data directory (for admin-credentials.json).
	DataDir string
	// ODControl reads Open-Design control-plane data (provider check).
	ODControl *upstream.OpenDesignControlClient
	// VPN is the per-provider isolated VPN manager (host network untouched).
	// Nil = VPN disabled.
	VPN *vpn.Manager
	// DockerVPN is the Docker-isolated per-account VPN factory (T2). When set,
	// it is the source of truth for per-account tunnels; VPN is the legacy NetNS fallback.
	DockerVPN *vpn.DockerManager
	// WebhookURL / WebhookSecret / WebhookEvents are the initial M5 webhook
	// settings (read at startup). The notifier is rebuilt from the live
	// config on every settings PUT.
	WebhookURL      string
	WebhookSecret   string
	WebhookEvents   []string
	WebhookNotifier *notify.WebhookNotifier
	// Aging is the tool-result aging retention state (may be nil — aging then
	// runs receipts-only or is disabled entirely; the purge action 400s).
	Aging *aging.State
	// Vision is the resolved vision bridge (may be nil — the bridge then
	// strips and the /api/state visionBridge snapshot carries no pinError).
	Vision *vision.Bridge
	// WebUI is the embedded static SPA handler (core/internal/web). When nil
	// the web UI is disabled and every non-/api path 404s. It is mounted on
	// "/" so the /api/* prefixes stay authoritative (the mux picks the most
	// specific pattern) and everything else falls to the SPA.
	WebUI http.Handler
	// OnSettingsChanged is called after a successful PUT /api/settings with the
	// new trayEnabled value (nil when not applicable). The daemon wires it to
	// the tray controller so toggling the switch takes effect without a restart.
	OnSettingsChanged func(trayEnabled *bool)
}

// Server is the admin HTTP server.
type Server struct {
	opts     Options
	handler  http.Handler
	log      *log.Logger
	sessions *sessionStore
	// webhookMu serializes rebuildWebhook (settings PUT vs config import can
	// run concurrently; both stop/replace opts.WebhookNotifier).
	webhookMu sync.Mutex
	// od tracks Open-Design "Sign in for usage" flows (od_login.go).
	odOnce sync.Once
	od     *odLogins
	// odCatalog caches the Open-Design model list for /api/state (hourly).
	odCatalog openDesignCatalog
}

// New builds the admin server.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = log.Default()
	}
	s := &Server{opts: opts, log: opts.Logger, sessions: newSessionStore()}
	s.handler = netguard.Guard(s.routes(), netguard.AllowLocal(s.allowedHosts))
	// Own the webhook notifier (M5): constructed from the initial settings.
	// It is rebuilt from the live config inside handleSettings PUT.
	if s.opts.WebhookNotifier == nil {
		s.opts.WebhookNotifier = notify.New(
			s.opts.Bus, opts.WebhookURL, opts.WebhookSecret, opts.WebhookEvents, s.log)
	}
	return s
}

// Handler returns the http.Handler (used by httptest and the daemon).
func (s *Server) Handler() http.Handler { return s.handler }

// allowedHosts returns the live settings' extra Host/Origin names for netguard.
func (s *Server) allowedHosts() []string {
	if s.opts.Live == nil {
		return nil
	}
	return s.opts.Live.Get().Settings.AllowedHosts
}

func (s *Server) SetOnSettingsChanged(fn func(trayEnabled *bool)) { s.opts.OnSettingsChanged = fn }

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	// Web UI session auth (Phase 1): these are the only routes reachable
	// without an admin token / session.
	mux.HandleFunc("/api/auth/login", s.handleLogin)
	mux.HandleFunc("/api/auth/logout", s.handleLogout)
	mux.HandleFunc("/api/auth/session", s.handleSession)
	mux.HandleFunc("/api/auth/change-password", s.handleChangePassword)
	mux.HandleFunc("/api/auth/sse-ticket", s.auth(s.handleSSETicket))
	mux.HandleFunc("/api/vpn/status", s.auth(s.handleVPNStatus))
	mux.HandleFunc("/api/state", s.auth(s.handleState))
	mux.HandleFunc("/api/cache-guard", s.auth(s.handleCacheGuard))
	mux.HandleFunc("/api/sessions", s.auth(s.handleSessions))
	mux.HandleFunc("/api/sessions/defaults", s.auth(s.handleSessionDefaults))
	mux.HandleFunc("/api/sessions/", s.auth(s.handleSessionItem))
	mux.HandleFunc("/api/cache-guard/", s.auth(s.handleCacheGuardItem))
	mux.HandleFunc("/api/events", s.authStream(s.handleEvents))
	mux.HandleFunc("/api/accounts", s.auth(s.handleAccounts))
	mux.HandleFunc("/api/accounts/", s.auth(s.handleAccountItem))
	mux.HandleFunc("/api/accounts/order", s.auth(s.handleOrder))
	mux.HandleFunc("/api/routing", s.auth(s.handleRouting))
	mux.HandleFunc("/api/groups", s.auth(s.handleGroups))
	mux.HandleFunc("/api/groups/", s.auth(s.handleGroupItem))
	mux.HandleFunc("/api/settings", s.auth(s.handleSettings))
	mux.HandleFunc("/api/requests", s.auth(s.handleRequests))
	mux.HandleFunc("/api/requests/", s.auth(s.handleRequestItem))
	mux.HandleFunc("/api/users", s.auth(s.handleUsers))
	mux.HandleFunc("/api/users/", s.auth(s.handleUserItem))
	mux.HandleFunc("/api/stats", s.auth(s.handleStats))
	mux.HandleFunc("/api/stats/timeseries", s.auth(s.handleStatsTimeseries))
	mux.HandleFunc("/api/stats/series", s.auth(s.handleStatsSeries))
	mux.HandleFunc("/api/stats/failed", s.auth(s.handleStatsFailed))
	mux.HandleFunc("/api/stats/providers", s.auth(s.handleStatsProviders))
	mux.HandleFunc("/api/stats/providers/requests", s.auth(s.handleStatsProviderRequests))
	mux.HandleFunc("/api/actions/recheck", s.auth(s.handleRecheck))
	mux.HandleFunc("/api/actions/refresh-models", s.auth(s.handleRefreshModels))
	mux.HandleFunc("/api/actions/refresh-catalog", s.auth(s.handleRefreshCatalog))
	mux.HandleFunc("/api/actions/pause", s.auth(s.handlePause))
	mux.HandleFunc("/api/actions/resume", s.auth(s.handleResume))
	mux.HandleFunc("/api/actions/aging/purge", s.auth(s.handleAgingPurge))
	mux.HandleFunc("/api/export/config", s.auth(s.handleExportConfig))
	mux.HandleFunc("/api/import/config", s.auth(s.handleImportConfig))
	mux.HandleFunc("/api/export/requests", s.auth(s.handleExportRequests))
	mux.HandleFunc("/api/export/bodies", s.auth(s.handleExportBodies))
	mux.HandleFunc("/api/export/stats.json", s.auth(s.handleExportStats))
	mux.HandleFunc("/api/metrics", s.auth(s.handleMetrics))
	mux.HandleFunc("/api/tokens", s.auth(s.handleTokens))
	mux.HandleFunc("/api/tokens/", s.auth(s.handleTokenItem))
	// The API description carries no secrets, so it is served without auth.
	mux.HandleFunc("/api/openapi.json", s.handleOpenAPI)
	if s.opts.WebUI != nil {
		// The web UI (embedded SPA) serves everything outside /api. The
		// catch-all below keeps the SPA from shadowing unknown /api paths
		// (Go 1.22+ ServeMux: "/" matches any path when no longer pattern
		// wins, so without it /api/nope would return the app shell).
		mux.HandleFunc("/api/{rest...}", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		mux.Handle("/", s.opts.WebUI)
	}
	return mux
}

// auth wraps a handler with bearer-token enforcement (query strings are never
// credentials). The admin token wins; a valid web session is equally accepted,
// unless the session still has to change its password (403). A device token
// is accepted too.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Credentials travel only in the Authorization header: a token in
		// the URL ends up in logs and browser history.
		tok := bearer(r.Header.Get("Authorization"))
		if s.opts.Token != "" && equal(tok, s.opts.Token) {
			next(w, r)
			return
		}
		if info, ok := s.sessions.lookup(tok); ok {
			if info.mustChange {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "password change required"})
				return
			}
			next(w, r)
			return
		}
		// Device tokens (phone app) get the same full access as a session.
		if s.opts.Live != nil {
			if id, ok := s.opts.Live.MatchAPIToken(tok); ok {
				if s.opts.Live.TouchAPIToken(id, time.Now().UTC()) {
					if err := s.persistConfig(); err != nil {
						s.log.Printf("admin: persist config: %v", err)
					}
				}
				next(w, r)
				return
			}
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"type": "AuthError", "message": "Invalid admin token."},
		})
	}
}

// authStream guards GET /api/events. EventSource cannot send headers, so a
// browser opens the stream with a single-use ticket (POST /api/auth/sse-ticket)
// in ?ticket=; every other caller uses the normal auth.
func (s *Server) authStream(next http.HandlerFunc) http.HandlerFunc {
	normal := s.auth(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("ticket") {
			if s.sessions.redeemTicket(q.Get("ticket")) {
				next(w, r)
				return
			}
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"type": "AuthError", "message": "Invalid or used stream ticket."},
			})
			return
		}
		normal(w, r)
	}
}

// --- handlers ---

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	showKeys := r.URL.Query().Get("showKeys") == "1"
	state := s.buildState(showKeys)
	writeJSON(w, http.StatusOK, state)
}

// PriceView is the admin wire shape of one model's price row (Section 12 of
// ARCHITECTURE.md). Unlike config.PriceRow it omits the redundant "model"
// field (the map key already carries it) and is deliberately small.
type PriceView struct {
	In         float64 `json:"in"`
	Out        float64 `json:"out"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	U          float64 `json:"u"`
}

// AccountVPNView is the redacted VPN shape for one account: only safe fields
// (enabled/connected) are shipped — ovpn/auth creds never leave the core.
type AccountVPNView struct {
	Enabled bool `json:"enabled"`
	OVPNSet bool `json:"ovpnSet,omitempty"`
	HasOVPN bool `json:"hasOvpn,omitempty"`
	AuthSet bool `json:"authSet,omitempty"`
}

// AccountView is the JSON shape for one account in every admin API response.
// The raw key is only included when ShowKeys is set (explicit ?showKeys=1);
// otherwise clients receive the masked form (keyMasked).
type AccountView struct {
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	KeyMasked     string              `json:"keyMasked"`
	Key           string              `json:"key,omitempty"`
	Enabled       bool                `json:"enabled"`
	Provider      config.ProviderKind `json:"provider,omitempty"`
	VPN           *AccountVPNView     `json:"vpn,omitempty"`
	State         quota.State         `json:"state"`
	Quota         quota.Usage         `json:"quota"`
	CooldownUntil time.Time           `json:"cooldownUntil"`
	CooldownLimit quota.WindowName    `json:"cooldownLimit"`
	// CooldownReason says why the account is benched ("quota exhausted",
	// "rate limited", "manual"); empty when not benched.
	CooldownReason string    `json:"cooldownReason,omitempty"`
	Invalid        bool      `json:"invalid"`
	LastChecked    time.Time `json:"lastChecked"`
	// NoApiAccess is true when the Command Code gateway remembered this
	// account's credential as plan-gated ("Your Go plan doesn't include API
	// access") — the app surfaces it as "no API access" instead of failing at
	// generation time. Absent for opencode accounts.
	NoApiAccess bool `json:"noApiAccess,omitempty"`
	// LocalUsage is the LOCAL tracked usage for open-design accounts: request
	// counts + token sums over trailing 5h/7d/30d windows aggregated from
	// GoProxy's own request log (the AMR link API exposes no server-side
	// usage). Absent for other providers.
	LocalUsage *store.LocalUsage `json:"localUsage,omitempty"`
	// ControlKeyMasked / ControlKeySet / ControlKeySource describe the
	// Open-Design control-plane credential: masked form, whether one is
	// available, and where it came from ("entry" = per account, "env" = the
	// operator fallback, "" = none). Only for open-design accounts.
	ControlKeyMasked string `json:"controlKeyMasked,omitempty"`
	ControlKeySet    bool   `json:"controlKeySet,omitempty"`
	ControlKeySource string `json:"controlKeySource,omitempty"`
	// QuotaAdvisory is true when Quota is a display-only control-plane
	// reading (Open-Design). Such a reading never drives routing.
	QuotaAdvisory bool `json:"quotaAdvisory,omitempty"`
}

// accountView renders an account for admin responses. The raw key is included
// only when showKeys is true (request explicitly passed ?showKeys=1).
func (s *Server) accountView(a accounts.Account, showKeys bool) AccountView {
	v := AccountView{
		ID:             a.ID,
		Name:           a.Name,
		KeyMasked:      accounts.MaskKey(a.Key),
		Enabled:        a.Enabled,
		Provider:       a.Provider,
		State:          a.State,
		Quota:          a.Quota,
		CooldownUntil:  a.CooldownUntil,
		CooldownLimit:  a.CooldownLimit,
		CooldownReason: a.CooldownReason,
		Invalid:        a.Invalid,
		LastChecked:    a.LastChecked,
		NoApiAccess:    a.NoApiAccess,
		QuotaAdvisory:  a.QuotaAdvisory || a.Quota.Advisory,
	}
	if a.Provider == config.ProviderOpenDesign {
		controlKey := a.ControlKey
		source := ""
		if controlKey != "" {
			source = "entry"
		} else if s.opts.Live != nil {
			if cfg := s.opts.Live.Get(); cfg != nil && cfg.OpenDesignControlKey != "" {
				controlKey = cfg.OpenDesignControlKey
				source = "env"
			}
		}
		if controlKey != "" {
			v.ControlKeySet = true
			v.ControlKeySource = source
			v.ControlKeyMasked = accounts.MaskKey(controlKey)
		}
	}
	if a.VPN != nil {
		v.VPN = &AccountVPNView{
			Enabled: a.VPN.Enabled,
			OVPNSet: a.VPN.OVPN != "",
			HasOVPN: a.VPN.OVPN != "",
			AuthSet: a.VPN.AuthUser != "" || a.VPN.AuthPass != "",
		}
	}
	if showKeys {
		v.Key = a.Key
	}
	return v
}

// attachLocalUsage overlays the LOCAL tracked usage windows (request log
// aggregates) onto open-design accounts. The AMR link API has no server-side
// usage endpoint, so this is the only per-account usage data available for
// them; other providers keep upstream-quota-driven views and are untouched.
// The request log is only read when at least one open-design account exists.
func (s *Server) attachLocalUsage(views []AccountView) {
	hasOpenDesign := false
	for i := range views {
		if views[i].Provider == config.ProviderOpenDesign {
			hasOpenDesign = true
			break
		}
	}
	if !hasOpenDesign {
		return
	}
	recs := s.recentRequests(0)
	now := time.Now().UTC()
	for i := range views {
		if views[i].Provider != config.ProviderOpenDesign {
			continue
		}
		u := store.BuildLocalUsage(recs, views[i].ID, now)
		views[i].LocalUsage = &u
	}
}

// buildState assembles the full snapshot (Section 5.6 GET /api/state).
func (s *Server) buildState(showKeys bool) map[string]any {
	cfg := s.opts.Live.Get()
	accts := s.opts.Registry.List()
	accView := make([]AccountView, 0, len(accts))
	for _, a := range accts {
		accView = append(accView, s.accountView(a, showKeys))
	}
	s.attachLocalUsage(accView)
	rs := s.opts.Router.Snapshot()
	warnings := append([]string{}, s.opts.Warnings...)
	return map[string]any{
		"warnings":   warnings,
		"cacheGuard": s.cacheGuardState(cfg),
		"sessions":   s.sessionsSummary(),
		"version":    s.opts.Version,
		"time":       time.Now().UTC(),
		"settings": func() map[string]any {
			m := map[string]any{
				"proxyPort":            cfg.Settings.ProxyPort,
				"proxyBind":            cfg.Settings.ProxyBind,
				"adminBind":            cfg.Settings.AdminBind,
				"adminPort":            cfg.Settings.AdminPort,
				"switchThreshold":      cfg.Settings.SwitchThreshold,
				"pollIntervalSec":      cfg.Settings.PollIntervalSec,
				"autostart":            cfg.Settings.Autostart,
				"notifications":        cfg.Settings.NotificationsEnabled(),
				"proxyTokenSet":        cfg.Settings.ProxyToken != "",
				"responseCache":        cfg.Settings.ResponseCache,
				"responseCacheMaxMB":   cfg.Settings.ResponseCacheMaxMB,
				"captureBodies":        cfg.Settings.CaptureBodies,
				"captureResponses":     cfg.Settings.CaptureResponses,
				"replayMaxBodiesMB":    cfg.Settings.ReplayMaxBodiesMB,
				"bodiesRetentionHours": cfg.Settings.BodiesRetentionHours,
				"mirrorEnabled":        cfg.Settings.MirrorEnabled,
				"mirrorAccountId":      cfg.Settings.MirrorAccountID,
				"mirrorModelOverride":  cfg.Settings.MirrorModelOverride,
				"mirrorEndpoint":       cfg.Settings.MirrorEndpoint,
				"redactEnabled":        cfg.Settings.RedactEnabled,
				"redactPatterns":       cfg.Settings.RedactPatterns,
				"redactReplacement":    cfg.Settings.RedactReplacement,
				"webhookURL":           cfg.Settings.WebhookURL,
				"webhookSecretSet":     cfg.Settings.WebhookSecret != "",
				"webhookEvents":        cfg.Settings.WebhookEventsResolved(),
				"adminUsername":        cfg.AdminAuthUsername(),
			}
			if cfg.Settings.GlobalVPN != nil {
				m["globalVpn"] = map[string]any{
					"enabled":  cfg.Settings.GlobalVPN.Enabled,
					"authUser": cfg.Settings.GlobalVPN.AuthUser,
					"hasAuth":  cfg.Settings.GlobalVPN.AuthPass != "",
				}
			}
			m["trayEnabled"] = cfg.Settings.TrayEnabledResolved()
			if cfg.Settings.VisionBridge != nil {
				m["visionBridge"] = cfg.Settings.VisionBridge
			}
			if cfg.Settings.ToolResultAging != nil {
				m["toolResultAging"] = cfg.Settings.ToolResultAging
			}
			return m
		}(),
		"vpn": s.vpnStatus(),
		"routing": map[string]any{
			"rules":     rs.Rules,
			"order":     rs.Order,
			"preferred": rs.Preferred,
			"paused":    rs.Paused,
			"threshold": rs.Threshold,
		},
		"groups":   rs.Groups,
		"accounts": accView,
		"requests": s.recentRequests(50),
		"models":   s.modelIDs(),
		// Managed API users (no tokens). Empty list when user management is
		// disabled.
		"users": s.userList(),
		// Full Command Code model catalog (slug → display name) for the app's
		// provider price view. Empty when no command client is configured.
		"commandCatalog": s.commandCatalog(),
		// Open-Design model list (from the account's /v1/models, cached
		// hourly) with Coding Plan membership, credit multiplier and GoProxy
		// list prices. Empty when no enabled open-design account exists.
		"openDesignModels": s.openDesignModels(),
		// Per-model vision capability ("can this model see images"), keyed by
		// normalized bare model id and merged from both providers. The app
		// asks this cheaply instead of computing it from the catalogs.
		"visionModels": s.visionModels(),
		// Resolved vision bridge snapshot. Phase A: engines is always empty
		// (no resolution yet); enabled mirrors the operator's setting.
		"visionBridge": s.visionBridgeSnapshot(),
		// Tool-result aging snapshot: resolved settings + aggregate counters
		// + retention store stats (when retention is wired).
		"toolResultAging": s.toolResultAgingSnapshot(),
		// Per-model upstream protocol (responses | chat | messages). Shipped as
		// data (config.DefaultModelProtocols); unknown models default to chat.
		"modelProtocols": s.modelProtocols(),
		// Built-in per-model price table (Section 12 of ARCHITECTURE.md). Only
		// models with documented prices appear; unpriced catalog models are
		// simply absent (the app renders "—" for them).
		"prices": s.priceTable(),
		// Docs-derived model catalog (opencode.ai/docs/go): display name,
		// endpoint, SDK package, protocol and all price tiers. Falls back to
		// the flat price table when the docs fetch fails (offline).
		"modelCatalog": s.modelCatalog(),
		// Prometheus metrics endpoint path (M3) on this admin port. The UI builds
		// the URL as http://127.0.0.1:<adminPort><metricsPath>; scrapers send the
		// token as an Authorization header. The token is deliberately not
		// exposed here.
		"metricsPath": "/api/metrics",
	}
}

// modelCatalogView is the admin wire shape of one docs catalog entry.
type modelCatalogView struct {
	DisplayName string               `json:"displayName"`
	Endpoint    string               `json:"endpoint"`
	SDKPackage  string               `json:"sdkPackage"`
	Protocol    string               `json:"protocol"`
	Tiers       []upstream.PriceTier `json:"tiers"`
	// ContextWindow is the upstream context window in tokens (0 = unknown);
	// Vision is true when this OpenCode route accepts image input.
	ContextWindow int  `json:"contextWindow,omitempty"`
	Vision        bool `json:"vision,omitempty"`
}

// modelCatalog exposes the docs-derived catalog (primary when online) or a
// fallback built from the flat price table + default protocols (offline). The
// API never breaks on a docs fetch failure.
func (s *Server) modelCatalog() map[string]modelCatalogView {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if docs, err := s.opts.Client.GoDocs(ctx); err == nil && len(docs.Models) > 0 {
		out := make(map[string]modelCatalogView, len(docs.Models))
		for id, m := range docs.Models {
			out[id] = modelCatalogView{
				DisplayName:   m.DisplayName,
				Endpoint:      m.Endpoint,
				SDKPackage:    m.SDKPackage,
				Protocol:      m.Protocol,
				Tiers:         m.Tiers,
				ContextWindow: config.ContextWindowFor(id),
				Vision:        config.ModelVision(id),
			}
		}
		return out
	}
	// Offline fallback: the flat price table + default protocol map, with a
	// single empty-label tier per model.
	prices := s.opts.Live.Get().Prices
	if len(prices) == 0 {
		prices = config.DefaultPriceTable()
	}
	out := make(map[string]modelCatalogView, len(prices))
	for id, p := range prices {
		out[id] = modelCatalogView{
			DisplayName:   id,
			Protocol:      string(config.ProtocolForModel(id)),
			Tiers:         []upstream.PriceTier{{In: p.In, Out: p.Out, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite, U: p.U}},
			ContextWindow: config.ContextWindowFor(id),
			Vision:        config.ModelVision(id),
		}
	}
	return out
}

// priceTable exposes the config's price table (defaults from
// config.DefaultPriceTable when the config ships none) keyed by model ID.
// When the docs catalog is available it is the primary source: each model's
// first/default tier becomes the flat row (the design's "prices = first tier
// or flat-table fallback"). Config-shipped extras not in the docs survive.
func (s *Server) priceTable() map[string]PriceView {
	prices := s.opts.Live.Get().Prices
	if len(prices) == 0 {
		prices = config.DefaultPriceTable()
	}
	out := make(map[string]PriceView, len(prices))
	for id, p := range prices {
		out[id] = PriceView{In: p.In, Out: p.Out, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite, U: p.U}
	}
	// Docs first-tier prices win when the catalog is reachable.
	if docs, err := s.opts.Client.GoDocs(context.Background()); err == nil {
		for id, m := range docs.Models {
			if len(m.Tiers) == 0 {
				continue
			}
			t := m.Tiers[0]
			out[id] = PriceView{In: t.In, Out: t.Out, CacheRead: t.CacheRead, CacheWrite: t.CacheWrite, U: t.U}
		}
	}
	return out
}

func (s *Server) modelProtocols() map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	models, err := s.opts.Client.Models(ctx)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(models))
	for _, m := range models {
		out[m.ID] = string(config.ProtocolForModel(m.ID))
	}
	// Docs-derived protocols win when available (they are the verified
	// endpoint mapping for each model).
	if docs, err := s.opts.Client.GoDocs(ctx); err == nil {
		for id, m := range docs.Models {
			out[id] = m.Protocol
		}
	}
	return out
}

func (s *Server) modelIDs() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	models, err := s.opts.Client.Models(ctx)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.ID)
	}
	return out
}

// commandCatalog exposes the full Command Code model catalog (slug → display
// name) so the app can render the provider's price table. It is static data —
// no per-account probing is performed on this path.
func (s *Server) commandCatalog() []upstream.CommandCatalogEntry {
	if s.opts.Command == nil {
		return nil
	}
	return s.opts.Command.CommandCatalog()
}

// visionModels merges the vision capability from both providers into one map
// keyed by normalized bare model id (NormalizeModelName). OpenCode models
// come from the live /v1/models catalog (when the upstream ships the vision
// flag); Command Code models from the static GOAT catalog metadata.
func (s *Server) visionModels() map[string]bool {
	out := make(map[string]bool)
	if s.opts.Command != nil {
		for _, e := range s.opts.Command.CommandCatalog() {
			if e.Vision {
				out[upstream.NormalizeModelName(e.Slug)] = true
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if models, err := s.opts.Client.Models(ctx); err == nil {
		for _, m := range models {
			if m.Vision {
				out[upstream.NormalizeModelName(m.ID)] = true
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// visionBridgeSnapshot is the resolved vision bridge state shipped by
// /api/state. engines lists the resolved engine chain (account id + model);
// pinError carries a non-empty string when the operator pinned an engine that
// does not resolve (the bridge strips rather than fail the turn, but the admin
// must see the misconfiguration — R3.2).
func (s *Server) visionBridgeSnapshot() map[string]any {
	cfg := s.opts.Live.Get()
	snap := map[string]any{
		"enabled":     false,
		"engine":      "",
		"effort":      "",
		"local":       nil,
		"provider":    "",
		"visionModel": "",
		"engines":     []any{},
		"pinError":    "",
	}
	if vb := cfg.Settings.VisionBridge; vb != nil {
		snap["enabled"] = vb.Enabled
		snap["engine"] = vb.Engine
		snap["effort"] = vb.Effort
		snap["provider"] = string(vb.Provider)
		snap["visionModel"] = vb.VisionModel
		if vb.Local != nil {
			snap["local"] = map[string]any{
				"baseUrl": vb.Local.BaseURL,
				"model":   vb.Local.Model,
			}
		}
	}
	if s.opts.Vision != nil {
		if errMsg := s.opts.Vision.PinError(); errMsg != "" {
			snap["pinError"] = errMsg
		}
		// Resolved engine chain (auto-ranked, cheapest first; up to 3, provider-affine).
		if engines := s.opts.Vision.ResolvedEngines(); len(engines) > 0 {
			list := make([]any, 0, len(engines))
			for _, e := range engines {
				list = append(list, map[string]any{
					"accountId": e.AccountID,
					"model":     e.Model,
					"provider":  e.Provider,
					"local":     e.LocalBase != "",
				})
			}
			snap["engines"] = list
		}
	}
	// Per-provider vision-capable model lists for dropdown population.
	snap["providerVisionModels"] = s.providerVisionModels()
	return snap
}

// providerVisionModels builds per-provider vision-capable model lists.
func (s *Server) providerVisionModels() map[string][]string {
	out := map[string][]string{
		"opencode":    {},
		"commandcode": {},
		// Open-Design ships no vision-capable catalog metadata, so the list
		// stays empty (the provider is still a known key, like the others).
		"open-design": {},
	}
	if s.opts.Command != nil {
		for _, e := range s.opts.Command.CommandCatalog() {
			if e.Vision {
				out["commandcode"] = append(out["commandcode"], e.Slug)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if models, err := s.opts.Client.Models(ctx); err == nil {
		for _, m := range models {
			if m.Vision {
				out["opencode"] = append(out["opencode"], m.ID)
			}
		}
	}
	// Fallback: per-provider so an empty opencode catalog (e.g. Vision
	// flag not yet shipped in /v1/models) still populates its dropdown when
	// commandcode has data, and vice versa. Each provider gets the full
	// known vision set (not just gpt-5.6-luna) so the dropdown is never a
	// single-item list. Slugs keep catalog form per provider (bare for
	// opencode, vendor-prefixed for commandcode).
	fallbackOpencode := []string{"gpt-5.6-luna", "gemini-3.7-flash", "qwen3.7-flash", "qwen3.8-max", "glm-5.3", "mimo-v2.5", "mimo-v2.5-pro"}
	fallbackCommandcode := []string{"gpt-5.6-luna", "google/gemini-3.7-flash", "alibaba/qwen3.7-flash", "alibaba/qwen3.8-max", "zai/glm-5.3", "xiaomi/mimo-v2.5", "xiaomi/mimo-v2.5-pro"}
	ensureFallback := func(key string, fallback []string) {
		if len(out[key]) >= len(fallback) {
			return
		}
		if len(out[key]) == 0 {
			out[key] = append([]string(nil), fallback...)
			return
		}
		seen := make(map[string]bool, len(out[key])+len(fallback))
		for _, v := range out[key] {
			seen[v] = true
		}
		for _, v := range fallback {
			if !seen[v] {
				out[key] = append(out[key], v)
				seen[v] = true
			}
		}
	}
	ensureFallback("opencode", fallbackOpencode)
	ensureFallback("commandcode", fallbackCommandcode)
	return out
}

// toolResultAgingSnapshot is the resolved tool-result aging state shipped in
// /api/state: settings + aggregate counters from the request log + retention
// store stats (when retention is wired).
func (s *Server) toolResultAgingSnapshot() map[string]any {
	cfg := s.opts.Live.Get()
	snap := map[string]any{
		"enabled":          false,
		"minBytes":         0,
		"frontier":         0,
		"retentionTtlDays": 0,
		"aged":             0,
		"bytesSaved":       int64(0),
		"retentionFiles":   0,
		"retentionBytes":   int64(0),
	}
	if ta := cfg.Settings.ToolResultAging; ta != nil {
		snap["enabled"] = ta.Enabled
		snap["minBytes"] = ta.MinBytes
		snap["frontier"] = ta.Frontier
		snap["retentionTtlDays"] = ta.RetentionTTLDays
	}
	// Aggregate counters from the request log (cheap, matches the stats
	// pattern — the log is bounded).
	if s.opts.Store != nil && s.opts.Store.Log != nil {
		if recs, err := s.opts.Store.Log.Recent(0); err == nil {
			var aged int
			var saved int64
			for i := range recs {
				aged += recs[i].ToolResultsAged
				saved += recs[i].ToolResultBytesSaved
			}
			snap["aged"] = aged
			snap["bytesSaved"] = saved
		}
	}
	if s.opts.Aging != nil {
		if files, bytes := s.opts.Aging.Stats(); files > 0 || bytes > 0 {
			snap["retentionFiles"] = files
			snap["retentionBytes"] = bytes
		}
	}
	return snap
}

// userList returns the managed users as admin views (no tokens), or nil when
// user management is disabled.
func (s *Server) userList() []userView {
	if s.opts.Users == nil {
		return nil
	}
	list := s.opts.Users.List()
	out := make([]userView, 0, len(list))
	for _, u := range list {
		out = append(out, s.userView(u, ""))
	}
	return out
}

func (s *Server) recentRequests(n int) []store.RequestRecord {
	if s.opts.Store == nil || s.opts.Store.Log == nil {
		return nil
	}
	recs, err := s.opts.Store.Log.Recent(n)
	if err != nil {
		s.log.Printf("admin: read request log: %v", err)
		return nil
	}
	return recs
}

// handleEvents serves the SSE stream (quota.updated, account.state,
// request.done, route.changed, config.changed). A snapshot "state" event is
// sent first so clients can render without an extra fetch.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	// Cap SSE subscribers: each connection is a goroutine + bus subscription,
	// and the initial snapshot does upstream fetches — an unbounded count is a
	// self-inflicted DoS vector.
	if s.opts.Bus.Subscribers() >= 32 {
		http.Error(w, "too many event subscribers", http.StatusTooManyRequests)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	ch, cancel := s.opts.Bus.Subscribe()
	defer cancel()

	// Initial full snapshot.
	sendSSE(w, "state", s.buildState(false))
	flusher.Flush()

	// Keepalive ticker.
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-tk.C:
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case e := <-ch:
			sendSSE(w, e.Type, e)
			flusher.Flush()
		}
	}
}

func sendSSE(w http.ResponseWriter, event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}

// handleAccounts implements GET (list) / POST (create) / PUT (update).
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		st := s.buildState(showKeys)
		writeJSON(w, http.StatusOK, st["accounts"])
	case http.MethodPost:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		var body struct {
			Name       string              `json:"name"`
			Key        string              `json:"key"`
			ControlKey string              `json:"controlKey"`
			Enabled    *bool               `json:"enabled"`
			Provider   config.ProviderKind `json:"provider"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		enabled := true
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		if body.Provider == "" {
			body.Provider = config.ProviderOpenCode
		}
		acct, err := s.opts.Registry.AddWithControl(r.Context(), body.Name, body.Key, body.ControlKey, enabled, body.Provider)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, acct.ID, "account created")
		writeJSON(w, http.StatusCreated, s.accountView(*acct, showKeys))
	case http.MethodPut:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		var body struct {
			ID              string                   `json:"id"`
			Name            *string                  `json:"name"`
			Key             *string                  `json:"key"`
			ControlKey      *string                  `json:"controlKey"`
			ClearControlKey bool                     `json:"clearControlKey"`
			Enabled         *bool                    `json:"enabled"`
			Provider        *config.ProviderKind     `json:"provider"`
			VPN             *config.AccountVPNConfig `json:"vpn"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// Merge redacted VPN: blank OVPN/Auth* must not wipe stored secrets.
		var vpnPatch **config.AccountVPNConfig
		if body.VPN != nil {
			merged := *body.VPN
			if prevAcct, ok := s.opts.Registry.Get(body.ID); ok && prevAcct.VPN != nil {
				prev := prevAcct.VPN
				if merged.OVPN == "" && prev.OVPN != "" {
					merged.OVPN = prev.OVPN
				}
				if merged.AuthUser == "" && prev.AuthUser != "" {
					merged.AuthUser = prev.AuthUser
				}
				if merged.AuthPass == "" && prev.AuthPass != "" {
					merged.AuthPass = prev.AuthPass
				}
			}
			vp := &merged
			vpnPatch = &vp
		}
		// Validate max 3 enabled account VPNs before applying.
		if vpnPatch != nil && *vpnPatch != nil && (**vpnPatch).Enabled {
			enabled := 0
			for _, a := range s.opts.Registry.List() {
				if a.ID == body.ID {
					continue
				}
				if a.VPN != nil && a.VPN.Enabled {
					enabled++
				}
			}
			// This account would become enabled.
			prevEnabled := false
			if prev, ok := s.opts.Registry.Get(body.ID); ok && prev.VPN != nil && prev.VPN.Enabled {
				prevEnabled = true
			}
			if !prevEnabled {
				enabled++
			}
			if enabled > 3 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "at most 3 account VPNs may be enabled simultaneously"})
				return
			}
		}
		// Control key: only apply when explicitly supplied; a blank value means
		// "keep the stored one" (the UI omits the field on edit), while
		// clearControlKey removes it.
		var controlPatch *string
		if body.ClearControlKey {
			empty := ""
			controlPatch = &empty
		} else if body.ControlKey != nil && strings.TrimSpace(*body.ControlKey) != "" {
			v := strings.TrimSpace(*body.ControlKey)
			controlPatch = &v
		}
		acct, err := s.updateAccount(r.Context(), body.ID, body.Name, body.Key, controlPatch, body.Enabled, body.Provider, vpnPatch)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		// Sync per-account VPN when VPN changed: prefer Docker factory, fallback to NetNS.
		if vpnPatch != nil {
			refs := make([]vpn.VPNAccountRef, 0, len(s.opts.Registry.List()))
			for _, a := range s.opts.Registry.List() {
				refs = append(refs, vpn.VPNAccountRef{
					ID: a.ID, Name: a.Name, Provider: a.Provider,
					VPN: a.VPN, Enabled: a.Enabled, State: string(a.State),
				})
			}
			if s.opts.DockerVPN != nil {
				_ = s.opts.DockerVPN.SyncAccounts(refs)
			} else if s.opts.VPN != nil {
				_ = s.opts.VPN.SyncAccounts(refs)
			}
		}
		s.publish(proxy.EventConfigChanged, acct.ID, "account updated")
		writeJSON(w, http.StatusOK, s.accountView(*acct, showKeys))
	default:
		w.Header().Set("Allow", "GET, POST, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// updateAccount applies a patch; a new key is validated first.
func (s *Server) updateAccount(ctx context.Context, id string, name, key, controlKey *string, enabled *bool, provider *config.ProviderKind, vpnPatch **config.AccountVPNConfig) (*accounts.Account, error) {
	if key != nil && *key != "" {
		// Validate against the account's provider (current or new).
		p := config.ProviderOpenCode
		if provider != nil && *provider != "" {
			p = *provider
		} else if a, ok := s.opts.Registry.Get(id); ok && a.Provider != "" {
			p = a.Provider
		}
		if _, err := s.opts.Registry.Probe(ctx, *key, p); err != nil {
			return nil, fmt.Errorf("key validation failed: %w", err)
		}
	}
	patch := accounts.UpdatePatch{Name: name, Key: key, ControlKey: controlKey, Enabled: enabled, Provider: provider, VPN: vpnPatch}
	acct, err := s.opts.Registry.Update(id, patch)
	if err != nil {
		return nil, err
	}
	if key != nil && *key != "" {
		s.opts.Registry.ClearInvalid(id)
	}
	return acct, nil
}

// handleAccountItem implements GET /api/accounts/{id}, DELETE, and
// POST /api/accounts/{id}/test.
func (s *Server) handleAccountItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/accounts/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, r)
		return
	}
	// Route /api/accounts/order to the order handler.
	if id == "order" {
		s.handleOrder(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "test" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		pr, err := s.opts.Registry.Test(r.Context(), id)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "usage": pr.Usage})
		return
	}
	if len(parts) == 2 && parts[1] == "amr-probe" {
		s.handleAMRProbe(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "clear-cooldown" {
		s.handleClearCooldown(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "od-login" {
		s.handleODLogin(w, r, id)
		return
	}

	switch r.Method {
	case http.MethodGet:
		showKeys := r.URL.Query().Get("showKeys") == "1"
		acct, ok := s.opts.Registry.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, s.accountView(acct, showKeys))
	case http.MethodDelete:
		if err := s.opts.Registry.Delete(id); err != nil {
			if errors.Is(err, accounts.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, id, "account deleted")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, DELETE, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleAMRProbe implements POST /api/accounts/{id}/amr-probe: an on-demand
// limit probe for Open-Design accounts. The AMR runtime key has no usage
// endpoint, so the probe reads the only live limit data available — the
// membership concurrency counter/reset (by exceeding the streaming cap) and
// the membership tier (from a disabled model's entitlement error). It is
// never wired to a poller.
func (s *Server) handleAMRProbe(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	acct, ok := s.opts.Registry.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if acct.Provider != config.ProviderOpenDesign {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "amr-probe is only available for open-design accounts",
		})
		return
	}
	if s.opts.OpenDesign == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "open-design provider not configured",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	res, err := s.opts.OpenDesign.ProbeLimits(ctx, acct.Key)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleClearCooldown implements POST /api/accounts/{id}/clear-cooldown: it
// lifts a bench (quota exhausted / rate limited / manual) immediately, e.g.
// after the operator topped up an Open-Design wallet before the plan reset.
func (s *Server) handleClearCooldown(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.opts.Registry.Get(id); !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "account not found"})
		return
	}
	if _, err := s.opts.Registry.Update(id, accounts.UpdatePatch{ClearCooldown: true}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// Refresh the real usage figures right away (Clear zeroed the window the
	// bench had marked).
	if s.opts.Poller != nil {
		s.opts.Poller.Trigger(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleOrder implements PUT /api/accounts/order.
func (s *Server) handleOrder(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodPost {
		w.Header().Set("Allow", "PUT, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Order []string `json:"order"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.opts.Registry.SetOrder(body.Order); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
	s.publish(proxy.EventRouteChanged, "", "account order updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "order": s.opts.Registry.Order()})
}

// handleRouting implements GET/PUT /api/routing.
func (s *Server) handleRouting(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rs := s.opts.Router.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"rules":     rs.Rules,
			"order":     rs.Order,
			"preferred": rs.Preferred,
			"paused":    rs.Paused,
			"threshold": rs.Threshold,
		})
	case http.MethodPut:
		var body struct {
			Rules     []config.RoutingRule `json:"rules"`
			Preferred string               `json:"preferred"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			c.Routing = body.Rules
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.opts.Router.SetPreferred(body.Preferred); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventRouteChanged, "", "routing rules updated")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleGroups implements GET (list) / POST (create) / PUT (update) on
// /api/groups.
func (s *Server) handleGroups(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		writeJSON(w, http.StatusOK, map[string]any{"groups": cfg.Groups})
	case http.MethodPost:
		var body config.ProviderGroup
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.validateGroupBody(body, ""); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if body.ID == "" {
			body.ID = "grp-" + randID()
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			for _, g := range c.Groups {
				if g.ID == body.ID {
					return fmt.Errorf("provider group %q already exists", body.ID)
				}
				if strings.EqualFold(g.Name, body.Name) {
					return fmt.Errorf("provider group name %q already in use", body.Name)
				}
			}
			c.Groups = append(c.Groups, body)
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventGroupChanged, body.ID, "provider group created")
		writeJSON(w, http.StatusCreated, body)
	case http.MethodPut:
		// Paused is optional on update: a nil value means "keep the current
		// pause state" so clients that rebuild the payload without the field
		// (older UIs, scripts) don't silently un-pause the group.
		var raw struct {
			config.ProviderGroup
			Paused *bool `json:"paused"`
		}
		if err := decodeJSON(r, &raw); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		body := raw.ProviderGroup
		if body.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "group id is required"})
			return
		}
		if err := s.validateGroupBody(body, body.ID); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			for i := range c.Groups {
				if c.Groups[i].ID == body.ID {
					for j, other := range c.Groups {
						if j != i && strings.EqualFold(other.Name, body.Name) {
							return fmt.Errorf("provider group name %q already in use", body.Name)
						}
					}
					if raw.Paused != nil {
						body.Paused = *raw.Paused
					} else {
						body.Paused = c.Groups[i].Paused
					}
					c.Groups[i] = body
					return nil
				}
			}
			return fmt.Errorf("provider group %q not found", body.ID)
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventGroupChanged, body.ID, "provider group updated")
		writeJSON(w, http.StatusOK, body)
	default:
		w.Header().Set("Allow", "GET, POST, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// validateGroupBody checks a group payload against the live account set
// BEFORE Live.Update normalizes (which would silently drop unknown members).
func (s *Server) validateGroupBody(g config.ProviderGroup, selfID string) error {
	if strings.TrimSpace(g.Name) == "" {
		return errors.New("provider group name is required")
	}
	if len(g.Accounts) == 0 {
		return errors.New("provider group has no member accounts")
	}
	ids := map[string]bool{}
	for _, a := range s.opts.Registry.List() {
		ids[a.ID] = true
	}
	seen := map[string]bool{}
	for _, id := range g.Accounts {
		if !ids[id] {
			return fmt.Errorf("provider group %q references unknown account %q", g.Name, id)
		}
		if seen[id] {
			return fmt.Errorf("provider group %q has duplicate account %q", g.Name, id)
		}
		seen[id] = true
	}
	// Duplicate name (excluding self on update) is checked inside the
	// Live.Update closure (it needs the current config).
	return nil
}

// handleGroupItem implements GET / DELETE /api/groups/{id}.
func (s *Server) handleGroupItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/groups/")
	id := strings.TrimSuffix(rest, "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		g, ok := cfg.GroupByID(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, g)
	case http.MethodDelete:
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			kept := c.Groups[:0]
			found := false
			for _, g := range c.Groups {
				if g.ID == id {
					found = true
					continue
				}
				kept = append(kept, g)
			}
			if !found {
				return fmt.Errorf("provider group %q not found", id)
			}
			c.Groups = kept
			return nil
		})
		if err != nil {
			if strings.Contains(err.Error(), "not found") {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		s.publish(proxy.EventGroupChanged, id, "provider group deleted")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleSettings implements GET/PUT /api/settings.
func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cfg := s.opts.Live.Get()
		writeJSON(w, http.StatusOK, redactSecretSettings(cfg.Settings))
	case http.MethodPut:
		var body config.Settings
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// Preserve the proxyToken unless the payload explicitly overrides it
		// (read it before taking the write lock; RWMutex is not reentrant).
		prev := s.opts.Live.Get().Settings.ProxyToken
		if body.ProxyToken == "" {
			body.ProxyToken = prev
		}
		// Preserve the allowed Host/Origin names unless the payload sends them
		// (a PUT that omits the field must not drop the LAN allow-list).
		if body.AllowedHosts == nil {
			body.AllowedHosts = s.opts.Live.Get().Settings.AllowedHosts
		}
		// Preserve the notifications toggle unless the payload explicitly
		// sends it (absent field = keep the current value; default true).
		if body.Notifications == nil {
			body.Notifications = s.opts.Live.Get().Settings.Notifications
		}
		// Preserve the webhook secret unless the payload explicitly overrides
		// it (the app sends it only when the user typed a new value; absent
		// field = keep the current secret).
		prevSettings := s.opts.Live.Get().Settings
		if body.WebhookSecret == "" && prevSettings.WebhookSecret != "" {
			body.WebhookSecret = prevSettings.WebhookSecret
		}
		// Preserve GlobalVPN secrets when blank (redacted round-trip).
		if body.GlobalVPN != nil && prevSettings.GlobalVPN != nil {
			if body.GlobalVPN.AuthPass == "" && prevSettings.GlobalVPN.AuthPass != "" {
				body.GlobalVPN.AuthPass = prevSettings.GlobalVPN.AuthPass
			}
			if body.GlobalVPN.AuthUser == "" && prevSettings.GlobalVPN.AuthUser != "" {
				body.GlobalVPN.AuthUser = prevSettings.GlobalVPN.AuthUser
			}
		}
		// Preserve nested visionBridge/toolResultAging/globalVpn when absent
		// from the PUT payload (three-case semantics: nil = never configured).
		// The settings screen's visionBridge toggle sends a full block, but
		// other toggles (e.g. responseCache) send a minimal patch — absent
		// blocks must not be wiped or validation fails and the toggle reverts.
		if body.VisionBridge == nil {
			body.VisionBridge = prevSettings.VisionBridge
		}
		if body.ToolResultAging == nil {
			body.ToolResultAging = prevSettings.ToolResultAging
		}
		if body.TrayEnabled == nil {
			body.TrayEnabled = prevSettings.TrayEnabled
		}
		if body.GlobalVPN == nil {
			body.GlobalVPN = prevSettings.GlobalVPN
		}
		if body.CrossProviderFailover == nil {
			body.CrossProviderFailover = prevSettings.CrossProviderFailover
		}
		if body.CacheGuard == nil {
			body.CacheGuard = prevSettings.CacheGuard
		}
		if body.PeakHours == nil {
			body.PeakHours = prevSettings.PeakHours
		}
		// pollIntervalSec is a plain int: absent (0) keeps the stored interval
		// instead of silently resetting it to the default.
		if body.PollIntervalSec == 0 {
			body.PollIntervalSec = prevSettings.PollIntervalSec
		}
		// bodiesRetentionHours is a plain int: absent (0) keeps the stored value
		// so a whitelisted UI save cannot silently reset the retention window.
		if body.BodiesRetentionHours == 0 {
			body.BodiesRetentionHours = prevSettings.BodiesRetentionHours
		}
		cfg, err := s.opts.Live.Update(func(c *config.Config) error {
			c.Settings = body
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if s.opts.Store != nil {
			// Turning capture off must not leave previously captured prompts on
			// disk.
			if prevSettings.CaptureBodies && !cfg.Settings.CaptureBodies {
				if err := s.opts.Store.PurgeBodies(); err != nil {
					s.log.Printf("admin: purge captured bodies: %v", err)
				}
			}
			s.opts.Store.SetBodiesRetention(time.Duration(cfg.Settings.BodiesRetentionHours) * time.Hour)
		}
		if s.opts.Router != nil {
			s.opts.Router.SetCrossProviderFailover(cfg.Settings.CrossProviderFailoverOn())
		}
		if s.opts.Poller != nil {
			s.opts.Poller.SetInterval(time.Duration(cfg.Settings.PollIntervalSec) * time.Second)
		}
		if s.opts.CacheWatch != nil {
			s.opts.CacheWatch.SetConfig(cachewatch.ConfigFrom(cfg.Settings.CacheGuard))
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.opts.Registry.SetThreshold(cfg.Settings.SwitchThreshold)
		s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
		// Live-update vision bridge without daemon restart: push new
		// Provider/VisionModel fields (ranking recomputes on next
		// ResolvedEngines/MaybeBridge from the provider-affine closure that
		// captures provider via Bridge fields). Rebuild RankedVision via
		// vision layer helper.
		if s.opts.Vision != nil {
			if vb := cfg.Settings.VisionBridge; vb != nil {
				var local *vision.LocalVision
				if vb.Local != nil {
					local = &vision.LocalVision{BaseURL: vb.Local.BaseURL, Model: vb.Local.Model}
				}
				s.opts.Vision.UpdateSettings(vb.Enabled, vb.Engine, vb.Effort, string(vb.Provider), vb.VisionModel, local)
				if s.opts.Registry != nil {
					cap := s.opts.Vision.Capability
					s.opts.Vision.RankedVision = vision.RankedVisionFor(s.opts.Registry, cap, vb.Provider, vb.VisionModel)
				}
			} else {
				s.opts.Vision.UpdateSettings(false, "", "", "", "", nil)
			}
		}
		s.rebuildWebhook(cfg)
		// Global VPN: update docker factory and async reconcile.
		if s.opts.DockerVPN != nil {
			s.opts.DockerVPN.SetGlobalVPN(cfg.Settings.GlobalVPN)
			go func() {
				var refs []vpn.VPNAccountRef
				for _, a := range s.opts.Registry.List() {
					refs = append(refs, vpn.VPNAccountRef{
						ID: a.ID, Name: a.Name, Provider: a.Provider,
						VPN: a.VPN, Enabled: a.Enabled, State: string(a.State),
					})
				}
				_ = s.opts.DockerVPN.SyncAccounts(refs)
			}()
		}
		if s.opts.OnSettingsChanged != nil {
			te := cfg.Settings.TrayEnabled
			s.opts.OnSettingsChanged(te)
		}
		s.publish(proxy.EventConfigChanged, "", "settings updated")
		writeJSON(w, http.StatusOK, redactSecretSettings(cfg.Settings))
	default:
		w.Header().Set("Allow", "GET, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleRequests implements GET /api/requests?n=…
func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	n := 50
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": s.recentRequests(n)})
}

// handleRequestItem implements the M2 replay endpoints on
// /api/requests/{id}:
//
//	GET  /api/requests/{id}/body    → the captured request JSON
//	POST /api/requests/{id}/replay  → re-forwards the captured body
func (s *Server) handleRequestItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/requests/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, r)
		return
	}
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "body":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRequestBody(w, id)
	case "response":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRequestResponse(w, id)
	case "replay":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleReplayRequest(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

// handleRequestBody serves the captured request JSON for a record id (M2).
// 404 when the body was never captured (captureBodies off at request time or
// pruned from the ring).
func (s *Server) handleRequestBody(w http.ResponseWriter, id string) {
	if s.opts.Store == nil {
		http.NotFound(w, nil)
		return
	}
	body, ok := s.opts.Store.GetBody(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "request body not captured (is captureBodies enabled?)",
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body.RequestJSON)
}

// handleRequestResponse serves the captured response for a request id (Inspect
// view). 404 when response capture was off at request time or the ring
// evicted/truncated it.
func (s *Server) handleRequestResponse(w http.ResponseWriter, id string) {
	if s.opts.Proxy == nil || s.opts.Proxy.Responses == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "response not captured (is captureResponses enabled?)",
		})
		return
	}
	resp, ok := s.opts.Proxy.Responses.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "response not captured (is captureResponses enabled?)",
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleReplayRequest replays a captured request (M2): the body is re-forwarded
// through the normal proxy path, producing a NEW RequestRecord with
// ReplayID=<original id> (recorded in requests.log + published on the bus).
// The response mirrors what the replay produced: status, model, latency, id.
func (s *Server) handleReplayRequest(w http.ResponseWriter, r *http.Request, id string) {
	if s.opts.Store == nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "store unavailable"})
		return
	}
	body, ok := s.opts.Store.GetBody(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error": "request body not captured (is captureBodies enabled?)",
		})
		return
	}
	// The proxy server lives in opts.Proxy (wired in goproxyd); fall back to
	// a direct store-level replay when unavailable.
	if s.opts.Proxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "proxy not wired"})
		return
	}
	rec, err := s.opts.Proxy.ReplayRequest(body)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        rec.Status >= 200 && rec.Status < 400,
		"id":        rec.ID,
		"replayId":  rec.ReplayID,
		"status":    rec.Status,
		"model":     rec.Model,
		"latencyMs": rec.LatencyMS,
		"accountId": rec.AccountID,
	})
}

// userView is the admin wire shape of one user. The token is only present on
// create/regenerate responses (the plaintext is shown exactly once).
type userView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"createdAt"`
	LastSeen  time.Time `json:"lastSeen,omitempty"`
	Token     string    `json:"token,omitempty"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	MonthlyBudget float64 `json:"monthlyBudget"`
	// RPM is the user's requests-per-minute cap (0 = unlimited).
	RPM int `json:"rpm"`
	// TPM is the user's tokens-per-minute cap (0 = unlimited).
	TPM int `json:"tpm"`
	// AllowedModels restricts the user to these models (empty = all allowed).
	AllowedModels []string `json:"allowedModels,omitempty"`
	// DeniedModels blocks these models regardless of AllowedModels.
	DeniedModels []string `json:"deniedModels,omitempty"`
}

func (s *Server) userView(u users.User, withToken string) userView {
	v := userView{
		ID: u.ID, Name: u.Name, Enabled: u.Enabled,
		CreatedAt: u.CreatedAt, LastSeen: u.LastSeen,
		MonthlyBudget: u.MonthlyBudget,
		RPM:           u.RPM,
		TPM:           u.TPM,
		AllowedModels: append([]string(nil), u.AllowedModels...),
		DeniedModels:  append([]string(nil), u.DeniedModels...),
	}
	if withToken != "" {
		v.Token = withToken
	}
	return v
}

// handleUsers implements GET (list) / POST (create).
func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if s.opts.Users == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "user management disabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		list := s.opts.Users.List()
		out := make([]userView, 0, len(list))
		for _, u := range list {
			out = append(out, s.userView(u, ""))
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": out})
	case http.MethodPost:
		var body struct {
			Name          string    `json:"name"`
			Enabled       *bool     `json:"enabled"`
			MonthlyBudget *float64  `json:"monthlyBudget"`
			RPM           *int      `json:"rpm"`
			TPM           *int      `json:"tpm"`
			AllowedModels *[]string `json:"allowedModels"`
			DeniedModels  *[]string `json:"deniedModels"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		enabled := true
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		budget := 0.0
		if body.MonthlyBudget != nil && *body.MonthlyBudget > 0 {
			budget = *body.MonthlyBudget
		}
		rpm, tpm := 0, 0
		if body.RPM != nil {
			rpm = *body.RPM
		}
		if body.TPM != nil {
			tpm = *body.TPM
		}
		u, token, err := s.opts.Users.Create(body.Name, enabled, budget, rpm, tpm, body.AllowedModels, body.DeniedModels)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, u.ID, "user created")
		writeJSON(w, http.StatusCreated, s.userView(u, token))
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleUserItem implements GET /api/users/{id}, PATCH, DELETE, and
// POST /api/users/{id}/regenerate-token.
func (s *Server) handleUserItem(w http.ResponseWriter, r *http.Request) {
	if s.opts.Users == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "user management disabled"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/users/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "regenerate-token" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		token, err := s.opts.Users.RegenerateToken(id)
		if err != nil {
			if errors.Is(err, users.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, id, "user token regenerated")
		u, _ := s.opts.Users.Get(id)
		writeJSON(w, http.StatusOK, s.userView(u, token))
		return
	}
	switch r.Method {
	case http.MethodGet:
		u, ok := s.opts.Users.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, s.userView(u, ""))
	case http.MethodPatch, http.MethodPut:
		var body struct {
			Name          *string   `json:"name"`
			Enabled       *bool     `json:"enabled"`
			MonthlyBudget *float64  `json:"monthlyBudget"`
			RPM           *int      `json:"rpm"`
			TPM           *int      `json:"tpm"`
			AllowedModels *[]string `json:"allowedModels"`
			DeniedModels  *[]string `json:"deniedModels"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		u, err := s.opts.Users.Update(id, body.Name, body.Enabled, body.MonthlyBudget, body.RPM, body.TPM, body.AllowedModels, body.DeniedModels)
		if err != nil {
			if errors.Is(err, users.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, id, "user updated")
		writeJSON(w, http.StatusOK, s.userView(u, ""))
	case http.MethodDelete:
		if err := s.opts.Users.Delete(id); err != nil {
			if errors.Is(err, users.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		s.publish(proxy.EventConfigChanged, id, "user deleted")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// maxStatsHours caps every hours/minutes window (400 days): larger values
// would overflow time.Duration and produce absurd bucket lists.
const maxStatsHours = 24 * 400

// clampedQueryInt parses a window query value. Values above max, negative
// values and values overflowing int (ErrRange) all clamp to max; a value that
// is not a number at all returns ok=false (the caller's default applies).
func clampedQueryInt(raw string, max int) (int, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return max, true
		}
		return 0, false
	}
	if n < 0 || n > max {
		return max, true
	}
	return n, true
}

// statsSince is the window start for a stats query: `?minutes=N` (N > 0)
// when given, else `?hours=N` (default 24h). Zero time = all history.
func statsSince(q url.Values, now time.Time) time.Time {
	if v := q.Get("minutes"); v != "" {
		if parsed, ok := clampedQueryInt(v, maxStatsHours*60); ok && parsed > 0 {
			return now.Add(-time.Duration(parsed) * time.Minute)
		}
	}
	hours := 24
	if v := q.Get("hours"); v != "" {
		if parsed, ok := clampedQueryInt(v, maxStatsHours); ok {
			hours = parsed
		}
	}
	if hours == 0 {
		return time.Time{}
	}
	return now.Add(-time.Duration(hours) * time.Hour)
}

// handleStats implements GET /api/stats — aggregated content-free usage
// derived from the request log. `?minutes=N` (when > 0) or `?hours=N`
// filters the window (default 24h; 0 = all history).
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	since := statsSince(r.URL.Query(), time.Now())
	recs := s.recentRequests(0)
	stats := store.BuildStatsQuery(recs, store.StatsQuery{Since: since, UserID: r.URL.Query().Get("userId"), Cost: s.statsCost()})
	s.nameSessions(stats)
	// Overlay each user's monthly budget from the users registry (BuildStats
	// only sees request records).
	if s.opts.Users != nil {
		for id, us := range stats.PerUser {
			if u, ok := s.opts.Users.Get(id); ok {
				us.MonthlyBudget = u.MonthlyBudget
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stats": stats})
}

// handleStatsTimeseries implements GET /api/stats/timeseries — per-user token
// usage over time, filterable by user and model.
//
//	?userId=u1&model=deepseek-v4-flash&hours=24&bucket=5m
//
// hours=0 means all history; bucket accepts Go durations (e.g. "5m", "1h",
// default 1h).
func (s *Server) handleStatsTimeseries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	userID := q.Get("userId")
	model := q.Get("model")
	hours := 24
	if v := q.Get("hours"); v != "" {
		if parsed, ok := clampedQueryInt(v, maxStatsHours); ok {
			hours = parsed
		}
	}
	var since time.Time
	if hours > 0 {
		since = time.Now().Add(-time.Duration(hours) * time.Hour)
	}
	bucket := time.Hour
	if v := q.Get("bucket"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			bucket = d
		}
	}
	recs := s.recentRequests(0)
	ts := store.BuildUserTimeSeries(recs, since, userID, model, bucket)
	writeJSON(w, http.StatusOK, map[string]any{"timeseries": ts})
}

// handleRecheck implements POST /api/actions/recheck (force poll all now).
func (s *Server) handleRecheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.Poller != nil {
		s.opts.Poller.TriggerAll()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scheduled": true})
}

// handleRefreshModels implements POST /api/actions/refresh-models: it forces
// the upstream model catalog to re-fetch immediately (Section 5.1 on-demand
// refresh) and returns the refreshed catalog plus its protocol map. A
// "models.refreshed" event is published so SSE clients resync.
func (s *Server) handleRefreshModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// The Open-Design catalog is cached for an hour; the refresh action must
	// not leave it stale.
	s.openDesignModelsCached(true)
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	models, err := s.opts.Client.ModelsForce(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	ids := make([]string, 0, len(models))
	protocols := make(map[string]string, len(models))
	for _, m := range models {
		ids = append(ids, m.ID)
		protocols[m.ID] = string(config.ProtocolForModel(m.ID))
	}
	s.publish(proxy.EventModelsRefreshed, "", fmt.Sprintf("catalog refreshed: %d models", len(ids)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(ids), "models": ids, "modelProtocols": protocols})
}

// handleRefreshCatalog implements POST /api/actions/refresh-catalog: it forces
// the docs page (opencode.ai/docs/go) to be re-fetched immediately and returns
// the refreshed catalog with tiers. On fetch failure the previous catalog is
// kept and a 502 is returned (the /api/state endpoint always keeps serving the
// cached/flat fallback).
func (s *Server) handleRefreshCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	docs, err := s.opts.Client.ForceGoDocs(ctx)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.publish(proxy.EventModelsRefreshed, "", fmt.Sprintf("docs catalog refreshed: %d models", len(docs.Models)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "count": len(docs.Models)})
}

// handlePause / handleResume implement the routing kill-switch.
func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	s.pause(w, r, true)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.pause(w, r, false)
}

func (s *Server) pause(w http.ResponseWriter, r *http.Request, paused bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.opts.Router.SetPaused(paused)
	msg := "routing paused"
	if !paused {
		msg = "routing resumed"
	}
	s.publish(proxy.EventRouteChanged, "", msg)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": paused})
}

// handleAgingPurge implements POST /api/actions/aging/purge — report-first
// purge of retained tool-result originals (TOOL_RESULT_AGING_REQUIREMENTS.md
// §3.8). Without ?yes=1 it only counts; with it, matching .result files are
// deleted. 400 when retention is disabled (no aging State wired).
func (s *Server) handleAgingPurge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.opts.Aging == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "retention is disabled (set toolResultAging.retentionTTLDays > 0)",
		})
		return
	}
	dryRun := r.URL.Query().Get("yes") != "1"
	purged, bytes, err := s.opts.Aging.Purge(dryRun)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "dryRun": dryRun, "purged": purged, "bytes": bytes,
	})
}

// --- backup / export / import ---

// exportConfigView is the sanitized on-disk config shape shipped by
// GET /api/export/config. Account keys are omitted unless the caller passed
// ?keys=1 (a round-trip via POST /api/import/config needs them — the import
// rejects accounts with empty keys). User token hashes are never exported.
type exportConfigView struct {
	Version      int                  `json:"version"`
	Accounts     []config.Account     `json:"accounts"`
	Users        []exportUserView     `json:"users,omitempty"`
	Routing      []config.RoutingRule `json:"routing"`
	Settings     config.Settings      `json:"settings"`
	Prices       config.PriceTable    `json:"prices"`
	Exported     time.Time            `json:"exportedAt"`
	KeysIncluded bool                 `json:"keysIncluded"`
}

// exportUserView is the user shape for export: everything except the token
// hash (which is `json:"-"` on users.User but serializable on config.User).
type exportUserView struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Enabled       bool     `json:"enabled"`
	CreatedAt     string   `json:"createdAt,omitempty"`
	MonthlyBudget float64  `json:"monthlyBudget,omitempty"`
	RPM           int      `json:"rpm,omitempty"`
	TPM           int      `json:"tpm,omitempty"`
	AllowedModels []string `json:"allowedModels,omitempty"`
	DeniedModels  []string `json:"deniedModels,omitempty"`
}

// handleExportConfig implements GET /api/export/config?keys=0|1: downloads the
// current config as a sanitized JSON document. Account keys are omitted by
// default (a full round-trip needs ?keys=1 — the import rejects empty keys);
// user token hashes are never exported.
func (s *Server) handleExportConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	includeKeys := r.URL.Query().Get("keys") == "1"
	cfg := s.opts.Live.Get()

	view := exportConfigView{
		Version:      cfg.Version,
		Routing:      cfg.Routing,
		Settings:     redactSecretSettings(cfg.Settings),
		Prices:       cfg.Prices,
		Exported:     time.Now().UTC(),
		KeysIncluded: includeKeys,
	}
	if len(view.Prices) == 0 {
		view.Prices = config.DefaultPriceTable()
	}
	for _, a := range cfg.Accounts {
		ac := config.Account{ID: a.ID, Name: a.Name, Enabled: a.Enabled, Provider: a.Provider}
		if includeKeys {
			ac.Key = a.Key
			ac.ControlKey = a.ControlKey
		}
		view.Accounts = append(view.Accounts, ac)
	}
	for _, u := range cfg.Users {
		view.Users = append(view.Users, exportUserView{
			ID: u.ID, Name: u.Name, Enabled: u.Enabled, CreatedAt: u.CreatedAt,
			MonthlyBudget: u.MonthlyBudget, RPM: u.RPM, TPM: u.TPM,
			AllowedModels: append([]string(nil), u.AllowedModels...),
			DeniedModels:  append([]string(nil), u.DeniedModels...),
		})
	}

	body, err := json.MarshalIndent(view, "", "  ")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="goproxy-config.json"`)
	_, _ = w.Write(body)
}

// handleImportConfig implements POST /api/import/config: it accepts a sanitized
// config JSON body (as exported by GET /api/export/config), validates it via
// config.Validate(), swaps it into the live config, persists it to disk and
// rebuilds the router + registries. Accounts with empty keys are rejected (an
// export without ?keys=1 cannot round-trip — keys are required for routing).
func (s *Server) handleImportConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Accept both a bare config document and the export wrapper: extra fields
	// (`exportedAt`/`keysIncluded`) are ignored by json.Unmarshal into
	// config.Config. Bound the body (import can be large with many accounts,
	// but never unbounded).
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 10<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "read body: " + err.Error()})
		return
	}
	defer r.Body.Close()
	incoming := &config.Config{}
	if err := json.Unmarshal(body, incoming); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid config JSON: " + err.Error()})
		return
	}
	// Normalize first (mirrors config.Load): fills defaults, clamps settings,
	// dedupes ids and drops users without a token hash — a sanitized export
	// deliberately omits token hashes, so those users cannot round-trip and
	// are dropped rather than rejected.
	incoming.Normalize()
	// The sanitized export omits adminAuth — never let an import reset the
	// web UI login: keep the current credentials unless the incoming document
	// explicitly provides new ones.
	// Device API tokens are never exported, so a document without them keeps
	// the current ones (an import must not lock out the phone app).
	if incoming.APITokens == nil {
		incoming.APITokens = s.opts.Live.Get().APITokens
	}
	if incoming.AdminAuth == nil {
		incoming.AdminAuth = s.opts.Live.Get().AdminAuth
	}
	if err := incoming.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid config: " + err.Error()})
		return
	}
	// Runtime-only wiring is never persisted, so an imported document cannot
	// carry it. Preserve it across the swap (otherwise an import silently
	// disconnects Open-Design).
	if cur := s.opts.Live.Get(); cur != nil {
		incoming.OpenDesignUpstream = cur.OpenDesignUpstream
		incoming.OpenDesignAPIKey = cur.OpenDesignAPIKey
		incoming.OpenDesignControlUpstream = cur.OpenDesignControlUpstream
		incoming.OpenDesignControlKey = cur.OpenDesignControlKey
	}
	for _, a := range incoming.Accounts {
		if strings.TrimSpace(a.Key) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("invalid config: account %q has empty key (export with ?keys=1 for a full round-trip)", a.ID)})
			return
		}
	}

	cfg, err := s.opts.Live.Update(func(c *config.Config) error {
		*c = *incoming
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	// Re-apply to the registries so routing/keys/usage state match the new
	// config (mirrors goproxyd startup wiring).
	s.opts.Registry.ApplyConfig(cfg)
	if s.opts.Users != nil {
		s.opts.Users.ApplyConfig(cfg)
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
	s.opts.Router.RebuildFull(s.opts.Registry, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
	s.opts.Router.SetCrossProviderFailover(cfg.Settings.CrossProviderFailoverOn())
	s.rebuildWebhook(cfg)
	s.publish(proxy.EventConfigChanged, "", "config imported")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": len(cfg.Accounts), "users": len(cfg.Users)})
}

// handleExportRequests implements GET /api/export/requests?n=N: downloads the
// request log as JSONL (newest first, matching GET /api/requests). n=0 (the
// default) means all records, capped at 10000.
func (s *Server) handleExportRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := 10000
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	recs := s.recentRequests(n)
	if s.opts.Store == nil || s.opts.Store.Log == nil {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Disposition", `attachment; filename="goproxy-requests.jsonl"`)
		_, _ = w.Write([]byte(""))
		return
	}
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	for _, rec := range recs {
		_ = enc.Encode(rec)
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Disposition", `attachment; filename="goproxy-requests.jsonl"`)
	_, _ = w.Write([]byte(sb.String()))
}

// handleExportBodies implements GET /api/export/bodies?n=N: downloads the
// captured request-body log as JSONL (newest first). n=0 (the default) means
// all records, capped at 10000. Bodies are only present when captureBodies
// was enabled at request time.
func (s *Server) handleExportBodies(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := 10000
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Content-Disposition", `attachment; filename="goproxy-bodies.jsonl"`)
	if s.opts.Store == nil || s.opts.Store.Bodies == nil {
		_, _ = w.Write([]byte(""))
		return
	}
	lines, err := s.opts.Store.Bodies.RecentRaw(n)
	if err != nil {
		_, _ = w.Write([]byte(""))
		return
	}
	enc := json.NewEncoder(w)
	for _, ln := range lines {
		_ = enc.Encode(ln)
	}
}

// handleExportStats implements GET /api/export/stats.json: the full content-free
// stats snapshot as JSON (the same computation as GET /api/stats, all history).
func (s *Server) handleExportStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	recs := s.recentRequests(0)
	stats := store.BuildStats(recs, time.Time{})
	if s.opts.Users != nil {
		for id, us := range stats.PerUser {
			if u, ok := s.opts.Users.Get(id); ok {
				us.MonthlyBudget = u.MonthlyBudget
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"stats": stats})
}

// --- helpers ---

func (s *Server) persistConfig() error {
	if s.opts.Save == nil {
		return nil
	}
	return s.opts.Save()
}

func (s *Server) publish(eventType, accountID, msg string) {
	if s.opts.Bus == nil {
		return
	}
	s.opts.Bus.Publish(proxy.Event{
		Type: eventType, AccountID: accountID, Message: msg,
	})
}

// vpnStatus returns the VPN status map for /api/state. Docker factory entries
// (account-keyed, with proxyUrl/proxyPort/containerId) take precedence; legacy
// NetNS provider entries are merged underneath. GetStatus() already reflects
// docker liveness (exited → connected:false), so no extra inspect here.
// Egress IPs are probed async only when container is actually running.
func (s *Server) vpnStatus() map[string]any {
	hasDocker := s.opts.DockerVPN != nil
	hasNetNS := s.opts.VPN != nil
	if !hasDocker && !hasNetNS {
		return nil
	}
	out := make(map[string]any)
	if hasNetNS {
		for k, v := range s.opts.VPN.GetStatus() {
			if v.Connected && v.EgressIP == "" {
				key := k
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
					defer cancel()
					_ = s.opts.VPN.EgressIPForAccount(ctx, key)
				}()
			}
			out[k] = v
		}
	}
	if hasDocker {
		for k, v := range s.opts.DockerVPN.GetStatus() {
			// Docker liveness is already reflected in GetStatus(). Only probe
			// egress when actually Connected and tun0 up; otherwise we'd cache
			// host IP on a half-ready container.
			// Fix stale host-IP cache: when egress equals host IP (tun not yet up at cache time), re-probe.
			if v.Connected && (v.EgressIP == "" || v.EgressIP == hostEgressForFix()) {
				key := k
				need := v.EgressIP == ""
				if v.EgressIP == hostEgressForFix() && v.EgressIP != "" {
					need = true
				}
				if need {
					if _, ok := s.opts.DockerVPN.ProxyURLForAccount(key); ok {
						go func() {
							ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
							defer cancel()
							// Retry a few times until tun0 ready; ignore "tun0 not ready" errors.
							for i := 0; i < 4; i++ {
								if _, err := s.opts.DockerVPN.EgressIP(ctx, key); err == nil {
									break
								}
								select {
								case <-ctx.Done():
									return
								case <-time.After(2 * time.Second):
								}
							}
						}()
					}
				}
			}
			out[k] = v
		}
	}
	return out
}

// handleVPNStatus implements GET /api/vpn/status (per-provider NetNS VPN).
func (s *Server) handleVPNStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"vpn": s.vpnStatus()})
}

// rebuildWebhook stops the current webhook notifier and creates a new one
// from the (already normalized) live settings. Config imports swap the whole
// config — the same path keeps the notifier consistent with what was
// persisted.
func (s *Server) rebuildWebhook(cfg *config.Config) {
	// Serialize concurrent rebuilds (settings PUT vs config import) so a
	// Stop/new-notifier swap never races.
	s.webhookMu.Lock()
	defer s.webhookMu.Unlock()
	if s.opts.WebhookNotifier != nil {
		s.opts.WebhookNotifier.Stop()
	}
	s.opts.WebhookNotifier = notify.New(
		s.opts.Bus,
		cfg.Settings.WebhookURL,
		cfg.Settings.WebhookSecret,
		cfg.Settings.WebhookEventsResolved(),
		s.log,
	)
}

func decodeJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	// Bound the body (defense against multi-GB allocations); import uses its
	// own larger limit.
	r.Body = http.MaxBytesReader(nil, r.Body, 4<<20)
	dec := json.NewDecoder(r.Body)
	return dec.Decode(v)
}

// hostEgressForFix returns the cached host egress IP for stale-cache detection.
// We fetch once at startup; if fetch fails, empty string means no filtering.
var hostEgressOnce sync.Once
var hostEgressIP string

func hostEgressForFix() string {
	hostEgressOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, 64)
		n, _ := resp.Body.Read(buf)
		if ip := strings.TrimSpace(string(buf[:n])); ip != "" {
			hostEgressIP = ip
		}
	})
	return hostEgressIP
}

// redactSecretSettings returns a copy of the settings with shared secrets
// blanked — the admin API never returns proxyToken/webhookSecret in
// plaintext. PUTs with an empty value keep the stored secret.
func redactSecretSettings(s config.Settings) config.Settings {
	s.ProxyToken = ""
	s.WebhookSecret = ""
	if s.GlobalVPN != nil {
		// Return a copy with AuthPass blanked; AuthUser stays for display.
		cp := *s.GlobalVPN
		cp.AuthPass = ""
		s.GlobalVPN = &cp
	}
	return s
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// randID returns a crypto/rand-backed hex id for entities created via the
// admin API (provider groups). Falls back to a time-based id on rand failure.
func randID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
