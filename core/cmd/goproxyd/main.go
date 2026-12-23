// Command goproxyd is the GoProxy core daemon: it runs the loopback proxy
// (127.0.0.1:4880 by default; the bind IP is configurable via
// settings.proxyBind — 0.0.0.0/:: for LAN access) that opencode points at,
// the quota poller, and the admin REST/SSE API (127.0.0.1:4881, loopback
// only) for the desktop app.
//
// Flags:
//
//	--config              path to the config file (default ~/.config/goproxy/config.json)
//	--password            (deprecated; visible in argv) config decryption password
//	--password-file       file holding the config password (mode 0600)
//	                      env GOPROXY_PASSWORD also works; without either the
//	                      daemon reads <data-dir>/config-password if it exists
//	--data-dir            directory for state.json and requests.log
//	--admin-token-file    file holding the admin API token (mode 0600); preferred
//	                      over --admin-token, which is visible in argv
//	--admin-token         (deprecated) session token; if omitted, the first
//	                      line of stdin is read (Flutter sidecar handoff)
//	--upstream            upstream Zen base URL (default https://opencode.ai/zen/go)
//	--commandcode-upstream  Command Code gateway base URL (default https://api.commandcode.ai)
//	--open-design-upstream  Open-Design AMR link API base URL (default https://amr-link.open-design.ai/v1)
//	--open-design-api-key-file      file holding the Open-Design API token (env OD_API_TOKEN also works; never persisted)
//	--open-design-api-key   (deprecated) Open-Design API token
//	--open-design-control-upstream  Open-Design control-plane base URL (default https://amr-api.open-design.ai)
//	--open-design-control-api-key-file  file holding the control key vela_ctrl_… (env OD_CONTROL_TOKEN also works; never persisted)
//	--open-design-control-api-key   (deprecated) Open-Design control key
//
// Keys are never logged. Request bodies are stored only when captureBodies is
// enabled; stored bodies are always redacted and kept for bodiesRetentionHours.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/admin"
	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/cachewatch"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/guard"
	"github.com/goproxy/goproxy-core/internal/logbuf"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/mcp"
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
	"github.com/goproxy/goproxy-core/internal/web"
)

// Version is stamped at build time by scripts/version.sh (-X main.Version=...).
var Version = "dev"

// daemonLog keeps the daemon log in memory (served by GET /api/logs) and
// writes it to stderr. Warnings and errors always reach stderr; in low-write
// mode the rest stays in memory.
var daemonLog = logbuf.New(logbuf.DefaultMaxBytes, os.Stderr)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(daemonLog)
	err := run()
	if errors.Is(err, errRestart) {
		err = restartSelf()
	}
	if err != nil {
		log.Fatalf("goproxyd: %v", err)
	}
}

