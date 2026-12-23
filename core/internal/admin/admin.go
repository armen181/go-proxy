// Package admin implements the loopback REST + SSE API (Section 5.6) that the
// GoProxy desktop app uses to manage accounts, routing, settings and to stream
// live events. It is token-authenticated: the token is generated at core start
// and handed to the app via stdin/env, so the app is the sole legitimate
// client.
package admin

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/guard"
	"github.com/goproxy/goproxy-core/internal/logbuf"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/mcp"
	"github.com/goproxy/goproxy-core/internal/netguard"
	"github.com/goproxy/goproxy-core/internal/notify"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/terminal"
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
	Users *users.Registry
	// Devices holds the pending opencode sign-ins (nil: sign-in disabled, the
	// sign-in routes then 503).
	Devices *console.DeviceStore
	Store   *store.Store
	Bus     *proxy.EventBus
	Poller  *quota.Poller
	// CacheWatch is the prompt-cache guard (nil: feature off; the cache
	// guard endpoints then report it disabled).
	CacheWatch *cachewatch.Watcher
	// Sessions / PeakSchedule back the Sessions page and the peak-hour
	// pause (nil: off).
	Sessions     *sessions.Registry
	PeakSchedule func() peak.Schedule
	Live         *config.LiveConfig
	// Machines is the remote PC registry (Remote PCs menu). Nil: the
	// /api/machines routes answer 503.
	Machines *machines.Service
	// OpencodeModels lists the models GoProxy offers opencode (nil: none).
	OpencodeModels func(ctx context.Context) []console.Model
	// Terminals limits and runs the browser terminals of Remote PCs (nil:
	// the terminal routes answer 503). Production: terminal.NewManager(4, 30m).
	Terminals *terminal.Manager
	// MCP is the MCP server for Remote PCs (/mcp on the proxy listener). Nil:
	// the /api/mcp routes answer 503.
	MCP *mcp.Handler
	// Proxy is the proxy server, wired so admin replays (M2) can re-forward a
	// captured body through the normal proxy path. May be nil (replay then
	// returns 503).
	Proxy *proxy.Server
	// Save persists the config (called after admin mutations).
	Save    func() error
	Version string
	// ReleaseAPI is where GET /api/about asks for the newest release ("" =
	// nowhere).
	ReleaseAPI string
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
	// OnSettingsChanged runs after a settings PUT or a config import has been
	// applied to the live config (the daemon uses it to apply low-write mode).
	OnSettingsChanged func(config.Settings)
	// PersistState writes the state snapshot at once. The owner's preferred
	// account and kill switch live only in state.json, so their changes call it
	// instead of waiting for the throttled write.
	PersistState func()
	// DaemonLog is the in-memory daemon log served by GET /api/logs (nil: no
	// lines).
	DaemonLog *logbuf.Buffer
	// DSHGatewayPerPC gives every Remote PC its own DSH gateway listener (and
	// therefore its own origin), so one PC's DSH page cannot reach another
	// PC's session. DSHGatewayBind is the address those listeners bind.
	DSHGatewayPerPC bool
	DSHGatewayBind  string
	// LiveWarnings are dynamic startup/settings warnings (plaintext config,
	// initial admin password file) shown in /api/state and the Settings card.
	LiveWarnings func() []string
	// ConfigEncrypted reports whether config.json is encrypted, and
	// EncryptConfig performs the one-click migration to an encrypted config.
	ConfigEncrypted func() bool
	EncryptConfig   func() (string, error)
	// Backup makes and restores backups, Nightly makes one every night (nil:
	// the /api/backup routes answer 503). Restart starts GoProxy anew once the
	// open requests have ended. Restored is a restore that this start finished.
	Backup   *backup.Service
	Nightly  *backup.Nightly
	Restart  func()
	Restored *backup.Restored
	// Notifications is the bell's history ring (nil: empty).
	Notifications *notify.History
	// MachineMonitor is the core-side periodic PC checker (nil: not running).
	MachineMonitor *machines.Monitor
}

// Server is the admin HTTP server.
// maxEventSubscribers caps concurrent /api/events streams.
const maxEventSubscribers = 32

