package admin

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/mcp"
)

// mcpKeyPrefix marks MCP keys so they are recognizable in logs and config.
const mcpKeyPrefix = "gpm_"

// newMCPKey returns a fresh "gpm_" + base64url(32 random bytes) secret.
func newMCPKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return mcpKeyPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// mcpDisabled answers the MCP routes when no handler is wired.
func (s *Server) mcpDisabled(w http.ResponseWriter) bool {
	if s.opts.MCP == nil || s.opts.Machines == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "MCP server disabled"})
		return true
	}
	return false
}

// handleMCP implements GET /api/mcp (state) and PUT /api/mcp (switch).
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.mcpDisabled(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.mcpState(r))
	case http.MethodPut:
		var body struct {
			Enabled  *bool  `json:"enabled"`
			Password string `json:"password"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if body.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "enabled is required"})
			return
		}
		on := *body.Enabled
		password := body.Password
		body.Password = ""
		if on && !s.requireRecentPassword(w, r, password) {
			return
		}
		cur := s.opts.Live.Get()
		if _, err := s.opts.Live.Update(func(c *config.Config) error {
			c.Settings.MCP = &config.MCPSettings{Enabled: on}
			return nil
		}); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if !on && cur.Settings.MCP != nil && cur.Settings.MCP.Enabled {
			// Switching off ends every running call and job and takes back the
			// SSH lines.
			s.opts.MCP.EndCalls("")
			s.opts.Machines.EndAccess("")
		}
		if err := s.persistConfig(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save config"})
			return
		}
		writeJSON(w, http.StatusOK, s.mcpState(r))
	default:
		methodNotAllowed(w, "GET, PUT")
	}
}

// mcpState is the body of GET /api/mcp. It never holds a key.
func (s *Server) mcpState(r *http.Request) map[string]any {
	cfg := s.opts.Live.Get()
	keys := make([]map[string]any, 0, len(cfg.MCPKeys))
	for _, k := range cfg.MCPKeys {
		machines := append([]string{}, k.Machines...)
		keys = append(keys, map[string]any{
			"id":          k.ID,
			"name":        k.Name,
			"machines":    machines,
			"allMachines": k.AllMachines,
			"createdAt":   k.CreatedAt,
			"lastUsed":    timeOrEmpty(s.opts.MCP.LastUsed(k.ID)),
			"active":      s.opts.MCP.Running(k.ID) > 0,
		})
	}
	return map[string]any{
		"enabled": cfg.Settings.MCP != nil && cfg.Settings.MCP.Enabled,
		"url":     mcpURL(cfg, r),
		"keys":    keys,
	}
}

// handleMCPHistory implements GET /api/mcp/history?pc=&key=&limit=200: the
// saved tool calls, newest first. pc and key are ids.
func (s *Server) handleMCPHistory(w http.ResponseWriter, r *http.Request) {
	if s.mcpDisabled(w) {
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	q := r.URL.Query()
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit <= 0 {
		limit = 200
	}
	page, err := s.opts.MCP.History().List(q.Get("pc"), q.Get("key"), min(limit, mcp.HistoryListMax))
	if err != nil {
		s.log.Printf("WARN admin: MCP history: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func timeOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// mcpURL is the address the MCP client uses: the opencode public URL when set,
// else the host the request came in on with the proxy port.
func mcpURL(cfg *config.Config, r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(cfg.Settings.Opencode.PublicURL), "/"); pub != "" {
		return pub + "/mcp"
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("http://%s:%d/mcp", host, cfg.Settings.ProxyPort)
}

// handleMCPKeys implements POST /api/mcp/keys: a new key, shown once.
func (s *Server) handleMCPKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.mcpDisabled(w) {
		return
	}
	var body struct {
		Name        string   `json:"name"`
		Machines    []string `json:"machines"`
		AllMachines bool     `json:"allMachines"`
		Password    string   `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	password := body.Password
	body.Password = ""
	if !s.requireRecentPassword(w, r, password) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if err := checkMCPName(name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if body.AllMachines && len(body.Machines) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": errAllAndList})
		return
	}
	if !s.machinesExist(body.Machines) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "machine not found"})
		return
	}
	id, err := newAPITokenID()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not create key"})
		return
	}
	key, err := newMCPKey()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not create key"})
		return
	}
	machines := uniqueList(body.Machines)
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		for _, k := range c.MCPKeys {
			if k.Name == name {
				return fmt.Errorf("a key named %q already exists", name)
			}
		}
		c.MCPKeys = append(c.MCPKeys, config.MCPKey{
			ID: id, Name: name, Hash: config.HashMCPKey(key),
			CreatedAt: time.Now().UTC().Format(time.RFC3339), Machines: machines,
			AllMachines: body.AllMachines,
		})
		return nil
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := s.persistConfig(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save config"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": name, "machines": machines, "allMachines": body.AllMachines, "key": key})
}

