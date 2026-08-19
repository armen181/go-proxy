// Command goproxyd is the GoProxy core daemon: it runs the loopback proxy
// (127.0.0.1:4880 by default; the bind IP is configurable via
// settings.proxyBind — 0.0.0.0/:: for LAN access) that opencode points at,
// the quota poller, and the admin REST/SSE API (127.0.0.1:4881, loopback
// only) for the desktop app.
//
// Flags:
//
//	--config              path to the config file (default ~/.config/goproxy/config.json)
//	--password            config decryption password (empty = plaintext dev mode)
//	--data-dir            directory for state.json and requests.log
//	--admin-token         session token for the admin API; if omitted, the first
//	                      line of stdin is read (Flutter sidecar handoff)
//	--upstream            upstream Zen base URL (default https://opencode.ai/zen/go)
//	--commandcode-upstream  Command Code gateway base URL (default https://api.commandcode.ai)
//
// Keys and request bodies are never logged.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/admin"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/vision"
	"github.com/goproxy/goproxy-core/internal/web"
)

// Version is stamped at build time.
var Version = "dev"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(os.Stderr)
	if err := run(); err != nil {
		log.Fatalf("goproxyd: %v", err)
	}
}

func run() error {
	fs := flag.NewFlagSet("goproxyd", flag.ContinueOnError)
	var (
		configPath          = fs.String("config", "", "config file path (default ~/.config/goproxy/config.json)")
		password            = fs.String("password", "", "config decryption password (empty = plaintext dev mode)")
		dataDir             = fs.String("data-dir", "", "data dir for state.json + requests.log (default = config dir)")
		adminToken          = fs.String("admin-token", "", "admin API session token (default: read first line of stdin)")
		upstreamBase        = fs.String("upstream", upstream.DefaultBaseURL, "upstream Zen base URL")
		commandcodeUpstream = fs.String("commandcode-upstream", upstream.CommandBaseURL, "Command Code gateway base URL")
	)
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	defDir := filepath.Join(home, ".config", "goproxy")
	if *configPath == "" {
		*configPath = filepath.Join(defDir, "config.json")
	}
	if *dataDir == "" {
		*dataDir = filepath.Dir(*configPath)
	}

	// Config: load or create.
	cfg, created, err := config.LoadOrCreate(*configPath, *password)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if created {
		log.Printf("created default config at %s", *configPath)
	}

	// Admin token: flag, else first line of stdin (sidecar handoff).
	token := *adminToken
	if token == "" {
		token, err = readTokenFromStdin()
		if err != nil {
			return err
		}
	}
	if token == "" {
		return fmt.Errorf("no --admin-token provided and stdin is a terminal; pass --admin-token or pipe it via stdin")
	}

	// --- wiring ---
	client := upstream.New(*upstreamBase)
	commandClient := upstream.NewCommandClient(*commandcodeUpstream)
	live := config.NewLiveConfig(cfg)
	st, err := store.New(*dataDir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer st.Close()
	// Apply the configured bodies ring cap (M2; settings.ReplayMaxBodiesMB).
	if err := st.SetBodiesMax(cfg.Settings.ReplayMaxBodiesMB); err != nil {
		return fmt.Errorf("store bodies cap: %w", err)
	}

	reg := accounts.NewRegistry(client, commandClient)
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
		// Persist the non-secret snapshot on every registry mutation (quota
		// polls, cooldown marks, CRUD) so the tray is correct even before the
		// next poll.
		saveState(st, reg, rtr)
	})

	// Restore last-known state so the dashboard is correct before first poll.
	if snap, err := st.LoadState(); err == nil {
		restore := make([]accounts.SnapshotAccount, 0, len(snap.Accounts))
		for _, a := range snap.Accounts {
			restore = append(restore, accounts.SnapshotAccount{
				ID: a.ID, Name: a.Name, Enabled: a.Enabled, Provider: a.Provider,
				State: a.State, Quota: a.Quota, CooldownUntil: a.CooldownUntil, Invalid: a.Invalid,
				NoApiAccess: a.NoApiAccess,
			})
		}
		reg.RestoreState(restore)
	}

	bus := proxy.NewEventBus()

	saveConfig := func() error {
		c := live.Get()
		c.Accounts = reg.ConfigAccounts()
		c.Users = userReg.ConfigUsers()
		if err := c.Save(*configPath, *password); err != nil {
			return err
		}
		// Registry changes also need the router rebuilt.
		rtr.Rebuild(reg, c.Routing, c.Settings.SwitchThreshold)
		return nil
	}
	userReg.SetOnChange(func() {
		// Persist users on CRUD.
		if err := saveConfig(); err != nil {
			log.Printf("goproxyd: save users: %v", err)
		}
	})

	poller := quota.NewPoller(reg, client, quota.PollerOptions{
		Interval:     time.Duration(cfg.Settings.PollIntervalSec) * time.Second,
		FastInterval: 15 * time.Second,
		FastMode:     func() bool { return bus.Subscribers() > 0 },
		CommandFetch: commandClient,
		OnQuotaUpdated: func(id string, u quota.Usage) {
			bus.Publish(proxy.Event{Type: proxy.EventQuotaUpdated, AccountID: id, State: string(reg.StateFor(id)), Message: "quota polled"})
			// Persist the snapshot after every successful poll (not just on
			// state transitions) so the tray/dashboard survives restarts with
			// fresh data.
			saveState(st, reg, rtr)
		},
		OnStateChange: func(id string, prev, next quota.State) {
			bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: id, PrevState: string(prev), State: string(next)})
		},
		OnError: func(id string, err error) {
			log.Printf("quota poll failed for account %s: %v", id, err)
		},
	})
	poller.Start()
	defer poller.Stop()

	// Proxy server.
	// Vision bridge (VISION_BRIDGE_REQUIREMENTS.md): reads images for
	// text-only models when enabled. Capability comes from the Command Code
	// catalog (Vision flags); auto-engine selection picks the cheapest
	// vision-capable enabled account. Nil-safe — disabled = strip behavior.
	var visionBridge *vision.Bridge
	if vb := cfg.Settings.VisionBridge; vb != nil && vb.Enabled {
		visionBridge = vision.NewBridge(vision.Options{
			Enabled:  vb.Enabled,
			Engine:   vb.Engine,
			Effort:   vb.Effort,
			Local:    vb.Local,
			Client:   client,
			Command:  commandClient,
			Accounts: reg,
			VisionCapable: func(bare string) bool {
				for _, e := range commandClient.CommandCatalog() {
					if e.Vision && upstream.NormalizeModelName(e.Slug) == upstream.NormalizeModelName(bare) {
						return true
					}
				}
				return false
			},
		})
	}
	// Tool-result aging retention store (TOOL_RESULT_AGING_REQUIREMENTS.md
	// §3.6): when retentionTTLDays > 0, original bytes of aged results are
	// parked under <data-dir>/retained-tool-results/ (0700, files 0600, one
	// per distinct sha256). Default (0 / absent) = receipts only — the state
	// is nil and the aging hook runs with zero disk I/O.
	var agingState *aging.State
	if cfg.Settings.ToolResultAging != nil && cfg.Settings.ToolResultAging.RetentionTTLDays > 0 {
		agingState = aging.NewState(filepath.Join(*dataDir, "retained-tool-results"), cfg.Settings.ToolResultAging.RetentionTTLDays)
	}

	proxySrv := proxy.New(proxy.Options{
		Accounts: reg,
		Router:   rtr,
		Client:   client,
		Command:  commandClient,
		Users:    userReg,
		Store:    st,
		Bus:      bus,
		Live:     live.Get,
		Poller:   poller,
		Vision:   visionBridge,
		Aging:    agingState,
	})

	// Admin server.
	// Cache-bust the embedded web assets with the build version so a rebuilt
	// binary invalidates the browser's cached styles/scripts.
	web.Version = Version
	adminSrv := admin.New(admin.Options{
		Token:    token,
		Registry: reg,
		Router:   rtr,
		Client:   client,
		Command:  commandClient,
		Users:    userReg,
		Store:    st,
		Bus:      bus,
		Poller:   poller,
		Live:     live,
		Proxy:    proxySrv,
		Save:     saveConfig,
		Version:  Version,
		// M5: initial webhook settings. The admin server owns the notifier
		// and rebuilds it on every settings PUT (config changes take effect
		// without a restart).
		WebhookURL:    cfg.Settings.WebhookURL,
		WebhookSecret: cfg.Settings.WebhookSecret,
		WebhookEvents: cfg.Settings.WebhookEventsResolved(),
		Aging:         agingState,
		Vision:        visionBridge,
		// Embedded static web UI (phase 2): served on the admin port, same
		// origin as /api (no CORS). Gzip wraps the SPA handler so static
		// assets and the index fallback are served compressed (cached per
		// path); both live in core/internal/web.
		WebUI: web.Gzip(web.Handler()),
	})

	// Listeners: the proxy binds to the configured ProxyBind (default
	// 127.0.0.1; 0.0.0.0/:: for LAN access), the admin API is loopback only.
	proxyLn, err := net.Listen("tcp", fmt.Sprintf("%s:%d", cfg.Settings.ProxyBind, cfg.Settings.ProxyPort))
	if err != nil {
		return fmt.Errorf("proxy %s:%d: %w", cfg.Settings.ProxyBind, cfg.Settings.ProxyPort, err)
	}
	adminLn, err := listenLoopback(cfg.Settings.AdminPort)
	if err != nil {
		proxyLn.Close()
		return fmt.Errorf("admin port %d: %w", cfg.Settings.AdminPort, err)
	}

	proxyHTTP := &http.Server{Handler: proxySrv.Handler()}
	adminHTTP := &http.Server{Handler: adminSrv.Handler()}

	errCh := make(chan error, 2)
	go func() { errCh <- proxyHTTP.Serve(proxyLn) }()
	go func() { errCh <- adminHTTP.Serve(adminLn) }()
	log.Printf("goproxyd %s: proxy on %s:%d, admin on 127.0.0.1:%d, accounts=%d, poll=%ds",
		Version, cfg.Settings.ProxyBind, cfg.Settings.ProxyPort, cfg.Settings.AdminPort, len(reg.List()), cfg.Settings.PollIntervalSec)

	// Graceful shutdown on SIGINT/SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	select {
	case <-ctx.Done():
		log.Printf("shutting down…")
	case err := <-errCh:
		if err != nil && !strings.Contains(err.Error(), "closed") {
			return err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = proxyHTTP.Shutdown(shutdownCtx)
	_ = adminHTTP.Shutdown(shutdownCtx)
	_ = proxyLn.Close()
	_ = adminLn.Close()
	saveState(st, reg, rtr)
	log.Printf("bye")
	return nil
}