type Server struct {
	opts    Options
	release release
	handler http.Handler
	log     *log.Logger
	// pageStore holds the tickets and sessions of the PCs' pages (gateway.go);
	// dshTestBackend replaces the Remote PCs in tests.
	pageOnce       sync.Once
	pageStore      *pageState
	dshTestBackend dshBackend
	// dshSignInAgainAfter is dshSignInPause (tests shorten it).
	dshSignInAgainAfter time.Duration
	// gatewayBase is the port of the DSH gateway listener (0 = none);
	// with DSHGatewayPerPC it is the first port of the per-PC range.
	gatewayBase atomic.Int32
	gatewayMu   sync.Mutex
	gateways    map[pageKey]*gatewayListener
	// sseSlots is the SSE subscriber semaphore (created on first use).
	sseOnce  sync.Once
	sseSlots chan struct{}
	// eventsEnd is closed by EndEvents.
	eventsEnd     chan struct{}
	eventsEndOnce sync.Once
	// saveErr is why the last save of the config failed (nil: it worked).
	saveErr atomic.Pointer[error]
	// audit is the history of changes (audit.go; nil without a data folder).
	audit    *auditLog
	sessions *sessionStore
	// od tracks Open-Design "Sign in for usage" flows (od_login.go).
	odOnce sync.Once
	od     *odLogins
	// odCatalog caches the Open-Design model list for /api/state (hourly).
	odCatalog openDesignCatalog
	// odCounts is GoProxy's own credit count per Open-Design window.
	odCounts  openDesignCounts
	modelUses modelUseCache
	// refresh runs the background catalog and VPN refreshes that /api/state
	// starts instead of waiting on them (at most one per key).
	refresh bgRefresh
	// metrics are the request counters of GET /api/metrics.
	metrics *requestMetrics
}

// New builds the admin server.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = log.Default()
	}
	s := &Server{opts: opts, log: opts.Logger, sessions: newSessionStore(), eventsEnd: make(chan struct{}), dshSignInAgainAfter: dshSignInPause}
	s.audit = openAudit(opts.DataDir, opts.Logger)
	if opts.Restored != nil {
		s.noteRestore(opts.Restored)
	}
	s.metrics = newRequestMetrics(s.recentRequests(1))
	s.handler = netguard.Guard(gzipJSON(s.audited(s.routes())), netguard.AllowLocal(s.allowedHosts))
	// A new opencode sign-in is announced on the event bus (SSE) so the admin
	// UI can offer to approve it.
	if s.opts.Devices != nil && s.opts.Bus != nil {
		s.opts.Devices.OnStart(func(p console.Pending) {
			s.opts.Bus.Publish(proxy.Event{
				Type:     proxy.EventOpencodeSigninPending,
				UserCode: p.UserCode,
				IP:       p.IP,
			})
		})
	}
	// PC job output and job ends are announced as machine.job (SSE).
	if s.opts.Machines != nil {
		s.opts.Machines.SetJobHook(s.publishMachineJob)
	}
	return s
}

// Handler returns the http.Handler (used by httptest and the daemon).
func (s *Server) Handler() http.Handler { return s.handler }

// gzipJSON compresses JSON API responses when the client accepts gzip. SSE
// streams, metrics text and other content types are left untouched.
func gzipJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") ||
			r.Header.Get("Upgrade") != "" {
			next.ServeHTTP(w, r)
			return
		}
		gw := &adminGzipWriter{ResponseWriter: w}
		defer func() {
			if gw.gz != nil {
				_ = gw.gz.Close()
			}
		}()
		next.ServeHTTP(gw, r)
	})
}

type adminGzipWriter struct {
	http.ResponseWriter
	wroteHeader bool
	gz          *gzip.Writer
}