func run() error {
	fs := flag.NewFlagSet("goproxyd", flag.ContinueOnError)
	var (
		configPath                = fs.String("config", "", "config file path (default ~/.config/goproxy/config.json)")
		password                  = fs.String("password", "", "(deprecated: visible in argv; use --password-file or GOPROXY_PASSWORD) config decryption password")
		passwordFile              = fs.String("password-file", "", "file holding the config decryption password (empty = plaintext dev mode)")
		dataDir                   = fs.String("data-dir", "", "data dir for state.json + requests.log (default = config dir)")
		adminToken                = fs.String("admin-token", "", "(deprecated: visible in argv; use --admin-token-file) admin API session token (default: read first line of stdin)")
		adminTokenFile            = fs.String("admin-token-file", "", "file holding the admin API session token (mode 0600)")
		upstreamBase              = fs.String("upstream", upstream.DefaultBaseURL, "upstream Zen base URL")
		commandcodeUpstream       = fs.String("commandcode-upstream", upstream.CommandBaseURL, "Command Code gateway base URL")
		openDesignUpstream        = fs.String("open-design-upstream", config.DefaultOpenDesignUpstream, "Open-Design AMR link API base URL")
		openDesignAPIKey          = fs.String("open-design-api-key", "", "(deprecated: visible in argv; use --open-design-api-key-file or OD_API_TOKEN) Open-Design API token")
		openDesignAPIKeyFile      = fs.String("open-design-api-key-file", "", "file holding the Open-Design API token (mode 0600)")
		openDesignControlUpstream = fs.String("open-design-control-upstream", config.DefaultOpenDesignControlUpstream, "Open-Design control-plane base URL (Coding Plan usage)")
		openDesignControlAPIKey   = fs.String("open-design-control-api-key", "", "(deprecated: visible in argv; use --open-design-control-api-key-file or OD_CONTROL_TOKEN) Open-Design control-plane key vela_ctrl_…")
		openDesignControlKeyFile  = fs.String("open-design-control-api-key-file", "", "file holding the Open-Design control key vela_ctrl_… (mode 0600)")
		memLimitFlag              = fs.String("mem-limit", "", "soft heap limit (e.g. 64MiB, 128MiB); overrides GOMEMLIMIT; SBC default 64MiB when GOPROXY_SBC=1")
		showVersion               = fs.Bool("version", false, "print the version and exit (reads no config)")
	)
	if err := fs.Parse(os.Args[1:]); err != nil {
		return err
	}
	if *showVersion {
		fmt.Printf("goproxyd %s (%s/%s, %s)\n", Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return nil
	}
	applyMemoryTuning(*memLimitFlag)

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("home dir: %w", err)
	}
	if *configPath == "" {
		*configPath = filepath.Join(home, ".config", "goproxy", "config.json")
	}
	if *dataDir == "" {
		*dataDir = filepath.Dir(*configPath)
	}

	// Secrets: file / LoadCredential / env first; the argv flags are a
	// deprecated last resort (see resolveSecret).
	configPassword, err := resolveConfigPassword(*dataDir, *password, *passwordFile)
	if err != nil {
		return err
	}
	*password = configPassword
	var configPwMu sync.RWMutex
	configPw := configPassword
	currentConfigPassword := func() string {
		configPwMu.RLock()
		defer configPwMu.RUnlock()
		return configPw
	}
	// A backup restored in the web UI is put in place now, before anything in
	// the data folder is read (the key files below are part of a backup).
	restored, err := backup.ApplyPending(*dataDir, *configPath, configPassword)
	var startWarnings []string
	var notDone *backup.NotDoneError
	switch {
	case errors.As(err, &notDone):
		log.Printf("ERROR: %v", err)
		startWarnings = append(startWarnings, err.Error()+"; restore it again in Settings, Backup")
	case err != nil:
		return err
	case restored != nil:
		log.Printf("restored the backup of %s; the replaced files are in %s", restored.Created.Local().Format(time.DateTime), filepath.Join(*dataDir, restored.Before))
	}
	odAPIKey, _, err := resolveSecret("od-api-key", *openDesignAPIKey, *openDesignAPIKeyFile, "OD_API_TOKEN")
	if err != nil {
		return err
	}
	*openDesignAPIKey = odAPIKey
	odControlKey, _, err := resolveSecret("od-control-key", *openDesignControlAPIKey, *openDesignControlKeyFile, "OD_CONTROL_TOKEN")
	if err != nil {
		return err
	}
	*openDesignControlAPIKey = odControlKey

	config.BuildVersion = Version
	// Config: load or create. Permissions first, so the config dir is 0700
	// before any secret is written into it. A failure here is a warning only.
	if err := checkDataDirPerms(*dataDir, log.Printf); err != nil {
		log.Printf("WARN data dir permissions: %v", err)
	}
	inContainer := containerMode()
	if inContainer {
		if err := seedContainerAdmin(*dataDir); err != nil {
			return err
		}
	}
	cfg, created, err := config.LoadOrCreate(*configPath, currentConfigPassword())
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if created {
		log.Printf("created default config at %s", *configPath)
	}
	if inContainer {
		if created {
			if err := cfg.ApplyContainerDefaults(); err != nil {
				return err
			}
		} else if w := config.ContainerBindWarning(cfg.Settings.ProxyBind, cfg.Settings.AdminBind); w != "" {
			log.Print(w)
		}
	}
	if currentConfigPassword() == "" {
		log.Printf("WARN config is stored in plaintext; pass --password-file (or GOPROXY_PASSWORD), or use Encrypt config in the web UI")
	}
	// Open-Design runtime wiring: base URL + API token (flag, else the
	// OD_API_TOKEN env) mirrored onto the runtime config. Both fields are
	// json:"-" — they are never written to config.json.
	if strings.TrimSpace(*openDesignUpstream) == "" {
		*openDesignUpstream = config.DefaultOpenDesignUpstream
	}
	cfg.OpenDesignUpstream = strings.TrimRight(*openDesignUpstream, "/")
	cfg.OpenDesignAPIKey = strings.TrimSpace(*openDesignAPIKey)
	if strings.TrimSpace(*openDesignControlUpstream) == "" {
		*openDesignControlUpstream = config.DefaultOpenDesignControlUpstream
	}
	cfg.OpenDesignControlUpstream = strings.TrimRight(*openDesignControlUpstream, "/")
	cfg.OpenDesignControlKey = strings.TrimSpace(*openDesignControlAPIKey)

	// Web UI login: sourced from <data-dir>/admin-credentials.json (created
	// with a random password on first start — there is no compiled-in default
	// credential). The file is re-hashed into the config on every start; the
	// plaintext never leaves the file (the config stores only the hash).
	if err := cfg.EnsureAdminAuth(*dataDir); err != nil {
		return fmt.Errorf("admin credentials: %w", err)
	}
	if err := cfg.Save(*configPath, currentConfigPassword()); err != nil {
		if created {
			return fmt.Errorf("config save: %w", err)
		}
		// The config was read fine. A full disk must not keep GoProxy down.
		log.Printf("WARN config save: %v; going on with the config as it was read", err)
		startWarnings = append(startWarnings, "the config could not be saved at the start: "+err.Error())
	}
	// SBC low-RAM: cap caches to 16 MiB when operator left defaults.
	applySBCCacheCaps(cfg)

	// Admin token: credential/file/env/flag, else first line of stdin (sidecar handoff).
	token, _, err := resolveSecret("admin-token", *adminToken, *adminTokenFile, "GOPROXY_ADMIN_TOKEN")
	if err != nil {
		return err
	}
	stdinToken := ""
	// In the container there is no sidecar: stdin is /dev/null or a pipe, and
	// the admin login comes from admin-credentials.json.
	if token == "" && !inContainer {
		token, err = readTokenFromStdin()
		if err != nil {
			return err
		}
		stdinToken = token
	}
	if token == "" && !inContainer {
		return fmt.Errorf("no --admin-token provided and stdin is a terminal; pass --admin-token or pipe it via stdin")
	}

	// Auth-aware binds: a non-loopback listener needs configured auth, else it
	// falls back to loopback with a warning (never a crash-loop). Admin auth is
	// the admin credentials (not must-change), the admin token or a device token.
	proxyAuthConfigured := cfg.Settings.ProxyToken != "" || usersEnabled(cfg)
	proxyBind, proxyBindWarn := config.EffectiveBind(cfg.Settings.ProxyBind, proxyAuthConfigured)
	adminAuthConfigured := (cfg.AdminAuth != nil && !cfg.AdminAuth.MustChange) || token != "" || len(cfg.APITokens) > 0
	adminBind, adminBindWarn := config.EffectiveAdminBind(cfg.Settings.AdminBind, adminAuthConfigured)
	for _, w := range []string{proxyBindWarn, adminBindWarn} {
		if w != "" {
			log.Printf("ERROR: %s", w)
			startWarnings = append(startWarnings, w)
		}
	}

	// Listeners: the proxy binds to ProxyBind and the admin API / web UI to
	// AdminBind (both default 127.0.0.1; 0.0.0.0/:: for LAN access). They open
	// before anything else happens: a second daemon on the same data folder ends
	// here, before it asks providers or writes files. Until Serve, a client waits
	// instead of being refused.
	proxyLn, err := net.Listen("tcp", net.JoinHostPort(proxyBind, strconv.Itoa(cfg.Settings.ProxyPort)))
	if err != nil {
		return fmt.Errorf("proxy %s:%d: %w", proxyBind, cfg.Settings.ProxyPort, err)
	}
	defer func() { _ = proxyLn.Close() }()
	adminLn, err := listenAdmin(net.JoinHostPort(adminBind, strconv.Itoa(cfg.Settings.AdminPort)))
	if err != nil {
		return fmt.Errorf("admin %s:%d: %w", adminBind, cfg.Settings.AdminPort, err)
	}
	defer func() { _ = adminLn.Close() }()

	// --- wiring ---
	// VPN Docker factory (host untouched, no ip netns/iptables on host).
	// Legacy per-provider NetNS still exists as fallback but is not used for
	// new per-account tunnels; Docker is the source of truth.
	vpnLog := log.New(daemonLog, "vpn: ", log.LstdFlags)
	vpnMgr := vpn.NewManager(filepath.Join(*dataDir, "vpn"), vpnLog)
	dockerMgr := vpn.NewDockerManager(filepath.Join(*dataDir, "vpn"), log.New(daemonLog, "vpn-docker: ", log.LstdFlags))
	dockerMgr.SetGlobalVPN(cfg.Settings.GlobalVPN)
	shouldSyncVPN := false
	if cfg.Settings.GlobalVPN != nil && cfg.Settings.GlobalVPN.Enabled {
		shouldSyncVPN = true
	} else {
		for _, a := range cfg.Accounts {
			if a.VPN != nil && a.VPN.Enabled {
				shouldSyncVPN = true
				break
			}
		}
	}
	if shouldSyncVPN {
		go func() {
			var refs []vpn.VPNAccountRef
			for _, a := range cfg.Accounts {
				refs = append(refs, vpn.VPNAccountRef{
					ID: a.ID, Name: a.Name, Provider: a.Provider,
					VPN: a.VPN, Enabled: a.Enabled,
				})
			}
			_ = dockerMgr.SyncAccounts(refs)
		}()
	}
	client := upstream.New(*upstreamBase)
	commandClient := upstream.NewCommandClient(*commandcodeUpstream)
	openDesignClient := upstream.NewOpenDesignClient(cfg.OpenDesignUpstream, cfg.OpenDesignAPIKey)
	client.SetCatalogDir(*dataDir)
	openDesignClient.SetCatalogDir(*dataDir)
	commandClient.SetCatalogDir(*dataDir)
	openDesignControlClient := upstream.NewOpenDesignControlClient(cfg.OpenDesignControlUpstream, cfg.OpenDesignControlKey)
	openDesignClient.SetControlClient(openDesignControlClient)
	live := config.NewLiveConfig(cfg)
	// saveMu makes saves of the config wait for each other. Without it, one that
	// read the config earlier could write it last.
	var saveMu sync.Mutex
	// One-click encryption: generate a password, store it in config-password
	// (read at every start, see resolveConfigPassword), and save the current
	// config encrypted with it. The previous plaintext file is kept as
	// config.json.bak by Config.Save.
	encryptConfig := func() (string, error) {
		saveMu.Lock() // before configPwMu, as in saveConfig
		defer saveMu.Unlock()
		configPwMu.Lock()
		defer configPwMu.Unlock()
		if configPw != "" {
			return filepath.Join(*dataDir, config.ConfigPasswordFile), nil
		}
		pw, err := config.RandomPassword(32)
		if err != nil {
			return "", err
		}
		path, err := config.WriteConfigPassword(*dataDir, pw)
		if err != nil {
			return "", err
		}
		if err := live.Get().Save(*configPath, pw); err != nil {
			_ = os.Remove(path)
			return "", err
		}
		configPw = pw
		return path, nil
	}
	liveWarnings := func() []string {
		var out []string
		if currentConfigPassword() == "" {
			out = append(out, "the config file is not encrypted; encrypt it in Settings, Config encryption")
		}
		if _, err := os.Stat(filepath.Join(*dataDir, config.AdminInitialPasswordFile)); err == nil {
			out = append(out, "the initial admin password is in "+config.AdminInitialPasswordFile+"; sign in, change it, and the file is removed")
		}
		if _, err := os.Stat(filepath.Join(*dataDir, config.AdminCredentialsBackup)); err == nil {
			out = append(out, "the admin password from before the update is in plaintext in "+config.AdminCredentialsBackup+"; change the password and the file is removed")
		}
		if live.Get().Settings.ShortProxyToken() {
			out = append(out, fmt.Sprintf("the proxy token is short and easier to guess; set one with at least %d characters", config.MinProxyTokenLen))
		}
		return out
	}
	st, err := store.New(*dataDir)
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			log.Printf("store close: %v", err)
		}
	}()
	// Apply the configured bodies ring cap (M2; settings.ReplayMaxBodiesMB).
	if err := st.SetBodiesMax(cfg.Settings.ReplayMaxBodiesMB); err != nil {
		return fmt.Errorf("store bodies cap: %w", err)
	}
	st.SetBodiesRetention(time.Duration(cfg.Settings.BodiesRetentionHours) * time.Hour)

	reg := accounts.NewRegistry(client, commandClient)
	reg.SetOpenDesignClient(openDesignClient)
	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	// opencode device sign-ins; an approved sign-in issues console tokens to
	// its API user.
	devices := console.NewDeviceStore(userReg.AddConsoleToken, time.Now)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.ApplySettings(cfg.Settings)
	rtr.RebuildFull(reg, cfg.Routing, cfg.Settings.SwitchThreshold, cfg.Groups)
	reg.SetOnChange(func() {
		c := live.Get()
		rtr.RebuildFull(reg, c.Routing, c.Settings.SwitchThreshold, c.Groups)
		// Persist the non-secret snapshot on every registry mutation (quota
		// polls, cooldown marks, CRUD) so the dashboard is correct even before the
		// next poll. Throttled: low-write mode writes it every 30 minutes.
		saveStateThrottled(st, reg, rtr)
	})

	// Restore last-known state so the dashboard is correct before first poll.
	if snap, err := st.LoadState(); err != nil {
		log.Printf("WARN state: %v; starting from an empty snapshot", err)
	} else {
		restoreState(reg, rtr, snap)
		st.SetErrorsClearedAt(snap.ErrorsClearedAt)
		st.SetContextRatios(snap.ContextRatios)
	}

	bus := proxy.NewEventBus()
	// Prompt-cache guard: blocks a session whose cache keeps missing
	// (settings.cacheGuard); blocks live in memory only.
	cacheWatch := cachewatch.New(cachewatch.ConfigFrom(cfg.Settings.CacheGuard))
	// Recent opencode sessions (Sessions page, "Pause in peak hours"),
	// persisted so names and switches survive restarts.
	sessionReg := sessions.New(filepath.Join(*dataDir, "sessions.json"))
	// New root sessions start paused when settings.peakHours.pauseNewSessions is on.
	sessionReg.SetDefaultPause(func() bool {
		cfg := live.Get()
		return cfg.Settings.PeakHours != nil && cfg.Settings.PeakHours.PauseNewSessions
	})
	sessionStop := make(chan struct{})
	sessionDone := make(chan struct{})
	go func() { defer close(sessionDone); sessionReg.RunFlusher(sessionStop, 5*time.Second) }()
	defer func() {
		close(sessionStop)
		<-sessionDone // wait for the final sessions flush before exit
	}()
	peakSchedule := func() peak.Schedule { return peak.FromSettings(live.Get().Settings.PeakHours) }

	saveConfig := func() error {
		saveMu.Lock()
		defer saveMu.Unlock()
		// Keep the live config's Accounts/Users in sync with the registries
		// BEFORE saving: otherwise a newly created account is on disk and in
		// the registry but not in live's in-memory Accounts, so the next
		// Live.Update (e.g. adding that account to a provider group) normalizes
		// the group and silently drops the new member (seen[id] is false).
		if _, err := live.Update(func(c *config.Config) error {
			c.Accounts = reg.ConfigAccounts()
			c.Users = userReg.ConfigUsers()
			return nil
		}); err != nil {
			return err
		}
		c := live.Get()
		if err := c.Save(*configPath, currentConfigPassword()); err != nil {
			return err
		}
		// Registry changes also need the router rebuilt.
		rtr.RebuildFull(reg, c.Routing, c.Settings.SwitchThreshold, c.Groups)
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
		// Poll fast while a UI client is watching OR while any account sits at
		// its switch threshold: the threshold decision is driven by the polled
		// percent, so an account that is close to the limit must be re-read
		// before it can blow past it and start 429ing.
		FastMode:        func() bool { return bus.Subscribers() > 0 || reg.HasHotAccount() },
		CommandFetch:    commandClient,
		OpenDesignFetch: openDesignClient,
		OnQuotaUpdated: func(id string, u quota.Usage) {
			bus.Publish(proxy.Event{Type: proxy.EventQuotaUpdated, AccountID: id, State: string(reg.StateFor(id)), Message: "quota polled"})
			// Persist the snapshot after every successful poll (not just on
			// state transitions) so the dashboard survives restarts with
			// fresh data. Throttled: low-write mode writes it every 30 minutes.
			saveStateThrottled(st, reg, rtr)
		},
		OnStateChange: func(id string, prev, next quota.State) {
			bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: id, PrevState: string(prev), State: string(next)})
		},
		OnError: func(id string, err error) {
			log.Printf("quota poll failed for account %s: %v", id, err)
		},
	})
	// Proxy server.
	// Vision bridge (VISION_BRIDGE_REQUIREMENTS.md): always constructed — when
	// disabled/unconfigured it STRIPS image parts (placeholder text) so a
	// text-only model never receives raw image bytes and the client never sees
	// a raw 400 (R1.5). When enabled it reads images with a vision engine.
	// Capability comes from the Command Code catalog (Vision flags);
	// auto-engine selection picks the cheapest vision-capable enabled account.
	// The evidence cache pays once per distinct (engine, image, question).
	vb := cfg.Settings.VisionBridge
	var vbEngine, vbEffort string
	var vbLocal *config.LocalVision
	var vbProvider config.ProviderKind
	var vbVisionModel string
	if vb != nil {
		vbEngine, vbEffort, vbLocal = vb.Engine, vb.Effort, vb.Local
		vbProvider, vbVisionModel = vb.Provider, vb.VisionModel
	}
	visionBridge := vision.NewBridge(vision.Options{
		Enabled:     vb != nil && vb.Enabled,
		Engine:      vbEngine,
		Effort:      vbEffort,
		Local:       vbLocal,
		Provider:    vbProvider,
		VisionModel: vbVisionModel,
		Client:      client,
		Command:     commandClient,
		Accounts:    reg,
		Cache:       vision.NewRecordCache(),
		// Provider-scoped capability (Task 29): the route decides the provider,
		// so the same bare name can be vision-capable on one route and
		// text-only on another (OpenCode glm-5.3 is text-only).
		VisionCapableRoute: visionCapableRoute,
		// Engine selection and the pin check see bare names: OpenCode first,
		// then the Command Code GOAT layer.
		VisionCapable: func(bare string) bool {
			return config.VisionCapable(config.ProviderOpenCode, bare) || config.VisionCapable(config.ProviderCommandCode, bare)
		},
	})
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
		MCPEnabled:     func() bool { m := live.Get().Settings.MCP; return m != nil && m.Enabled },
		ProxyBind:      proxyBind,
		CacheWatch:     cacheWatch,
		Sessions:       sessionReg,
		PeakSchedule:   peakSchedule,
		Accounts:       reg,
		Router:         rtr,
		Client:         client,
		Command:        commandClient,
		OpenDesign:     openDesignClient,
		Users:          userReg,
		Store:          st,
		Bus:            bus,
		Live:           live.Get,
		Poller:         poller,
		Vision:         visionBridge,
		Aging:          agingState,
		VPNProxy:       dockerMgr.ProxyURLForAccount,
		VPNDialAccount: vpnMgr.DialContextForAccount,
		// Global VPN on: every account must egress through its tunnel (fail closed).
		GlobalVPNEnabled: dockerMgr.GlobalVPNEnabled,
	})
	// opencode sign-in and usage routes, served on the proxy listener. The
	// model list is built from the same catalogs as /v1/models.
	var machineSvc *machines.Service // set below; opencode only signs in after start
	// headerTimeout is the wait for the first answer opencode gets when it
	// signs in as userID: its PC's own value, else the general one.
	headerTimeout := func(userID string) int {
		c := live.Get()
		return config.UserHeaderTimeoutSec(c.Settings.Opencode, c.Machines, userID)
	}
	consoleDeps := console.Deps{
		HeaderTimeout: headerTimeout,
		CompactAt: func(userID, model string) int {
			cfg := live.Get()
			if cfg == nil {
				return 0
			}
			for i := range cfg.Machines {
				if cfg.Machines[i].ConsoleUserID == userID {
					return config.CompactAtTokensFor(cfg.Settings, &cfg.Machines[i], model)
				}
			}
			return config.CompactAtTokensFor(cfg.Settings, nil, model)
		},
		PCModels: func(userID string) ([]string, bool) {
			if machineSvc == nil {
				return nil, false
			}
			return machineSvc.ModelsForUser(userID)
		},
		Users:      userReg,
		Devices:    devices,
		Settings:   func() config.OpencodeSettings { return live.Get().Settings.Opencode },
		Models:     proxySrv.OpencodeModels,
		Accounts:   reg.List,
		Candidates: rtr.Candidates,
		AdminURL: func(r *http.Request) string {
			return consoleAdminURL(live.Get().Settings, r)
		},
		Now: time.Now,
		Log: log.Printf,
	}
	proxySrv.SetConsole(console.NewHandler(consoleDeps))
	// Storage mode (low-write) before the poller, the listeners and the first
	// request: the first writes and log lines already follow the settings.
	stor := &storage{store: st, sessions: sessionReg, aging: agingState, proxy: proxySrv, log: daemonLog}
	currentSettings := func() config.Settings { return live.Get().Settings }
	stor.apply(currentSettings)
	poller.Start()
	defer poller.Stop()

	// Admin server.
	// Cache-bust the embedded web assets with the build version so a rebuilt
	// binary invalidates the browser's cached styles/scripts.
	web.Version = Version
	// The proxy's /healthz reports the same version as the admin API.
	proxy.Version = Version
	// Remote PCs (SSH). The key comment names this host so that the PC's
	// authorized_keys shows where the key came from.
	hostname, _ := os.Hostname()
	machineSvc = machines.New(machines.Options{
		Live:    live,
		Save:    saveConfig,
		Comment: "goproxy@" + hostname,
		Newest:  machines.PublicNewestURLs,
	})
	machineSvc.SetOpencodeDeps(machines.OpencodeDeps{
		Users:         userReg,
		Devices:       devices,
		Server:        func(pc net.IP) string { return machineOpencodeServer(live.Get().Settings, pc) },
		Workspace:     func() string { return live.Get().Settings.Opencode.Resolved().WorkspaceName },
		ProviderID:    func() string { return live.Get().Settings.Opencode.Resolved().ProviderID },
		HeaderTimeout: headerTimeout,
		DSHModels: func(ctx context.Context, userID string) []console.Model {
			return consoleDeps.ModelsFor(ctx, userID, live.Get().Settings.Opencode.Resolved())
		},
		Work: func(userID string) (w machines.Work) {
			w.Open, w.Since, w.Ended = proxySrv.UserWork(userID)
			return w
		},
		Offered: func(ctx context.Context, userID string) []string {
			var ids []string
			for _, m := range consoleDeps.ModelsFor(ctx, userID, live.Get().Settings.Opencode.Resolved()) {
				ids = append(ids, m.ID)
			}
			return ids
		},
		SeedModels: func(ids []string) {
			changed := false
			if _, err := live.Update(func(c *config.Config) error {
				if c.Settings.Opencode.ModelsSet {
					return nil
				}
				c.Settings.Opencode.Models = ids
				c.Settings.Opencode.ModelsSet = true
				changed = true
				return nil
			}); err != nil {
				log.Printf("machines: could not seed the opencode model list: %v", err)
				return
			}
			if changed {
				if err := saveConfig(); err != nil {
					log.Printf("machines: save config: %v", err)
				}
			}
		},
	})
	mcpHistory, err := mcp.OpenHistory(filepath.Join(*dataDir, mcp.HistoryFile),
		func() bool { return live.Get().Settings.LowWriteOn() }, log.Printf)
	if err != nil {
		log.Printf("mcp: the history cannot be written: %v", err)
	}
	defer func() {
		if err := mcpHistory.Close(); err != nil {
			log.Printf("mcp: history close: %v", err)
		}
	}()
	// MCP server for Remote PCs: /mcp on the proxy listener, off until the
	// owner switches it on (PUT /api/mcp). Keys are checked against the live
	// config on every request.
	mcpHandler := mcp.NewHandler(mcp.Deps{
		Enabled: func() bool {
			m := live.Get().Settings.MCP
			return m != nil && m.Enabled
		},
		Lookup: func(tok string) (mcp.Caller, bool) {
			k, ok := live.MatchMCPKey(tok)
			return mcp.Caller{KeyID: k.ID, Name: k.Name, Machines: k.Machines, AllMachines: k.AllMachines}, ok
		},
		Machines: machineSvc,
		Version:  Version,
		Log:      log.Printf,
		History:  mcpHistory,
	})
	proxySrv.SetMCP(mcpHandler)
	notifHistory := notify.NewHistory(50)
	// Core-side Remote PC monitor: checks every PC on the configured interval
	// even when no browser is open, updates the snapshot and raises alerts.
	pcMonitor := machines.NewMonitor(machineSvc,
		func() time.Duration { return time.Duration(live.Get().Settings.MachineCheckInterval()) * time.Second },
		func() time.Duration { return live.Get().Settings.MachineAlertDelay() },
		func() int { return live.Get().Settings.MachineDiskAlertPercent() },
		func(id string, before, after machines.Status) {
			bus.Publish(proxy.Event{Type: proxy.EventMachineUpdated, MachineID: id})
		},
		func(id, _, title, msg string) {
			bus.Publish(proxy.Event{Type: proxy.EventMachineAlert, MachineID: id, Title: title, Message: msg, Severity: "error"})
		})
	backups := &backup.Service{
		DataDir: *dataDir, ConfigPath: *configPath, ConfigPassword: currentConfigPassword,
		Config: func() *config.Config { // as saveConfig writes it
			c := live.Get()
			c.Accounts, c.Users = reg.ConfigAccounts(), userReg.ConfigUsers()
			return c
		},
		Store: st, Sessions: sessionReg,
		SaveState: func() { saveState(st, reg, rtr) },
	}
	nightly := backup.NewNightly(backups, func(why string) {
		log.Printf("ERROR: nightly backup: %s", why)
		bus.Publish(proxy.Event{Type: proxy.EventBackupFailed, Severity: "error",
			Message: strings.ToUpper(why[:1]) + why[1:] + ". GoProxy tries again every hour."})
	})
	restartCh := make(chan struct{}, 1)
	adminSrv := admin.New(admin.Options{
		Backup:   backups,
		Nightly:  nightly,
		Restored: restored,
		Restart: func() {
			select {
			case restartCh <- struct{}{}:
			default: // on its way
			}
		},
		ODControl:       openDesignControlClient,
		Machines:        machineSvc,
		MCP:             mcpHandler,
		OpencodeModels:  proxySrv.OpencodeModels,
		Terminals:       terminal.NewManager(8, 30*time.Minute),
		CacheWatch:      cacheWatch,
		Sessions:        sessionReg,
		PeakSchedule:    peakSchedule,
		Token:           token,
		Registry:        reg,
		Router:          rtr,
		Client:          client,
		Command:         commandClient,
		OpenDesign:      openDesignClient,
		Users:           userReg,
		Devices:         devices,
		Store:           st,
		Bus:             bus,
		Poller:          poller,
		Live:            live,
		Proxy:           proxySrv,
		Save:            saveConfig,
		DataDir:         *dataDir,
		DSHGatewayPerPC: true,
		DSHGatewayBind:  adminBind,
		LiveWarnings:    liveWarnings,
		ConfigEncrypted: func() bool { return currentConfigPassword() != "" },
		EncryptConfig:   encryptConfig,
		Notifications:   notifHistory,
		MachineMonitor:  pcMonitor,
		VPN:             vpnMgr,
		DockerVPN:       dockerMgr,
		Version:         Version,
		ReleaseAPI:      admin.ReleaseAPI,
		Warnings:        startWarnings,
		Aging:           agingState,
		Vision:          visionBridge,
		// Embedded static web UI (phase 2): served on the admin port, same
		// origin as /api (no CORS). Gzip wraps the SPA handler so static
		// assets and the index fallback are served compressed (cached per
		// path); both live in core/internal/web.
		WebUI: web.Gzip(web.Handler()),
		// Low-write mode follows the settings at once (PUT and config import).
		OnSettingsChanged: func(config.Settings) { stor.apply(currentSettings) },
		// The owner's preferred account and kill switch live only in state.json.
		PersistState: func() { saveState(st, reg, rtr) },
		DaemonLog:    daemonLog,
	})
	proxyHTTP := &http.Server{
		Handler:           proxySrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	adminHTTP := &http.Server{
		Handler:           adminSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	adminHTTP.RegisterOnShutdown(adminSrv.EndEvents)

	errCh := make(chan error, 3)
	go func() { errCh <- proxyHTTP.Serve(proxyLn) }()
	go func() { errCh <- adminHTTP.Serve(adminLn) }()
	// The DSH gateway: every Remote PC's DeepSeek Harness web UI (Open DSH) on
	// a port of its own, so a PC's page shares an origin neither with the admin
	// UI nor with another PC. A PC gets its port at the first Open DSH and
	// keeps it; the ports given out before open here.
	if gw := cfg.Settings.EffectiveDSHGatewayPort(); gw > 0 {
		adminSrv.SetDSHGateway(gw)
		adminSrv.StartDSHGateways()
	}
	log.Printf("goproxyd %s: proxy on %s:%d, admin on %s:%d, accounts=%d, poll=%ds",
		Version, proxyBind, cfg.Settings.ProxyPort, adminBind, cfg.Settings.AdminPort, len(reg.List()), cfg.Settings.PollIntervalSec)

	// Graceful shutdown on SIGINT/SIGTERM.
	signals, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	ctx, stopWork := context.WithCancel(signals)
	defer stopWork()
	background := func(name string, fn func(context.Context)) { go guard.Loop(ctx, name, fn) }
	background("log rotation", func(ctx context.Context) { watchLogSize(ctx, os.Stderr) })
	startWatchdog(ctx, proxyLn, func() { reg.List(); live.Get(); rtr.Snapshot() })
	// Keep VPN containers alive without the status page open: a dead tunnel
	// is restarted every 30 s with backoff.
	dockerMgr.StartReconciler(ctx)
	// Retention: expired request records and captured bodies are pruned hourly,
	// even when no traffic arrives (the window comes from settings; see
	// bodiesRetentionHours).
	st.StartRetention(ctx, time.Hour)
	// Usage totals and state are written by the flusher (every 30 minutes in
	// low-write mode); Close writes everything at a clean stop.
	st.StartFlusher(ctx)
	// Desktop notification when the cache guard stops a session
	// (settings.notifications, default on; best effort via notify-send).
	desktop := notify.NewDesktop(func() bool { return live.Get().Settings.NotificationsEnabled() })
	background("desktop notifications", func(ctx context.Context) { desktop.Watch(ctx, bus) })
	// Push notifications (ntfy/Gotify/webhook) and the bell's event history.
	background("PC monitor", pcMonitor.Run)
	pusher := notify.NewPusher(func() config.Settings { return live.Get().Settings }, notifHistory,
		notifyNames(reg, machineSvc, sessionReg))
	background("push notifications", func(ctx context.Context) { pusher.Watch(ctx, bus) })
	// Open-Design's public price list (no key is sent), for exact plan credits.
	background("Open-Design prices", func(ctx context.Context) {
		openDesignClient.WatchPrices(ctx, time.Hour, func() bool {
			for _, a := range live.Get().Accounts {
				if a.Provider == config.ProviderOpenDesign && a.Enabled {
					return true
				}
			}
			return false
		})
	})
	background("nightly backup", nightly.Run)
	defer stop()
	restart := false
	select {
	case <-ctx.Done():
		log.Printf("shutting down…")
	case <-restartCh:
		restart = true
		stopWork()
		log.Printf("restarting…")
	case err := <-errCh:
		if err != nil && !strings.Contains(err.Error(), "closed") {
			return err
		}
	}

	// Save first: if the daemon is killed while it drains, only the requests
	// that end meanwhile are missing. Held streams get a retryable error at
	// once, the others may finish.
	save := func() {
		saveState(st, reg, rtr)
		st.Flush()
		if err := sessionReg.Flush(); err != nil {
			log.Printf("sessions: %v", err)
		}
	}
	save()
	proxySrv.BeginShutdown()
	adminSrv.CloseDSHGateways()
	drain(drainTime, cutTime, proxySrv.CutRequests, proxyHTTP.Shutdown, adminHTTP.Shutdown)
	save()
	vpnMgr.Close()
	dockerMgr.Close()
	if restart && signals.Err() == nil { // a signal meanwhile means: stop
		if err := keepStdinToken(stdinToken); err != nil {
			return err
		}
		return errRestart
	}
	log.Printf("bye")
	return nil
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

// applyMemoryTuning configures Go runtime memory behavior for SBC/low-RAM.
//
// Priority: --mem-limit flag > GOMEMLIMIT env > GOPROXY_SBC=1 default (64MiB) >
// auto-detect small host (<2GB RAM) -> 96MiB. On desktop with no hint, no cap
// is applied (runtime default = no soft limit, GC 100%).
//
// It sets debug.SetMemoryLimit (soft limit, Go 1.19+) and debug.SetGCPercent(50)
// for more aggressive GC in low-RAM mode, and ensures GODEBUG=madvdontneed=1
// so freed pages are returned to the OS via MADV_DONTNEED (immediate RSS
// drop) instead of MADV_FREE (lazy, RSS stays inflated until kernel reclaims).
func applyMemoryTuning(flagVal string) {
	// Ensure MADV_DONTNEED — returns pages to OS immediately vs MADV_FREE.
	ensureMadvDontNeed()

	var limit int64
	var source string

	if flagVal != "" {
		if v, ok := parseMemLimit(flagVal); ok {
			limit = v
			source = "--mem-limit flag"
		} else {
			log.Printf("goproxyd: invalid --mem-limit %q, ignoring", flagVal)
		}
	}
	if limit == 0 {
		if env := strings.TrimSpace(os.Getenv("GOMEMLIMIT")); env != "" {
			if v, ok := parseMemLimit(env); ok {
				limit = v
				source = "GOMEMLIMIT env"
			} else {
				log.Printf("goproxyd: invalid GOMEMLIMIT %q, ignoring", env)
			}
		}
	}
	if limit == 0 && isSBCMode() {
		limit = 64 << 20
		source = "GOPROXY_SBC=1 default"
	}
	if limit == 0 && isSmallHost() {
		limit = 96 << 20
		source = "small host auto-detect (<2GB RAM)"
	}
	if limit > 0 {
		prev := debug.SetMemoryLimit(limit)
		_ = prev
		// More aggressive GC: collect at 50% heap growth vs 100% default —
		// trades CPU for lower RSS, right for SBC.
		prevGC := debug.SetGCPercent(50)
		_ = prevGC
		log.Printf("goproxyd: memory tuning active — GOMEMLIMIT=%d bytes (%d MiB) via %s, GOGC=50, GODEBUG=madvdontneed=1 (prev limit %d, prev GOGC %d)",
			limit, limit>>20, source, prev, prevGC)
	} else {
		// Desktop: no soft limit, but still ensure madvdontneed for prompt RSS
		// return after spikes (no downside on 30GB host).
		log.Printf("goproxyd: memory tuning — no GOMEMLIMIT cap (desktop default), GODEBUG=madvdontneed=1 active")
	}
}

func ensureMadvDontNeed() {
	gd := os.Getenv("GODEBUG")
	if strings.Contains(gd, "madvdontneed") {
		return
	}
	if gd == "" {
		_ = os.Setenv("GODEBUG", "madvdontneed=1")
	} else {
		_ = os.Setenv("GODEBUG", gd+",madvdontneed=1")
	}
	// Note: GODEBUG is read at startup; Setenv here affects child procs and
	// is documented. The runtime also honors MADV_DONTNEED via the env on next
	// start. For the current process, Go 1.19+ already returns memory more
	// eagerly under SetMemoryLimit; madvdontneed ensures it drops RSS.
}

func isSBCMode() bool {
	v := strings.TrimSpace(os.Getenv("GOPROXY_SBC"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func isSmallHost() bool {
	// Only auto-detect on Linux via /proc/meminfo; ignore errors.
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					// <2GB total RAM → treat as SBC/small host
					return kb < 2*1024*1024
				}
			}
		}
	}
	return false
}

func parseMemLimit(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	// Go's GOMEMLIMIT allows suffixes: B, KiB, MiB, GiB (and KB/MB/GB). Handle common.
	sLower := strings.ToLower(s)
	mult := int64(1)
	numStr := sLower
	switch {
	case strings.HasSuffix(sLower, "gib"):
		mult = 1 << 30
		numStr = strings.TrimSuffix(sLower, "gib")
	case strings.HasSuffix(sLower, "mib"):
		mult = 1 << 20
		numStr = strings.TrimSuffix(sLower, "mib")
	case strings.HasSuffix(sLower, "kib"):
		mult = 1 << 10
		numStr = strings.TrimSuffix(sLower, "kib")
	case strings.HasSuffix(sLower, "gb"):
		mult = 1_000_000_000
		numStr = strings.TrimSuffix(sLower, "gb")
	case strings.HasSuffix(sLower, "mb"):
		mult = 1_000_000
		numStr = strings.TrimSuffix(sLower, "mb")
	case strings.HasSuffix(sLower, "kb"):
		mult = 1_000
		numStr = strings.TrimSuffix(sLower, "kb")
	case strings.HasSuffix(sLower, "g"):
		mult = 1 << 30
		numStr = strings.TrimSuffix(sLower, "g")
	case strings.HasSuffix(sLower, "m"):
		mult = 1 << 20
		numStr = strings.TrimSuffix(sLower, "m")
	case strings.HasSuffix(sLower, "k"):
		mult = 1 << 10
		numStr = strings.TrimSuffix(sLower, "k")
	case strings.HasSuffix(sLower, "b"):
		mult = 1
		numStr = strings.TrimSuffix(sLower, "b")
	}
	numStr = strings.TrimSpace(numStr)
	if numStr == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		// Allow float like "0.5GiB" via ParseFloat
		f, ferr := strconv.ParseFloat(numStr, 64)
		if ferr != nil {
			return 0, false
		}
		return int64(f * float64(mult)), true
	}
	return n * mult, true
}