// handleMCPKeyItem implements PATCH (name, PCs) and DELETE for one key.
func (s *Server) handleMCPKeyItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch && r.Method != http.MethodDelete {
		methodNotAllowed(w, "PATCH, DELETE")
		return
	}
	if s.mcpDisabled(w) {
		return
	}
	id := r.PathValue("id")
	cur := s.opts.Live.Get()
	var key config.MCPKey
	found := false
	for _, k := range cur.MCPKeys {
		if k.ID == id {
			key, found = k, true
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "key not found"})
		return
	}
	if r.Method == http.MethodDelete {
		if _, err := s.opts.Live.Update(func(c *config.Config) error {
			kept := c.MCPKeys[:0]
			for _, k := range c.MCPKeys {
				if k.ID != id {
					kept = append(kept, k)
				}
			}
			c.MCPKeys = kept
			return nil
		}); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// After the key is gone from the config, so that no call slips through.
		s.opts.MCP.EndCalls(id)
		s.opts.Machines.EndAccess(id)
		if err := s.persistConfig(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save config"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var body struct {
		Name        *string   `json:"name"`
		Machines    *[]string `json:"machines"`
		AllMachines *bool     `json:"allMachines"`
		Password    string    `json:"password"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	password := body.Password
	body.Password = ""
	newName := key.Name
	if body.Name != nil {
		newName = strings.TrimSpace(*body.Name)
		if err := checkMCPName(newName); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	newMachines := key.Machines
	newAll := key.AllMachines
	if body.AllMachines != nil {
		newAll = *body.AllMachines
	}
	if body.Machines != nil {
		if !s.machinesExist(*body.Machines) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "machine not found"})
			return
		}
		newMachines = uniqueList(*body.Machines)
	}
	// (An all-PCs key has no list, so going back to a list without one means
	// no PC.)
	if newAll {
		if body.Machines != nil && len(newMachines) > 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": errAllAndList})
			return
		}
		newMachines = nil
	}
	// Reaching more PCs needs the password, like creating a key: turning on
	// all PCs, or adding a PC to a list.
	widens := newAll && !key.AllMachines
	for _, m := range newMachines {
		if !key.AllMachines && !contains(key.Machines, m) {
			widens = true
		}
	}
	if widens && !s.requireRecentPassword(w, r, password) {
		return
	}
	// The PCs the key had and no longer has: every PC there is when it leaves
	// all PCs, otherwise the ones taken out of its list.
	var removed []string
	if !newAll {
		had := key.Machines
		if key.AllMachines {
			had = nil
			for _, m := range s.opts.Live.Get().Machines {
				had = append(had, m.ID)
			}
		}
		for _, m := range had {
			if !contains(newMachines, m) {
				removed = append(removed, m)
			}
		}
	}
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		for _, k := range c.MCPKeys {
			if k.ID != id && k.Name == newName {
				return fmt.Errorf("a key named %q already exists", newName)
			}
		}
		for i := range c.MCPKeys {
			if c.MCPKeys[i].ID == id {
				c.MCPKeys[i].Name = newName
				c.MCPKeys[i].Machines = newMachines
				c.MCPKeys[i].AllMachines = newAll
			}
		}
		return nil
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if len(removed) > 0 {
		s.opts.MCP.EndCalls(id, removed...)
		s.opts.Machines.EndAccess(id, removed...)
	}
	if err := s.persistConfig(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not save config"})
		return
	}
	if newMachines == nil {
		newMachines = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": newName, "machines": newMachines, "allMachines": newAll})
}

// errAllAndList refuses a key for all PCs that also names PCs.
const errAllAndList = "a key is either for all PCs (allMachines) or for a list of PCs (machines), not both"

// checkMCPName keeps key names to 1 to 64 characters.
func checkMCPName(name string) error {
	if n := utf8.RuneCountInString(name); n < 1 || n > config.MaxMCPKeyNameLen {
		return fmt.Errorf("name is required (up to %d characters)", config.MaxMCPKeyNameLen)
	}
	return nil
}

// machinesExist reports whether every id is a Remote PC and the list has no
// duplicates.
func (s *Server) machinesExist(ids []string) bool {
	known := map[string]bool{}
	for _, m := range s.opts.Live.Get().Machines {
		known[m.ID] = true
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !known[id] || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func uniqueList(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func contains(list []string, x string) bool {
	for _, v := range list {
		if v == x {
			return true
		}
	}
	return false
}