func (g *adminGzipWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	if code == http.StatusOK && strings.HasPrefix(g.Header().Get("Content-Type"), "application/json") &&
		g.Header().Get("Content-Encoding") == "" {
		g.Header().Set("Content-Encoding", "gzip")
		g.Header().Add("Vary", "Accept-Encoding")
		g.Header().Del("Content-Length")
		g.gz = gzip.NewWriter(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *adminGzipWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		if g.Header().Get("Content-Type") == "" {
			g.Header().Set("Content-Type", "application/octet-stream")
		}
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

func (g *adminGzipWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *adminGzipWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := g.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (g *adminGzipWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// allowedHosts returns the live settings' extra Host/Origin names for netguard.
func (s *Server) allowedHosts() []string {
	if s.opts.Live == nil {
		return nil
	}
	return s.opts.Live.Get().Settings.AllowedHosts
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	// Web UI session auth (Phase 1): these are the only routes reachable
	// without an admin token / session.
	mux.HandleFunc("/api/auth/login", s.handleLogin)
	mux.HandleFunc("/api/auth/logout", s.handleLogout)
	mux.HandleFunc("/api/auth/session", s.handleSession)
	mux.HandleFunc("/api/auth/change-password", s.handleChangePassword)
	mux.HandleFunc("/api/auth/verify-password", s.authWeb(s.handleVerifyPassword))
	mux.HandleFunc("/api/auth/sse-ticket", s.auth(s.handleSSETicket))
	mux.HandleFunc("/api/vpn/status", s.auth(s.handleVPNStatus))
	mux.HandleFunc("/api/vpn/countries", s.auth(s.handleVPNCountries))
	mux.HandleFunc("/api/state", s.auth(s.handleState))
	mux.HandleFunc("/api/cache-guard", s.auth(s.handleCacheGuard))
	mux.HandleFunc("/api/sessions", s.auth(s.handleSessions))
	mux.HandleFunc("/api/sessions/defaults", s.auth(s.handleSessionDefaults))
	mux.HandleFunc("/api/sessions/", s.auth(s.handleSessionItem))
	mux.HandleFunc("/api/cache-guard/", s.auth(s.handleCacheGuardItem))
	mux.HandleFunc("/api/events", s.authStream(s.handleEvents))
	mux.HandleFunc("/api/events/history", s.auth(s.handleEventsHistory))
	mux.HandleFunc("/api/accounts", s.auth(s.handleAccounts))
	mux.HandleFunc("/api/accounts/", s.auth(s.handleAccountItem))
	mux.HandleFunc("/api/accounts/order", s.auth(s.handleOrder))
	mux.HandleFunc("/api/routing", s.auth(s.handleRouting))
	mux.HandleFunc("/api/routing/preview", s.auth(s.handleRoutingPreview))
	mux.HandleFunc("/api/models", s.auth(s.handleModels))
	mux.HandleFunc("/api/models/pin", s.auth(s.handleModelPin))
	mux.HandleFunc("/api/groups", s.auth(s.handleGroups))
	mux.HandleFunc("/api/groups/", s.auth(s.handleGroupItem))
	mux.HandleFunc("/api/settings", s.auth(s.handleSettings))
	mux.HandleFunc("/api/requests", s.auth(s.handleRequests))
	mux.HandleFunc("/api/requests/active", s.auth(s.handleActiveRequests))
	mux.HandleFunc("/api/requests/active/", s.auth(s.handleActiveRequestItem))
	mux.HandleFunc("/api/requests/", s.auth(s.handleRequestItem))
	mux.HandleFunc("/api/users", s.auth(s.handleUsers))
	mux.HandleFunc("/api/users/", s.auth(s.handleUserItem))
	// opencode sign-in approval. Web login or the operator token only: a
	// device (phone) token cannot list, approve, deny or revoke sign-ins.
	mux.HandleFunc("/api/opencode/signins", s.authWeb(s.handleOpencodeSignins))
	mux.HandleFunc("/api/opencode/signins/approve", s.authWeb(s.handleOpencodeApprove))
	mux.HandleFunc("/api/opencode/signins/deny", s.authWeb(s.handleOpencodeDeny))
	mux.HandleFunc("/api/opencode/connect", s.authWeb(s.handleOpencodeConnect))
	mux.HandleFunc("/api/users/{id}/console-revoke", s.authWeb(s.handleConsoleRevoke))
	// Remote PCs: reads take device tokens too; every write needs a web login.
	mux.HandleFunc("/api/machines", s.machinesRoute(s.handleMachinesList, s.handleMachineAdd))
	mux.HandleFunc("/api/machines/ssh-key", s.auth(s.handleMachinesSSHKey))
	// MCP server for Remote PCs: web login only (a device token cannot manage
	// keys or switch the server on).
	mux.HandleFunc("/api/mcp", s.authWeb(s.handleMCP))
	mux.HandleFunc("/api/mcp/history", s.authWeb(s.handleMCPHistory))
	mux.HandleFunc("/api/mcp/keys", s.authWeb(s.handleMCPKeys))
	mux.HandleFunc("/api/mcp/keys/{id}", s.authWeb(s.handleMCPKeyItem))
	mux.HandleFunc("/api/machines/update-all", s.authWeb(s.handleMachinesUpdateAll))
	mux.HandleFunc("/api/machines/{id}", s.machinesRoute(s.handleMachineGet, s.handleMachineWrite))
	mux.HandleFunc("/api/machines/{id}/hostkey", s.authWeb(s.handleMachineHostKey))
	mux.HandleFunc("/api/machines/{id}/install-key", s.authWeb(s.handleMachineInstallKey))
	mux.HandleFunc("/api/machines/{id}/check", s.authWeb(s.handleMachineCheck))
	// PC setup: jobs (install, update, connect, disconnect, web UI). Every
	// route here needs a web login or the operator token.
	mux.HandleFunc("/api/machines/{id}/actions/{action}", s.authWeb(s.handleMachineAction))
	mux.HandleFunc("/api/machines/{id}/models", s.machinesRoute(s.handleMachineModels, s.handleMachineModelsSave))
	mux.HandleFunc("/api/machines/{id}/header-timeout", s.authWeb(s.handleMachineHeaderTimeout))
	mux.HandleFunc("/api/machines/{id}/webui", s.authWeb(s.handleMachineWebUI))
	mux.HandleFunc("/api/machines/{id}/dsh", s.auth(s.handleMachineDSH))
	mux.HandleFunc("/api/machines/{id}/dsh/login", s.authWeb(s.handleMachineDSHLogin))
	mux.HandleFunc("/api/machines/{id}/dsh/open", s.authWeb(s.handleMachineDSHOpen))
	mux.HandleFunc("/api/machines/{id}/apps", s.authWeb(s.handleMachineApps))
	mux.HandleFunc("/api/machines/{id}/apps/{app}", s.authWeb(s.handleMachineApp))
	mux.HandleFunc("/api/machines/{id}/apps/{app}/open", s.authWeb(s.handleMachineAppOpen))
	mux.HandleFunc("/api/machines/{id}/webui/password", s.authWeb(s.handleMachineWebUIPassword))
	mux.HandleFunc("/api/machines/{id}/jobs/{jobId}", s.authWeb(s.handleMachineJobs))
	// Terminal: the ticket is issued after a password re-check (web login or
	// operator token). The websocket takes only the one-time ticket.
	mux.HandleFunc("/api/machines/{id}/terminal-ticket", s.authWeb(s.handleTerminalTicket))
	mux.HandleFunc("/api/machines/{id}/terminal", s.handleTerminal)
	mux.HandleFunc("/api/machines/{id}/terminals/{terminal}", s.authWeb(s.handleTerminalEnd))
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
	mux.HandleFunc("/api/actions/clear-errors", s.auth(s.handleClearErrors))
	mux.HandleFunc("/api/actions/resume", s.auth(s.handleResume))
	mux.HandleFunc("/api/actions/aging/purge", s.auth(s.handleAgingPurge))
	mux.HandleFunc("/api/actions/encrypt-config", s.authWeb(s.handleEncryptConfig))
	mux.HandleFunc("/api/export/config", s.auth(s.handleExportConfig))
	// Importing replaces accounts, users and the admin login: a device token
	// must not be able to plant its own.
	mux.HandleFunc("/api/import/config", s.authWeb(s.handleImportConfig))
	mux.HandleFunc("/api/backup", s.backupRoute(http.MethodGet, s.handleBackup))
	mux.HandleFunc("/api/backup/create", s.backupRoute(http.MethodPost, s.handleBackupCreate))
	mux.HandleFunc("/api/backup/check", s.backupRoute(http.MethodPost, s.handleBackupCheck))
	mux.HandleFunc("/api/backup/restore", s.backupRoute(http.MethodPost, s.handleBackupRestore))
	mux.HandleFunc("/api/backup/nightly", s.backupRoute(http.MethodPut, s.handleBackupNightly))
	mux.HandleFunc("/api/export/requests", s.auth(s.handleExportRequests))
	mux.HandleFunc("/api/export/bodies", s.auth(s.handleExportBodies))
	mux.HandleFunc("/api/export/stats.json", s.auth(s.handleExportStats))
	mux.HandleFunc("/api/metrics", s.auth(s.handleMetrics))
	mux.HandleFunc("/api/logs", s.authWeb(s.handleLogs))
	mux.HandleFunc("/api/audit", s.auth(s.handleAudit))
	mux.HandleFunc("/api/selfcheck", s.auth(s.handleSelfCheck))
	mux.HandleFunc("/api/about", s.auth(s.handleAbout))
	mux.HandleFunc("/api/actions/fix-permissions", s.authWeb(s.handleFixPermissions))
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
			next(w, withCaller(r, callerOperator))
			return
		}
		if info, ok := s.sessions.lookup(tok); ok {
			if info.mustChange {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "password change required"})
				return
			}
			next(w, withCaller(r, callerSession))
			return
		}
		// Device tokens (phone app) make changes like a session, except on the
		// authWeb routes. One created read-only gets reads and the SSE ticket
		// (a non-mutating POST that EventSource needs).
		if s.opts.Live != nil {
			if dev, ok := s.opts.Live.FindAPIToken(tok); ok {
				auditNoteOf(r).who = "phone token " + dev.Name
				read := r.Method == http.MethodGet || r.Method == http.MethodHead ||
					(r.Method == http.MethodPost && r.URL.Path == "/api/auth/sse-ticket")
				if dev.ReadOnly && !read {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "this device token is read-only; web login required"})
					return
				}
				if s.opts.Live.TouchAPIToken(dev.ID, time.Now().UTC()) {
					if err := s.persistConfig(); err != nil {
						s.log.Printf("admin: persist config: %v", err)
					}
				}
				next(w, withCaller(r, callerDevice))
				return
			}
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"type": "AuthError", "message": "Invalid admin token."},
		})
	}
}