// applySBCCacheCaps reduces default cache sizes in low-RAM mode when the
// config still holds the 64MB defaults (i.e. not explicitly tuned by the
// operator). Desktop (no low-mem hint) is untouched.
func applySBCCacheCaps(cfg *config.Config) {
	if cfg == nil {
		return
	}
	lowMem := isSBCMode() || strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != ""
	if !lowMem && !isSmallHost() {
		return
	}
	// Only cap when at default — an operator who set 128MB explicitly keeps it.
	if cfg.Settings.ReplayMaxBodiesMB == 0 || cfg.Settings.ReplayMaxBodiesMB == config.DefaultReplayMaxBodiesMB {
		cfg.Settings.ReplayMaxBodiesMB = 16
		log.Printf("goproxyd: SBC cache cap — ReplayMaxBodiesMB 64→16 MiB (low-RAM mode)")
	}
}

// restoreAccountState applies a loaded state.json to the registry. It is the
// read side of saveState: both map store.StateAccount <-> accounts.SnapshotAccount.
// consoleAdminURL is the admin UI address opencode shows for approving a
// sign-in: the host name of the request (or of settings.opencode.publicURL)
// with the admin listener's port, over http.
func consoleAdminURL(s config.Settings, r *http.Request) string {
	host := console.RequestHostName(r)
	if pu := s.Opencode.Resolved().PublicURL; pu != "" {
		if u, err := url.Parse(pu); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
	}
	port := s.AdminPort
	if port <= 0 {
		port = config.DefaultAdminPort
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// machineOpencodeServer is the sign-in address opencode on a remote PC uses:
// settings.opencode.publicURL when set, else this host's LAN address with the
// proxy port (the proxy bind when it is a concrete address and no LAN address
// is found), plus /console. It is empty when no address is known.
func machineOpencodeServer(s config.Settings, pc net.IP) string {
	if base := s.Opencode.Resolved().PublicURL; base != "" {
		return base + "/console"
	}
	port := s.ProxyPort
	if port <= 0 {
		port = config.DefaultProxyPort
	}
	bind := net.ParseIP(s.ProxyBind)
	if s.ProxyBind == "" {
		bind = net.ParseIP(config.DefaultProxyBind)
	}
	var host net.IP
	switch {
	case bind != nil && bind.IsLoopback():
		// The proxy only listens on this computer: only the GoProxy host
		// itself (added as a PC over loopback) can reach it.
		if pc == nil || !pc.IsLoopback() {
			return ""
		}
		host = bind
	case bind != nil && !bind.IsUnspecified():
		host = bind // listening on one address: the PC must use it
	default:
		host = localAddrToward(pc)
		if host == nil {
			if ip := net.ParseIP(lanIPv4()); ip != nil {
				host = ip
			}
		}
	}
	if host == nil {
		return ""
	}
	return "http://" + net.JoinHostPort(host.String(), strconv.Itoa(port)) + "/console"
}

// localAddrToward returns this host's address on the route to ip: the one a
// PC at ip reaches GoProxy on. A UDP "connect" picks the route without
// sending anything.
func localAddrToward(ip net.IP) net.IP {
	if ip == nil {
		return nil
	}
	conn, err := net.Dial("udp", net.JoinHostPort(ip.String(), "9"))
	if err != nil {
		return nil
	}
	defer func() { _ = conn.Close() }()
	if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok && !ua.IP.IsUnspecified() {
		return ua.IP
	}
	return nil
}

// lanIPv4 returns the first non-loopback, non-link-local IPv4 address of this
// host, or "" when there is none.
func lanIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipn.IP.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		return ip4.String()
	}
	return ""
}

