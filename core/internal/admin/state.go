package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/usagepool"
)

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	showKeys := r.URL.Query().Get("showKeys") == "1"
	if showKeys && !s.requireKeyAccess(w, r) {
		return
	}
	state := s.buildState(showKeys)
	if showKeys { // never cache a response with raw keys
		writeJSON(w, http.StatusOK, state)
		return
	}
	// ETag over the snapshot without its timestamp: repeated /api/state polls
	// while nothing changed can answer 304 instead of re-sending catalogs and
	// the request history.
	stamp := state["time"]
	delete(state, "time")
	hashInput, err := json.Marshal(state)
	state["time"] = stamp
	if err == nil {
		sum := sha256.Sum256(hashInput)
		etag := `"` + hex.EncodeToString(sum[:16]) + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		if inm := r.Header.Get("If-None-Match"); inm != "" && inm == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	data, err := json.Marshal(state)
	if err != nil {
		writeJSON(w, http.StatusOK, state)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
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

// QuotaWindowView is one normalized usage window for phone clients: the
// browser UI used to derive these shapes from quota + control windows in
// JavaScript; the server now ships them ready to render.
type QuotaWindowView struct {
	Name        string  `json:"name"`
	Label       string  `json:"label"`
	Unit        string  `json:"unit"` // "usd", "credits" or "percent"
	Percent     float64 `json:"percent"`
	Used        float64 `json:"used"`
	Limit       float64 `json:"limit"`
	ResetsAt    string  `json:"resetsAt,omitempty"`
	Known       bool    `json:"known"`
	Status      string  `json:"status,omitempty"`
	FullAt      string  `json:"fullAt,omitempty"`
	RatePerHour float64 `json:"ratePerHour,omitempty"`
	// GoProxyCredits and GoProxyListUSD are GoProxy's own count of the
	// window's requests (Open-Design only): plan credits, and the list price
	// they stand for.
	GoProxyCredits float64 `json:"goproxyCredits,omitempty"`
	GoProxyListUSD float64 `json:"goproxyListUsd,omitempty"`
}

func windowLabel(name string) string {
	switch name {
	case "rolling":
		return "5-hour"
	case "weekly":
		return "Weekly"
	default:
		return "Monthly"
	}
}

func windowAllowance(name string) float64 {
	switch name {
	case "rolling":
		return 12
	case "weekly":
		return 30
	default:
		return 60
	}
}

func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// accountWindows normalizes an account's quota windows for API clients
// (same rules as the web UI): Open-Design shows control-plane credits for its
// 5-hour and 7-day windows when available, others percent + derived dollars.
func accountWindows(a accounts.Account) []QuotaWindowView {
	names := []string{"rolling", "weekly", "monthly"}
	if a.Provider == config.ProviderOpenDesign {
		names = []string{"rolling", "weekly"}
	}
	var ctl []quota.ControlWindow
	if a.Quota.Control != nil {
		ctl = a.Quota.Control.Windows
	}
	out := make([]QuotaWindowView, 0, len(names))
	for _, name := range names {
		win := a.Quota.Window(quota.WindowName(name))
		v := QuotaWindowView{
			Name: name, Label: windowLabel(name), Unit: "usd",
			Percent: win.Percent, ResetsAt: rfc3339OrEmpty(win.ResetsAt), Status: win.Status,
		}
		if a.Provider == config.ProviderOpenDesign {
			want := 604800
			if name == "rolling" {
				want = 18000
			}
			var cw *quota.ControlWindow
			for i := range ctl {
				if ctl[i].DurationSeconds == want {
					cw = &ctl[i]
					break
				}
			}
			if cw != nil && cw.LimitCredits > 0 {
				v.Unit = "credits"
				v.Used = cw.UsedCredits
				v.Limit = cw.LimitCredits
				v.Percent = cw.Percent
				v.ResetsAt = rfc3339OrEmpty(cw.ResetsAt)
				v.Known = true
			} else {
				v.Unit = "percent"
				v.Known = cw != nil || !win.ResetsAt.IsZero() || v.Percent > 0
			}
		} else {
			allow := win.Allowance
			if allow <= 0 {
				allow = windowAllowance(name)
			}
			v.Limit = allow
			v.Used = allow * v.Percent / 100
			v.Known = !win.ResetsAt.IsZero() || v.Percent > 0
		}
		slot := usagepool.Rolling
		switch name {
		case "weekly":
			slot = usagepool.Weekly
		case "monthly":
			slot = usagepool.Monthly
		}
		if v.Known && v.ResetsAt != "" {
			if t, err := time.Parse(time.RFC3339, v.ResetsAt); err == nil {
				fc := usagepool.ForecastWindow(v.Percent, slot, t, time.Now())
				if fc.OK {
					v.FullAt = fc.FullAt.UTC().Format(time.RFC3339)
				}
				v.RatePerHour = math.Round(fc.RatePerHour*10) / 10
			}
		}
		out = append(out, v)
	}
	return out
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
	// Windows is the normalized usage windows for clients (5-hour, weekly,
	// monthly; Open-Design credits where available). Always present.
	Windows []QuotaWindowView `json:"windows"`
	// Health5m is the last-5-minutes health of this account (requests,
	// failures, speed, first token, level). Always present.
	Health5m *HealthView `json:"health5m,omitempty"`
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
		Windows:        accountWindows(a),
	}
	if a.Provider == config.ProviderOpenDesign {
		s.odCounts.attach(a.ID, v.Windows)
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
		if s.opts.Store != nil {
			u.WithLedger(s.opts.Store.Ledger, views[i].ID, now)
		}
		views[i].LocalUsage = &u
	}
}

// stateRecent and stateRecentMax are how many of the newest request-log
// records one state snapshot reads: the request list takes the first 50, and
// the health block the last 5 minutes. Only when the first read does not
// reach back 5 minutes is the longer one made.
const (
	stateRecent    = 200
	stateRecentMax = 1000
)

// warnings are the start's and the current ones, never nil.
func (s *Server) warnings() []string {
	out := append([]string{}, s.opts.Warnings...)
	if s.opts.LiveWarnings != nil {
		out = append(out, s.opts.LiveWarnings()...)
	}
	return out
}

// buildState assembles the full snapshot (Section 5.6 GET /api/state).
//
// It never waits on the network: catalogs are read from their caches, and a
// refresh that is due runs in the background. The response then carries
// catalogStale=true until the refresh lands.
func (s *Server) buildState(showKeys bool) map[string]any {
	cfg := s.opts.Live.Get()
	accts := s.opts.Registry.List()
	s.refreshOpenDesignCounts(accts)
	accView := make([]AccountView, 0, len(accts))
	for _, a := range accts {
		accView = append(accView, s.accountView(a, showKeys))
	}
	s.attachLocalUsage(accView)
	now := time.Now().UTC()
	recent := s.recentRequests(stateRecent)
	if n := len(recent); n == stateRecent && !recent[n-1].Time.Before(now.Add(-healthWindow)) {
		recent = s.recentRequests(stateRecentMax)
	}
	for i := range accView {
		h := ComputeHealth(recent, accView[i].ID, now)
		accView[i].Health5m = &h
	}
	totalHealth := ComputeHealth(recent, "", now)
	reqList := recent
	if len(reqList) > 50 {
		reqList = reqList[:50]
	}
	rs := s.opts.Router.Snapshot()
	catalogStale := s.kickCatalogRefresh()
	odModels, odFresh := s.openDesignCached()
	if !odFresh {
		catalogStale = true
	}
	state := map[string]any{
		"warnings":   s.warnings(),
		"cacheGuard": s.cacheGuardState(cfg),
		"sessions":   s.sessionsSummary(),
		"version":    s.opts.Version,
		"time":       time.Now().UTC(),
		"settings": func() map[string]any {
			m := map[string]any{
				"proxyPort":             cfg.Settings.ProxyPort,
				"proxyBind":             cfg.Settings.ProxyBind,
				"adminBind":             cfg.Settings.AdminBind,
				"adminPort":             cfg.Settings.AdminPort,
				"switchThreshold":       cfg.Settings.SwitchThreshold,
				"exactAccountOrder":     cfg.Settings.ExactAccountOrder,
				"crossProviderFailover": cfg.Settings.CrossProviderFailoverOn(),
				"pollIntervalSec":       cfg.Settings.PollIntervalSec,
				"machineCheckSec":       cfg.Settings.MachineCheckInterval(),
				"machineAlertMinutes":   machineAlertMinutes(cfg.Settings),
				"quotaWaitHours":        int(cfg.Settings.QuotaWait() / time.Hour),
				"autostart":             cfg.Settings.Autostart,
				"notifications":         cfg.Settings.NotificationsEnabled(),
				"proxyTokenSet":         cfg.Settings.ProxyToken != "",
				"captureBodies":         cfg.Settings.CaptureBodies,
				"captureResponses":      cfg.Settings.CaptureResponses,
				"replayMaxBodiesMB":     cfg.Settings.ReplayMaxBodiesMB,
				"bodiesRetentionHours":  cfg.Settings.BodiesRetentionHours,
				"redactEnabled":         cfg.Settings.RedactEnabled,
				"redactPatterns":        cfg.Settings.RedactPatterns,
				"redactReplacement":     cfg.Settings.RedactReplacement,
				"shrinkImages":          cfg.Settings.ShrinkImages,
				"adminUsername":         cfg.AdminAuthUsername(),
				"allowTailscale":        cfg.Settings.AllowTailscale,
				"compactAtTokens":       cfg.Settings.CompactAtTokens,
				"configEncrypted":       s.opts.ConfigEncrypted != nil && s.opts.ConfigEncrypted(),
			}
			if cfg.Settings.GlobalVPN != nil {
				m["globalVpn"] = map[string]any{
					"enabled":  cfg.Settings.GlobalVPN.Enabled,
					"authUser": cfg.Settings.GlobalVPN.AuthUser,
					"hasAuth":  cfg.Settings.GlobalVPN.AuthPass != "",
					"country":  cfg.Settings.GlobalVPN.Country,
				}
			}
			if cfg.Settings.VisionBridge != nil {
				m["visionBridge"] = cfg.Settings.VisionBridge
			}
			if cfg.Settings.ToolResultAging != nil {
				m["toolResultAging"] = cfg.Settings.ToolResultAging
			}
			if cfg.Settings.Push != nil {
				m["push"] = pushView(*cfg.Settings.Push)
			}
			// The resolved values: enabled, and the memory total (default 200).
			m["lowWrite"] = map[string]any{
				"enabled":  cfg.Settings.LowWriteOn(),
				"memoryMB": cfg.Settings.LowWriteMemoryMB(),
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
			"next":      s.opts.Router.NextUnpinned(),
		},
		"groups":        rs.Groups,
		"quotaForecast": quotaForecast(accts, now),
		"accounts":      accView,
		"requests":      reqList,
		// Last-5-minutes health over all accounts (the per-account blocks are
		// on each account).
		"health5m": totalHealth,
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
		"openDesignModels": odModels,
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
	// catalogStale is present (true) only while a catalog is served from a
	// stale cache or none; the UI may show it, and it is absent otherwise.
	if catalogStale {
		state["catalogStale"] = true
	}
	return state
}

// kickCatalogRefresh starts a background refresh of the OpenCode model list
// and of the docs catalog when either is not fresh. It never waits. The result
// reports whether either catalog is stale now.
func (s *Server) kickCatalogRefresh() bool {
	if s.opts.Client == nil {
		return false
	}
	_, modelsFresh := s.opts.Client.CachedModels()
	if !modelsFresh {
		s.refresh.start("models", func() {
			ctx, cancel := context.WithTimeout(context.Background(), backgroundRefreshTimeout)
			defer cancel()
			_, _ = s.opts.Client.Models(ctx)
		})
	}
	_, docsFresh := upstream.PeekGoDocs()
	if !docsFresh {
		s.refresh.start("docs", func() {
			ctx, cancel := context.WithTimeout(context.Background(), backgroundRefreshTimeout)
			defer cancel()
			_, _ = s.opts.Client.GoDocs(ctx)
		})
	}
	if c := s.opts.Command; c != nil && c.CatalogDue() {
		if keys := enabledKeys(s.opts.Live.Get().Accounts, config.ProviderCommandCode); len(keys) > 0 {
			s.refresh.start("commandcode", func() {
				ctx, cancel := context.WithTimeout(context.Background(), backgroundRefreshTimeout)
				defer cancel()
				_ = c.RefreshCatalog(ctx, keys)
			})
		}
	}
	return !modelsFresh || !docsFresh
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
	if docs, _ := upstream.PeekGoDocs(); docs != nil && len(docs.Models) > 0 {
		out := make(map[string]modelCatalogView, len(docs.Models))
		for id, m := range docs.Models {
			out[id] = modelCatalogView{
				DisplayName:   m.DisplayName,
				Endpoint:      m.Endpoint,
				SDKPackage:    m.SDKPackage,
				Protocol:      m.Protocol,
				Tiers:         m.Tiers,
				ContextWindow: config.FactsFor(config.ProviderOpenCode, id).ContextWindow,
				Vision:        config.VisionCapable(config.ProviderOpenCode, id),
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
			Protocol:      string(config.ProtocolOf(config.ProviderOpenCode, id)),
			Tiers:         []upstream.PriceTier{{In: p.In, Out: p.Out, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite, U: p.U}},
			ContextWindow: config.FactsFor(config.ProviderOpenCode, id).ContextWindow,
			Vision:        config.VisionCapable(config.ProviderOpenCode, id),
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
	if docs, _ := upstream.PeekGoDocs(); docs != nil {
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
	models, _ := s.opts.Client.CachedModels()
	if models == nil {
		return nil
	}
	out := make(map[string]string, len(models))
	for _, m := range models {
		out[m.ID] = string(config.ProtocolOf(config.ProviderOpenCode, m.ID))
	}
	// Docs-derived protocols win when available (they are the verified
	// endpoint mapping for each model).
	if docs, _ := upstream.PeekGoDocs(); docs != nil {
		for id, m := range docs.Models {
			out[id] = m.Protocol
		}
	}
	return out
}

func (s *Server) modelIDs() []string {
	models, _ := s.opts.Client.CachedModels()
	if models == nil {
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
	if models, _ := s.opts.Client.CachedModels(); models != nil {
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
	if models, _ := s.opts.Client.CachedModels(); models != nil {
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

// quotaForecast computes, from the current readings, when each window is full
// on every account that has it, and when no account can serve at all (the same
// time on every window: any full window or a bench takes an account out). It is
// shared by /api/state, the phone API and the DSH quota plugin so they agree.
func quotaForecast(accts []accounts.Account, now time.Time) map[string]any {
	var windows []usagepool.AccountWindows
	for _, a := range accts {
		if a.Enabled && !a.Invalid {
			windows = append(windows, usagepool.Readings(a, now))
		}
	}
	allOut, allOutUntil, out := usagepool.AllOutAt(windows, now)
	m := usagepool.Pool(windows, now)
	slots := map[string]any{}
	for _, x := range []struct {
		key  string
		slot usagepool.Slot
		m    usagepool.Meter
	}{{"rolling", usagepool.Rolling, m.Rolling}, {"weekly", usagepool.Weekly, m.Weekly}, {"monthly", usagepool.Monthly, m.Monthly}} {
		if !x.m.Present {
			continue
		}
		e := map[string]any{"percent": x.m.Percent, "limited": x.m.Limited}
		if !x.m.ResetsAt.IsZero() {
			e["resetsAt"] = x.m.ResetsAt.UTC().Format(time.RFC3339)
		}
		if at, ok := usagepool.PoolFullAt(windows, x.slot, now); ok {
			e["fullAt"] = at.UTC().Format(time.RFC3339)
		}
		if out {
			e["allOutAt"] = allOut.UTC().Format(time.RFC3339)
			e["allOutUntil"] = allOutUntil.UTC().Format(time.RFC3339)
		}
		slots[x.key] = e
	}
	return slots
}
