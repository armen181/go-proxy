package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mcpConfig() *Config {
	c := New()
	c.Machines = []Machine{{ID: "m1", Name: "A", Host: "a", Port: 22, User: "u"}, {ID: "m2", Name: "B", Host: "b", Port: 22, User: "u"}}
	c.MCPKeys = []MCPKey{{ID: "k1", Name: "laptop", Hash: HashMCPKey("gpm_secret-one"), CreatedAt: "2026-12-16T10:00:00Z", Machines: []string{"m1"}}}
	c.Settings.MCP = &MCPSettings{Enabled: true}
	return c
}

func TestMatchMCPKey(t *testing.T) {
	l := NewLiveConfig(mcpConfig())
	k, ok := l.MatchMCPKey("gpm_secret-one")
	if !ok || k.ID != "k1" || k.Name != "laptop" || len(k.Machines) != 1 {
		t.Fatalf("match = %+v %v", k, ok)
	}
	if _, ok := l.MatchMCPKey("gpm_secret-two"); ok {
		t.Fatal("wrong key matched")
	}
	if _, ok := l.MatchMCPKey(""); ok {
		t.Fatal("empty token matched")
	}
	// A device token never matches an MCP key, even with the same hash.
	if _, ok := l.MatchMCPKey(HashMCPKey("gpm_secret-one")); ok {
		t.Fatal("the hash matched as a token")
	}
	// The copy returned is independent of the live config.
	k.Machines[0] = "changed"
	again, _ := l.MatchMCPKey("gpm_secret-one")
	if again.Machines[0] != "m1" {
		t.Fatal("returned key shares its machine list with the config")
	}
}

func TestMCPKeyValidation(t *testing.T) {
	long := strings.Repeat("n", MaxMCPKeyNameLen+1)
	cases := map[string]func(c *Config){
		"empty name":        func(c *Config) { c.MCPKeys[0].Name = "" },
		"name too long":     func(c *Config) { c.MCPKeys[0].Name = long },
		"unknown PC":        func(c *Config) { c.MCPKeys[0].Machines = []string{"nope"} },
		"PC twice":          func(c *Config) { c.MCPKeys[0].Machines = []string{"m1", "m1"} },
		"no hash":           func(c *Config) { c.MCPKeys[0].Hash = "" },
		"duplicate name":    func(c *Config) { c.MCPKeys = append(c.MCPKeys, MCPKey{ID: "k2", Name: "laptop", Hash: "x"}) },
		"duplicate id":      func(c *Config) { c.MCPKeys = append(c.MCPKeys, MCPKey{ID: "k1", Name: "other", Hash: "x"}) },
		"more than 50 keys": func(c *Config) { addKeys(c, MaxMCPKeys) },
	}
	for name, mutate := range cases {
		c := mcpConfig()
		mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := mcpConfig()
	ok.MCPKeys[0].Name = strings.Repeat("ö", MaxMCPKeyNameLen)
	if err := ok.Validate(); err != nil {
		t.Fatalf("64-character name refused: %v", err)
	}
	fifty := mcpConfig()
	addKeys(fifty, MaxMCPKeys-1)
	if err := fifty.Validate(); err != nil {
		t.Fatalf("50 keys refused: %v", err)
	}
}

func addKeys(c *Config, n int) {
	for i := 0; i < n; i++ {
		c.MCPKeys = append(c.MCPKeys, MCPKey{ID: "x" + strings.Repeat("y", i), Name: "k" + strings.Repeat("z", i), Hash: "h"})
	}
}

func TestCloneCopiesMCP(t *testing.T) {
	c := mcpConfig()
	cp := cloneConfig(c)
	cp.MCPKeys[0].Machines[0] = "changed"
	cp.MCPKeys[0].Name = "changed"
	cp.Settings.MCP.Enabled = false
	if c.MCPKeys[0].Machines[0] != "m1" || c.MCPKeys[0].Name != "laptop" || !c.Settings.MCP.Enabled {
		t.Fatal("clone shares MCP state with the original")
	}
}

func TestMCPSurvivesSaveAndLoad(t *testing.T) {
	dir := t.TempDir()
	for _, password := range []string{"", "pw-for-encryption-1"} {
		path := filepath.Join(dir, "config-"+map[bool]string{true: "enc", false: "plain"}[password != ""]+".json")
		if err := mcpConfig().Save(path, password); err != nil {
			t.Fatal(err)
		}
		got, err := Load(path, password)
		if err != nil {
			t.Fatalf("load (password %q): %v", password, err)
		}
		if len(got.MCPKeys) != 1 || got.MCPKeys[0].Hash != HashMCPKey("gpm_secret-one") || got.MCPKeys[0].Machines[0] != "m1" {
			t.Fatalf("keys after load = %+v", got.MCPKeys)
		}
		if got.Settings.MCP == nil || !got.Settings.MCP.Enabled {
			t.Fatalf("switch after load = %+v", got.Settings.MCP)
		}
	}
}

func TestOldConfigWithoutMCPLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.json")
	if err := New().Save(path, ""); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.MCPKeys) != 0 || got.Settings.MCP != nil {
		t.Fatalf("defaults = %+v %+v", got.MCPKeys, got.Settings.MCP)
	}
}

func TestMCPKeyJSONOmitsEmptyFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.json")
	if err := New().Save(path, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data := string(raw)
	if strings.Contains(data, "mcpKeys") || strings.Contains(data, `"mcp"`) {
		t.Fatalf("empty MCP fields written: %s", data)
	}
}

// A key that names a PC which is gone loses it on load; GoProxy still starts.
func TestMCPKeyLosesUnknownPCsOnLoad(t *testing.T) {
	c := New()
	c.Machines = []Machine{{ID: "here", Name: "Here", Host: "192.168.1.2", User: "me"}}
	c.MCPKeys = []MCPKey{{ID: "k", Name: "k", Hash: HashMCPKey("gpm_x"), Machines: []string{"gone", "here"}}}
	c.Normalize()
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := c.MCPKeys[0].Machines; len(got) != 1 || got[0] != "here" {
		t.Errorf("machines = %v, want [here]", got)
	}
}