func restoreState(reg *accounts.Registry, rtr *router.Router, snap store.StateSnapshot) {
	// The owner's choices first: restoring the accounts writes the state again.
	rtr.SetPaused(snap.Paused)
	if snap.Paused {
		log.Printf("WARN routing is paused since before the start: requests are refused until you resume it on the dashboard")
	}
	if err := rtr.SetPreferred(snap.Preferred); err != nil {
		log.Printf("preferred account of the last run: %v; none is preferred now", err)
	}
	restore := make([]accounts.SnapshotAccount, 0, len(snap.Accounts))
	for _, a := range snap.Accounts {
		restore = append(restore, accounts.SnapshotAccount{
			ID: a.ID, Name: a.Name, Enabled: a.Enabled, Provider: a.Provider,
			State: a.State, Quota: a.Quota,
			CooldownUntil: a.CooldownUntil, CooldownManual: a.CooldownManual, CooldownLimit: a.CooldownLimit,
			CooldownReason: a.CooldownReason, Invalid: a.Invalid, NoApiAccess: a.NoApiAccess,
		})
	}
	reg.RestoreState(restore)
}

// saveState persists the non-secret snapshot at once. Used for changes the
// owner makes (preferred account, kill switch) and at a clean stop.
func saveState(st *store.Store, reg *accounts.Registry, rtr *router.Router) {
	if err := st.SaveState(stateSnapshot(reg, rtr)); err != nil {
		log.Printf("goproxyd: save state: %v", err)
	}
}

