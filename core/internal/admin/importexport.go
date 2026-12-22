package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// exportConfigView is the sanitized on-disk config shape shipped by
// GET /api/export/config. Account keys are omitted unless the caller passed
// ?keys=1 (a round-trip via POST /api/import/config needs them — the import
// rejects accounts with empty keys). User token hashes are never exported.
type exportConfigView struct {
	Version  int                  `json:"version"`
	Accounts []config.Account     `json:"accounts"`
	Users    []exportUserView     `json:"users,omitempty"`
	Routing  []config.RoutingRule `json:"routing"`
	// Groups is always emitted (possibly []): an absent field marks a document
	// from before groups were exported, which keeps the current groups.
	Groups       []config.ProviderGroup `json:"groups"`
	Settings     config.Settings        `json:"settings"`
	Prices       config.PriceTable      `json:"prices"`
	Exported     time.Time              `json:"exportedAt"`
	KeysIncluded bool                   `json:"keysIncluded"`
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
	if includeKeys && !s.requireKeyAccess(w, r) {
		return
	}
	cfg := s.opts.Live.Get()

	view := exportConfigView{
		Version:      cfg.Version,
		Routing:      cfg.Routing,
		Settings:     exportSettings(cfg.Settings),
		Prices:       cfg.Prices,
		Exported:     time.Now().UTC(),
		KeysIncluded: includeKeys,
	}
	if len(view.Prices) == 0 {
		view.Prices = config.DefaultPriceTable()
	}
	view.Groups = append([]config.ProviderGroup{}, cfg.Groups...)
	for _, a := range cfg.Accounts {
		ac := config.Account{ID: a.ID, Name: a.Name, Enabled: a.Enabled, Provider: a.Provider}
		if includeKeys {
			ac.Key = a.Key
			ac.ControlKey = a.ControlKey
		}
		if a.VPN != nil {
			// Redacted VPN block: the OpenVPN profile (it can embed keys) and
			// the password are only exported with ?keys=1.
			ac.VPN = &config.AccountVPNConfig{Enabled: a.VPN.Enabled, AuthUser: a.VPN.AuthUser}
			if includeKeys {
				ac.VPN.OVPN = a.VPN.OVPN
				ac.VPN.AuthPass = a.VPN.AuthPass
			}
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
	defer func() { _ = r.Body.Close() }()
	incoming := &config.Config{}
	if err := json.Unmarshal(body, incoming); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid config JSON: " + err.Error()})
		return
	}
	// Secrets, token hashes, device tokens and groups missing from the document
	// are taken from the current config (see mergeImported). Admin credentials
	// are replaced only when the document carries them.
	cur := s.opts.Live.Get()
	incoming = mergeImported(cur, incoming, incoming.AdminAuth != nil)
	// Normalize after the merge (it drops users without a token hash, which
	// the merge has just restored where the current config had one).
	incoming.Normalize()
	if err := incoming.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid config: " + err.Error()})
		return
	}
	// Runtime-only wiring is never persisted, so an imported document cannot
	// carry it. Preserve it across the swap (otherwise an import silently
	// disconnects Open-Design).
	if cur != nil {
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
	if s.opts.OnSettingsChanged != nil {
		s.opts.OnSettingsChanged(cfg.Settings)
	}
	s.closeStaleDSHGateways()
	s.publish(proxy.EventConfigChanged, "", "config imported")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": len(cfg.Accounts), "users": len(cfg.Users)})
}

// mergeImported fills the blank secrets and omitted sections of an imported
// document from the current config. A sanitized export omits the proxy token,
// the push secrets, the global VPN password, account keys (keys=0), VPN profiles and
// passwords (keys=0), user token hashes, device API tokens and admin
// credentials; importing such a document must not wipe them. A value the
// document does provide always wins. replaceAdminAuth controls whether the
// document's admin credentials replace the current web login.
func mergeImported(cur, in *config.Config, replaceAdminAuth bool) *config.Config {
	if cur == nil || in == nil {
		return in
	}
	if in.Settings.ProxyToken == "" {
		in.Settings.ProxyToken = cur.Settings.ProxyToken
	}
	if cur.Settings.Push != nil {
		if in.Settings.Push == nil {
			p := *cur.Settings.Push
			in.Settings.Push = &p
		} else {
			keepPushSecrets(cur.Settings.Push, in.Settings.Push, func(string) bool { return false })
		}
	}
	if cur.Settings.GlobalVPN != nil {
		if in.Settings.GlobalVPN == nil {
			gv := *cur.Settings.GlobalVPN
			in.Settings.GlobalVPN = &gv
		} else {
			if in.Settings.GlobalVPN.AuthPass == "" {
				in.Settings.GlobalVPN.AuthPass = cur.Settings.GlobalVPN.AuthPass
			}
			if in.Settings.GlobalVPN.AuthUser == "" {
				in.Settings.GlobalVPN.AuthUser = cur.Settings.GlobalVPN.AuthUser
			}
		}
	}

	curAccounts := make(map[string]config.Account, len(cur.Accounts))
	for _, a := range cur.Accounts {
		curAccounts[a.ID] = a
	}
	for i := range in.Accounts {
		a := &in.Accounts[i]
		c, ok := curAccounts[a.ID]
		if !ok {
			continue
		}
		if a.Key == "" {
			a.Key = c.Key
		}
		if a.ControlKey == "" {
			a.ControlKey = c.ControlKey
		}
		if c.VPN != nil {
			if a.VPN == nil {
				v := *c.VPN
				a.VPN = &v
			} else {
				if a.VPN.OVPN == "" {
					a.VPN.OVPN = c.VPN.OVPN
				}
				if a.VPN.AuthPass == "" {
					a.VPN.AuthPass = c.VPN.AuthPass
				}
				if a.VPN.AuthUser == "" {
					a.VPN.AuthUser = c.VPN.AuthUser
				}
			}
		}
	}

	curUsers := make(map[string]config.User, len(cur.Users))
	for _, u := range cur.Users {
		curUsers[u.ID] = u
	}
	for i := range in.Users {
		u := &in.Users[i]
		c, ok := curUsers[u.ID]
		if u.TokenHash == "" && ok {
			u.TokenHash = c.TokenHash
		}
		// opencode sign-ins are never exported and never taken from a
		// document: they belong to the PCs this GoProxy signed in.
		u.ConsoleTokens = nil
		if ok {
			u.ConsoleTokens = append([]config.ConsoleToken(nil), c.ConsoleTokens...)
		}
	}

	// Remote PCs and GoProxy's SSH key are left out of exports on purpose and
	// must never come from a document: a planted identity would end up in a
	// PC's authorized_keys. Keep this GoProxy's own.
	in.Machines = append([]config.Machine(nil), cur.Machines...)
	// MCP keys and the MCP switch are never taken from a document (an import
	// neither adds nor changes them).
	in.MCPKeys = cloneMCPKeys(cur.MCPKeys)
	in.Settings.MCP = nil
	if cur.Settings.MCP != nil {
		m := *cur.Settings.MCP
		in.Settings.MCP = &m
	}
	// A document must not send the backups to another folder.
	in.Settings.NightlyBackup = nil
	if cur.Settings.NightlyBackup != nil {
		n := *cur.Settings.NightlyBackup
		in.Settings.NightlyBackup = &n
	}
	if cur.SSHIdentity != nil {
		id := *cur.SSHIdentity
		in.SSHIdentity = &id
	} else {
		in.SSHIdentity = nil
	}

	if in.Groups == nil {
		in.Groups = append([]config.ProviderGroup(nil), cur.Groups...)
	}
	// Device API tokens are never exported; a document without them keeps the
	// current ones (an import must not lock out the phone app).
	if in.APITokens == nil {
		in.APITokens = cur.APITokens
	}
	if !replaceAdminAuth {
		in.AdminAuth = cur.AdminAuth
	}
	return in
}

// exportSettings is the settings as exported: secrets blanked, and the MCP
// switch and the nightly backup left out (an import never takes them).
func exportSettings(s config.Settings) config.Settings {
	s = redactSecretSettings(s)
	s.MCP = nil
	s.NightlyBackup = nil
	return s
}

func cloneMCPKeys(keys []config.MCPKey) []config.MCPKey {
	out := make([]config.MCPKey, 0, len(keys))
	for _, k := range keys {
		k.Machines = append([]string(nil), k.Machines...)
		out = append(out, k)
	}
	return out
}