// authWeb is auth for the routes a device token must not reach: the operator
// admin token or a web session (with the same must-change-password check).
// A device token gets 403 "web login required".
func (s *Server) authWeb(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r.Header.Get("Authorization"))
		if s.opts.Token != "" && equal(tok, s.opts.Token) {
			next(w, withCaller(r, callerOperator))
			return
		}
		if info, ok := s.sessions.lookup(tok); ok {
			if info.mustChange {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "password change required"})
				return
			}
			next(w, withCaller(r, callerSession))
			return
		}
		if s.opts.Live != nil {
			if dev, ok := s.opts.Live.FindAPIToken(tok); ok {
				auditNoteOf(r).who = "phone token " + dev.Name
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "web login required"})
				return
			}
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]any{"type": "AuthError", "message": "Invalid admin token."},
		})
	}
}

// requireKeyAccess guards responses that contain raw provider keys
// (?showKeys=1 on /api/state, ?keys=1 on /api/export/config). The operator
// token passes; a web session must have entered the admin password in the
// last terminalPasswordAge seconds; a device token is refused.
func (s *Server) requireKeyAccess(w http.ResponseWriter, r *http.Request) bool {
	tok := bearer(r.Header.Get("Authorization"))
	if s.opts.Token != "" && equal(tok, s.opts.Token) {
		auditNoteOf(r).showKeys = true
		return true
	}
	info, ok := s.sessions.lookup(tok)
	if !ok {
		if s.opts.Live != nil {
			if _, ok := s.opts.Live.MatchAPIToken(tok); ok {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "web login required"})
				return false
			}
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"type": "AuthError", "message": "Invalid admin token."}})
		return false
	}
	if info.mustChange {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "password change required"})
		return false
	}
	if !s.passwordFresh(info) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "password required"})
		return false
	}
	auditNoteOf(r).showKeys = true
	return true
}