// saveStateThrottled records the snapshot for the next state write. Quota
// polls and registry changes use it: in low-write mode the write waits up to
// 30 minutes.
func saveStateThrottled(st *store.Store, reg *accounts.Registry, rtr *router.Router) {
	if err := st.SaveStateThrottled(stateSnapshot(reg, rtr)); err != nil {
		log.Printf("goproxyd: save state: %v", err)
	}
}

// usersEnabled reports whether an API user can sign requests in.
func usersEnabled(cfg *config.Config) bool {
	r := users.NewRegistry()
	r.ApplyConfig(cfg)
	return r.HasEnabled()
}

// stateSnapshot builds the non-secret state the store writes.
func stateSnapshot(reg *accounts.Registry, rtr *router.Router) store.StateSnapshot {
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
			State: s.State, Quota: s.Quota,
			CooldownUntil: s.CooldownUntil, CooldownManual: s.CooldownManual, CooldownLimit: s.CooldownLimit,
			CooldownReason: s.CooldownReason, Invalid: s.Invalid, NoApiAccess: s.NoApiAccess,
		})
	}
	return out
}

// visionCapableRoute reports whether a route model accepts image input. The
// route prefix selects the provider (commandcode/, opencode-go/, open-design/);
// bare ids are OpenCode routes.
func visionCapableRoute(route string) bool {
	p := config.ProviderOpenCode
	switch {
	case strings.HasPrefix(route, "commandcode/"):
		p, route = config.ProviderCommandCode, strings.TrimPrefix(route, "commandcode/")
	case strings.HasPrefix(route, "open-design/"):
		p, route = config.ProviderOpenDesign, strings.TrimPrefix(route, "open-design/")
	case strings.HasPrefix(route, "opencode-go/"):
		route = strings.TrimPrefix(route, "opencode-go/")
	}
	return config.VisionCapable(p, route)
}
