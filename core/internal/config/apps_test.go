package config

import "testing"

// An app without an id would take the place of the PC's DSH page.
func TestValidateApps(t *testing.T) {
	for name, c := range map[string]struct {
		apps []PCApp
		ok   bool
	}{
		"none":      {nil, true},
		"two":       {[]PCApp{{ID: "a", Name: "Shop", Port: 1}, {ID: "b", Port: 65535, GatewayPort: 4890}}, true},
		"no id":     {[]PCApp{{Port: 5173}}, false},
		"same id":   {[]PCApp{{ID: "a", Port: 1}, {ID: "a", Port: 2}}, false},
		"no port":   {[]PCApp{{ID: "a"}}, false},
		"port high": {[]PCApp{{ID: "a", Port: 65536}}, false},
	} {
		cfg := New()
		cfg.Machines = []Machine{{ID: "pc1", Name: "i5", Host: "192.0.2.1", Port: 22, User: "u", Apps: c.apps}}
		if err := cfg.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCloneKeepsAppsApart(t *testing.T) {
	cfg := New()
	cfg.Machines = []Machine{{ID: "pc1", Name: "i5", Host: "192.0.2.1", Port: 22, User: "u", Apps: []PCApp{{ID: "a", Port: 1}}}}
	live := NewLiveConfig(cfg)
	before := live.Get()
	if _, err := live.Update(func(c *Config) error { c.Machines[0].Apps[0].GatewayPort = 4890; return nil }); err != nil {
		t.Fatal(err)
	}
	if before.Machines[0].Apps[0].GatewayPort != 0 {
		t.Error("a change reached the old config")
	}
}