// authStream guards GET /api/events. EventSource cannot send headers, so a
// browser opens the stream with a single-use ticket (POST /api/auth/sse-ticket)
// in ?ticket=; every other caller uses the normal auth.
func (s *Server) authStream(next http.HandlerFunc) http.HandlerFunc {
	normal := s.auth(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Has("ticket") {
			if caller, ok := s.sessions.redeemTicket(q.Get("ticket")); ok {
				next(w, withCaller(r, caller))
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

// backgroundRefreshTimeout caps one background catalog or VPN refresh.
const backgroundRefreshTimeout = 10 * time.Second

// bgRefresh starts background work for a key and refuses to start a second
// run for the same key while one is in flight.
type bgRefresh struct {
	mu      sync.Mutex
	running map[string]bool
	wg      sync.WaitGroup
}

func (b *bgRefresh) start(key string, fn func()) {
	b.mu.Lock()
	if b.running[key] {
		b.mu.Unlock()
		return
	}
	if b.running == nil {
		b.running = make(map[string]bool)
	}
	b.running[key] = true
	b.wg.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		defer func() {
			b.mu.Lock()
			delete(b.running, key)
			b.mu.Unlock()
		}()
		guard.Do("background "+key, fn)
	}()
}

// wait blocks until every background run has ended. Tests call it before
// their data folder is removed: a refresh may still be writing a catalog file
// into it.
func (b *bgRefresh) wait() { b.wg.Wait() }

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
	// self-inflicted DoS vector. The slot is taken atomically (check and take
	// in one step), so concurrent connects cannot overshoot the cap.
	s.sseOnce.Do(func() { s.sseSlots = make(chan struct{}, maxEventSubscribers) })
	select {
	case s.sseSlots <- struct{}{}:
		defer func() { <-s.sseSlots }()
	default:
		http.Error(w, "too many event subscribers", http.StatusServiceUnavailable)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	ch, cancel := s.opts.Bus.Subscribe()
	defer cancel()
	// Sign-in codes and IPs are for the web UI only; a device token never
	// receives opencode.signin.pending.
	device := callerOf(r) == callerDevice

	// A browser that takes nothing any more is let go.
	rc := http.NewResponseController(w)
	soon := func() { _ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second)) }

	// Initial full snapshot.
	state := s.buildState(false)
	soon()
	sendSSE(w, "state", state)
	flusher.Flush()

	// Keepalive ticker.
	tk := time.NewTicker(15 * time.Second)
	defer tk.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.eventsEnd:
			return
		case <-tk.C:
			soon()
			_, _ = fmt.Fprintf(w, ": keepalive\n\n")
			flusher.Flush()
		case e := <-ch:
			if device && e.Type == proxy.EventOpencodeSigninPending {
				continue
			}
			soon()
			sendSSE(w, e.Type, e)
			flusher.Flush()
		}
	}
}

