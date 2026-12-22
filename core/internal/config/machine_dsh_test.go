package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// config.json written by 1.0.x: dshLocalOnly is there only when it is on. A
// load and save keeps both PCs as they were, so an update (or going back to
// the older GoProxy) never moves a DSH web UI on or off the network.
func TestMachineDSHLocalOnlyRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	cfg := New()
	cfg.Machines = []Machine{{ID: "lan", Name: "A", Host: "192.168.1.5", Port: 22, User: "u"},
		{ID: "local", Name: "B", Host: "192.168.1.6", Port: 22, User: "u"}}
	if err := cfg.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "dsh") {
		t.Fatalf("a PC without DSH settings writes them: %s", raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["machines"].([]any)[1].(map[string]any)["dshLocalOnly"] = true
	old, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c, err := Load(path, "")
		if err != nil {
			t.Fatal(err)
		}
		if c.Machines[0].DSHLocalOnly || !c.Machines[1].DSHLocalOnly {
			t.Fatalf("local-only = %v, %v; want false, true", c.Machines[0].DSHLocalOnly, c.Machines[1].DSHLocalOnly)
		}
		if err := c.Save(path, ""); err != nil {
			t.Fatal(err)
		}
	}
}