// listenLoopback binds 127.0.0.1 (also handles 0.0.0.0 edge cases).
func listenLoopback(port int) (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
}

// readTokenFromStdin reads the first non-empty line of stdin. If stdin is a
// terminal it returns an error immediately (no token was provided).
func readTokenFromStdin() (string, error) {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeCharDevice != 0 {
		return "", nil // interactive: no token available
	}
	sc := bufio.NewScanner(os.Stdin)
	if sc.Scan() {
		return strings.TrimSpace(sc.Text()), nil
	}
	return "", sc.Err()
}

// saveState persists the non-secret snapshot after quota changes.
func saveState(st *store.Store, reg *accounts.Registry, rtr *router.Router) {
	rs := rtr.Snapshot()
	snaps := reg.SnapshotForState()
	out := store.StateSnapshot{
		Version:   1,
		Accounts:  make([]store.StateAccount, 0, len(snaps)),
		Preferred: rs.Preferred,
		Paused:    rs.Paused,
	}
	for _, s := range snaps {
		out.Accounts = append(out.Accounts, store.StateAccount{
			ID: s.ID, Name: s.Name, Enabled: s.Enabled, Provider: s.Provider,
			State: s.State, Quota: s.Quota, CooldownUntil: s.CooldownUntil, Invalid: s.Invalid,
			NoApiAccess: s.NoApiAccess,
		})
	}
	if err := st.SaveState(out); err != nil {
		log.Printf("goproxyd: save state: %v", err)
	}
}