// EndEvents closes all event streams, which would otherwise keep the server
// from shutting down. The web UI, the tray and the phone app connect again.
func (s *Server) EndEvents() { s.eventsEndOnce.Do(func() { close(s.eventsEnd) }) }

func sendSSE(w http.ResponseWriter, event string, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
}

func (s *Server) persistConfig() error {
	if s.opts.Save == nil {
		return nil
	}
	err := s.opts.Save()
	if err != nil {
		s.saveErr.Store(&err)
	} else {
		s.saveErr.Store(nil)
	}
	return err
}

func (s *Server) publish(eventType, accountID, msg string) {
	if s.opts.Bus == nil {
		return
	}
	s.opts.Bus.Publish(proxy.Event{
		Type: eventType, AccountID: accountID, Message: msg,
	})
}

func decodeJSON(r *http.Request, v any) error {
	defer func() { _ = r.Body.Close() }()
	// Bound the body (defense against multi-GB allocations); import uses its
	// own larger limit.
	r.Body = http.MaxBytesReader(nil, r.Body, 4<<20)
	dec := json.NewDecoder(r.Body)
	return dec.Decode(v)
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

// callerKind says how an admin request was authenticated. Handlers use it to
// keep a few settings (those that redirect traffic) to web logins.
type callerKind int

const (
	callerUnknown callerKind = iota
	callerOperator
	callerSession
	callerDevice
)

type callerKey struct{}

func withCaller(r *http.Request, k callerKind) *http.Request {
	switch k {
	case callerOperator:
		auditNoteOf(r).who = "admin token"
	case callerSession:
		auditNoteOf(r).who = "web login"
	}
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, k))
}

func callerOf(r *http.Request) callerKind {
	k, _ := r.Context().Value(callerKey{}).(callerKind)
	return k
}
