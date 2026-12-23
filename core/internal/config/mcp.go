package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"slices"
	"unicode/utf8"
)

// MCP limits (spec: MCP server for Remote PCs).
const (
	MaxMCPKeys       = 50
	MaxMCPKeyNameLen = 64
)

// MCPSettings is the MCP server switch. It is changed only through PUT /api/mcp,
// never through the settings PUT or an import.
type MCPSettings struct {
	Enabled bool `json:"enabled"`
}

// MCPKey is one credential for the MCP server (/mcp on the proxy listener).
// Only a SHA-256 hash of the secret is stored; the plaintext is shown once at
// creation. Machines is the explicit list of Remote PCs the key may use;
// AllMachines instead lets it use every Remote PC there is at the time of a
// call, PCs added later included (Machines stays empty then).
type MCPKey struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Hash        string   `json:"hash"`
	CreatedAt   string   `json:"createdAt"`
	Machines    []string `json:"machines,omitempty"`
	AllMachines bool     `json:"allMachines,omitempty"`
}

// HashMCPKey returns the hex SHA-256 digest used to store an MCP key.
func HashMCPKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// MatchMCPKey returns a copy of the MCP key equal to token. The comparison
// runs on the hashes in constant time and does not stop at the first match.
func (l *LiveConfig) MatchMCPKey(token string) (MCPKey, bool) {
	if token == "" {
		return MCPKey{}, false
	}
	want := []byte(HashMCPKey(token))
	l.mu.RLock()
	defer l.mu.RUnlock()
	var match MCPKey
	found := false
	for _, k := range l.cfg.MCPKeys {
		if subtle.ConstantTimeCompare(want, []byte(k.Hash)) == 1 {
			match = k
			match.Machines = append([]string(nil), k.Machines...)
			found = true
		}
	}
	return match, found
}

// MCPKeyMayUse reports whether the MCP server is on and the key keyID may use
// the PC now.
func (c *Config) MCPKeyMayUse(keyID, machineID string) bool {
	return c.Settings.MCP != nil && c.Settings.MCP.Enabled &&
		slices.ContainsFunc(c.Machines, func(m Machine) bool { return m.ID == machineID }) &&
		slices.ContainsFunc(c.MCPKeys, func(k MCPKey) bool {
			return k.ID == keyID && (k.AllMachines || slices.Contains(k.Machines, machineID))
		})
}

// dropUnknownMCPMachines takes PCs that no longer exist out of the MCP keys. A
// hand-edited config must not keep GoProxy from starting, and less access is the
// safe way to repair it.
func (c *Config) dropUnknownMCPMachines() {
	known := make(map[string]bool, len(c.Machines))
	for _, m := range c.Machines {
		known[m.ID] = true
	}
	for i := range c.MCPKeys {
		kept := c.MCPKeys[i].Machines[:0]
		for _, id := range c.MCPKeys[i].Machines {
			if known[id] {
				kept = append(kept, id)
			}
		}
		c.MCPKeys[i].Machines = kept
	}
}

// validateMCPKeys checks the MCP keys against the machines of the config.
func (c *Config) validateMCPKeys() error {
	if len(c.MCPKeys) > MaxMCPKeys {
		return fmt.Errorf("at most %d MCP keys", MaxMCPKeys)
	}
	machines := make(map[string]bool, len(c.Machines))
	for _, m := range c.Machines {
		machines[m.ID] = true
	}
	ids := map[string]bool{}
	names := map[string]bool{}
	for _, k := range c.MCPKeys {
		if k.ID == "" || k.Hash == "" {
			return fmt.Errorf("MCP key without id or hash")
		}
		if ids[k.ID] {
			return fmt.Errorf("duplicate MCP key id %q", k.ID)
		}
		ids[k.ID] = true
		if n := utf8.RuneCountInString(k.Name); n < 1 || n > MaxMCPKeyNameLen {
			return fmt.Errorf("MCP key name must be 1 to %d characters", MaxMCPKeyNameLen)
		}
		if names[k.Name] {
			return fmt.Errorf("duplicate MCP key name %q", k.Name)
		}
		names[k.Name] = true
		if k.AllMachines && len(k.Machines) > 0 {
			return fmt.Errorf("MCP key %q has allMachines and a PC list; it can have only one", k.Name)
		}
		seen := map[string]bool{}
		for _, id := range k.Machines {
			if !machines[id] {
				return fmt.Errorf("MCP key %q names an unknown PC", k.Name)
			}
			if seen[id] {
				return fmt.Errorf("MCP key %q lists a PC twice", k.Name)
			}
			seen[id] = true
		}
	}
	return nil
}
