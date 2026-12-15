package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// canonical returns the JSON form of a config, used to compare round trips.
func canonical(t *testing.T, c *Config) string {
	t.Helper()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

func TestSaveConcurrentNeverTorn(t *testing.T) {
	// Plaintext: 8 writers x 50 rounds (the full stress shape).
	t.Run("plaintext", func(t *testing.T) { runConcurrentSaves(t, "", 8, 50) })
	// Encrypted: Argon2id per load makes the full shape slow under -race.
	t.Run("encrypted", func(t *testing.T) { runConcurrentSaves(t, "pw-test", 4, 10) })
}

func runConcurrentSaves(t *testing.T, pw string, writers, rounds int) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")

	small := New()
	small.Accounts = []Account{{ID: "a1", Name: "one", Key: "sk-test-1", Enabled: true}}
	big := New()
	for i := 0; i < 40; i++ {
		big.Accounts = append(big.Accounts, Account{
			ID: fmt.Sprintf("acct-%03d", i), Name: "n", Key: fmt.Sprintf("sk-test-%03d", i), Enabled: true,
		})
	}

	var wg sync.WaitGroup
	errs := make(chan error, writers*rounds)
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				c := small
				if (g+r)%2 == 0 {
					c = big
				}
				if err := c.Save(path, pw); err != nil {
					errs <- err
					return
				}
				got, err := Load(path, pw)
				if err != nil {
					errs <- fmt.Errorf("load after save: %w", err)
					return
				}
				if n := len(got.Accounts); n != 1 && n != 40 {
					errs <- fmt.Errorf("torn config: %d accounts", n)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestSaveKeepsBackupOfPreviousFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	first := New()
	first.Accounts = []Account{{ID: "a1", Name: "first", Key: "sk-test-1", Enabled: true}}
	if err := first.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	second := New()
	second.Accounts = []Account{{ID: "a2", Name: "second", Key: "sk-test-2", Enabled: true}}
	if err := second.Save(path, ""); err != nil {
		t.Fatal(err)
	}
	bak, err := Load(path+".bak", "")
	if err != nil {
		t.Fatalf("backup unreadable: %v", err)
	}
	if len(bak.Accounts) != 1 || bak.Accounts[0].ID != "a1" {
		t.Fatalf("backup is not the previous config: %+v", bak.Accounts)
	}
}

func TestLiveUpdateDoesNotMutateSnapshots(t *testing.T) {
	c := New()
	c.Accounts = []Account{
		{ID: "a1", Name: "one", Key: "sk-test-1", Enabled: true},
		{ID: "a2", Name: "two", Key: "sk-test-2", Enabled: true},
	}
	c.Routing = []RoutingRule{{Model: "*", Chain: []string{"a1", "a2"}}}
	c.Settings.RedactPatterns = []string{"x-[0-9]+"}
	c.Settings.AllowedHosts = []string{"example.invalid"}
	c.Users = []User{{ID: "u1", Name: "u", TokenHash: "h1", Enabled: true, AllowedModels: []string{"m1"}}}
	live := NewLiveConfig(c)

	snap := live.Get()
	if _, err := live.Update(func(cfg *Config) error {
		cfg.Accounts = cfg.Accounts[:1]
		cfg.Routing[0].Chain[0] = "mutated"
		cfg.Settings.RedactPatterns[0] = "mutated"
		cfg.Users[0].AllowedModels[0] = "mutated"
		return nil
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := snap.Routing[0].Chain; got[0] != "a1" || got[1] != "a2" {
		t.Fatalf("snapshot routing chain mutated: %v", got)
	}
	if snap.Settings.RedactPatterns[0] != "x-[0-9]+" {
		t.Fatalf("snapshot redact pattern mutated")
	}
	if snap.Users[0].AllowedModels[0] != "m1" {
		t.Fatalf("snapshot user allow-list mutated")
	}
	if len(snap.Accounts) != 2 {
		t.Fatalf("snapshot accounts changed")
	}
}

func TestLiveUpdateReturnsCopy(t *testing.T) {
	c := New()
	c.Accounts = []Account{{ID: "a1", Name: "one", Key: "sk-test-1", Enabled: true}}
	live := NewLiveConfig(c)
	ret, err := live.Update(func(cfg *Config) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ret.Accounts[0].Name = "changed-by-caller"
	ret.Routing = append(ret.Routing, RoutingRule{Model: "x", Chain: []string{"a1"}})
	if cur := live.Get(); cur.Accounts[0].Name != "one" || len(cur.Routing) != 0 {
		t.Fatalf("Update returned the live pointer: %+v", cur.Accounts)
	}
}

func TestNormalizeAssignsMissingIDs(t *testing.T) {
	c := New()
	c.Accounts = []Account{{Name: "Work", Key: "sk-test-1", Enabled: true}}
	c.Users = []User{{Name: "Alice", TokenHash: "hash-alice", Enabled: true}}
	c.Normalize()
	if len(c.Accounts) != 1 {
		t.Fatalf("id-less account dropped: %+v", c.Accounts)
	}
	if !accountIDPattern.MatchString(c.Accounts[0].ID) {
		t.Fatalf("generated account id invalid: %q", c.Accounts[0].ID)
	}
	if len(c.Users) != 1 || c.Users[0].ID == "" {
		t.Fatalf("id-less user dropped or without id: %+v", c.Users)
	}
}

func TestNormalizeIDsStableAcrossLoads(t *testing.T) {
	build := func() *Config {
		c := New()
		c.Accounts = []Account{
			{Name: "Work", Key: "sk-test-1", Enabled: true},                  // empty id
			{ID: "my account", Name: "Bad", Key: "sk-test-2", Enabled: true}, // invalid id
		}
		c.Users = []User{{Name: "Alice", TokenHash: "hash-alice", Enabled: true}}
		c.Routing = []RoutingRule{{Model: "*", Chain: []string{"my account", "ghost"}}}
		c.Groups = []ProviderGroup{{Name: "Pool", Accounts: []string{"my account"}, Enabled: true}}
		return c
	}
	a := build().Normalize()
	b := build().Normalize()
	if canonical(t, a) != canonical(t, b) {
		t.Fatalf("normalization is not deterministic:\n%s\n%s", canonical(t, a), canonical(t, b))
	}
	// References follow the renamed account (no silent drop of the chain).
	badID := a.Accounts[1].ID
	if badID == "my account" || !accountIDPattern.MatchString(badID) {
		t.Fatalf("invalid id not replaced: %q", badID)
	}
	if len(a.Routing) != 1 || len(a.Routing[0].Chain) != 1 || a.Routing[0].Chain[0] != badID {
		t.Fatalf("routing chain not remapped: %+v", a.Routing)
	}
	if len(a.Groups) != 1 || len(a.Groups[0].Accounts) != 1 || a.Groups[0].Accounts[0] != badID {
		t.Fatalf("group membership not remapped: %+v", a.Groups)
	}
	// Re-normalizing a normalized config is a no-op.
	if canonical(t, a.Normalize()) != canonical(t, b.Normalize()) {
		t.Fatalf("second normalize changed ids")
	}
}

func TestNormalizeDropsOnlyDuplicateIDs(t *testing.T) {
	c := New()
	c.Accounts = []Account{
		{ID: "a1", Name: "first", Key: "sk-test-1", Enabled: true},
		{ID: "a1", Name: "dup", Key: "sk-test-9", Enabled: true},
		{ID: "a2", Name: "second", Key: "sk-test-2", Enabled: true},
	}
	c.Routing = []RoutingRule{{Model: "*", Chain: []string{"a1", "a2"}}}
	c.Normalize()
	if len(c.Accounts) != 2 || c.Accounts[0].Name != "first" || c.Accounts[1].ID != "a2" {
		t.Fatalf("duplicate handling wrong: %+v", c.Accounts)
	}
	if got := c.Routing[0].Chain; len(got) != 2 {
		t.Fatalf("routing chain lost members: %v", got)
	}
}

func TestLoadLegacyPlaintextConfig(t *testing.T) {
	path := filepath.Join("testdata", "config_legacy_plain.json")
	cfg, err := Load(path, "")
	if err != nil {
		t.Fatalf("legacy config: %v", err)
	}
	if len(cfg.Accounts) != 2 || cfg.Accounts[0].ID != "acct-416793" || cfg.Accounts[1].ID != "od1" {
		t.Fatalf("legacy accounts/ids changed: %+v", cfg.Accounts)
	}
	if cfg.Accounts[0].Provider != ProviderOpenCode {
		t.Fatalf("legacy provider default not applied: %q", cfg.Accounts[0].Provider)
	}
	if cfg.Routing[0].Chain[0] != "acct-416793" || len(cfg.Routing[0].Chain) != 2 {
		t.Fatalf("legacy routing chain changed: %+v", cfg.Routing)
	}
	out := filepath.Join(t.TempDir(), "config.json")
	if err := cfg.Save(out, "pw-test"); err != nil {
		t.Fatal(err)
	}
	back, err := Load(out, "pw-test")
	if err != nil {
		t.Fatal(err)
	}
	if canonical(t, back) != canonical(t, cfg) {
		t.Fatalf("legacy config not preserved by save/load")
	}
}

// TestExportShapedConfigRoundTrip loads a config shaped like the current
// export (provider groups, routing, users, device API tokens, peak hours,
// cache guard, redaction, webhook, prices, admin auth), saves it encrypted
// and in plaintext, and checks that nothing is lost or re-identified.
func TestExportShapedConfigRoundTrip(t *testing.T) {
	src := filepath.Join("testdata", "config_export_shape.json")
	cfg, err := Load(src, "")
	if err != nil {
		t.Fatalf("export-shaped config: %v", err)
	}
	for _, id := range []string{"acct-a1b2c3", "acct-d4e5f6", "acct-cc0001", "od-control-1"} {
		found := false
		for _, a := range cfg.Accounts {
			found = found || a.ID == id
		}
		if !found {
			t.Fatalf("account %s lost or re-identified", id)
		}
	}
	if len(cfg.Users) != 1 || cfg.Users[0].ID != "user-alice0001" || cfg.Users[0].TPM != 90000 {
		t.Fatalf("user lost or changed: %+v", cfg.Users)
	}
	if len(cfg.APITokens) != 1 || cfg.APITokens[0].ID != "dev-phone01" {
		t.Fatalf("device token lost: %+v", cfg.APITokens)
	}
	if len(cfg.Groups) != 1 || cfg.Groups[0].ID != "grp-pool0001" || len(cfg.Groups[0].Accounts) != 2 {
		t.Fatalf("group lost: %+v", cfg.Groups)
	}
	if len(cfg.Routing) != 2 || cfg.Routing[0].Chain[0] != "acct-cc0001" {
		t.Fatalf("routing lost: %+v", cfg.Routing)
	}
	if cfg.Settings.PeakHours == nil || !cfg.Settings.PeakHours.PauseNewSessions || cfg.Settings.CacheGuard == nil {
		t.Fatalf("settings lost: peakHours/cacheGuard")
	}

	want := canonical(t, cfg)
	dir := t.TempDir()
	for _, pw := range []string{"", "pw-test"} {
		out := filepath.Join(dir, fmt.Sprintf("config-%d.json", len(pw)))
		if err := cfg.Save(out, pw); err != nil {
			t.Fatalf("save (pw=%q): %v", pw, err)
		}
		back, err := Load(out, pw)
		if err != nil {
			t.Fatalf("reload (pw=%q): %v", pw, err)
		}
		if got := canonical(t, back); got != want {
			t.Fatalf("round trip lost data (pw=%q):\nwant %s\n got %s", pw, want, got)
		}
	}
}

// TestCloneConfigSharesNoMemory walks every field reflectively so that a
// future slice or pointer field cannot be silently shared between snapshots.
func TestCloneConfigSharesNoMemory(t *testing.T) {
	src := mustLoadExportShape(t)
	cp := cloneConfig(src)
	if p := sharedPath(reflect.ValueOf(src), reflect.ValueOf(cp), "cfg"); p != "" {
		t.Fatalf("clone shares memory with source at %s", p)
	}
}

func mustLoadExportShape(t *testing.T) *Config {
	t.Helper()
	cfg, err := Load(filepath.Join("testdata", "config_export_shape.json"), "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// sharedPath returns the path of the first slice, map or pointer that is
// reachable from both a and b, or "" when none is shared.
func sharedPath(a, b reflect.Value, path string) string {
	switch a.Kind() {
	case reflect.Ptr:
		if a.IsNil() || b.IsNil() {
			return ""
		}
		if a.Pointer() == b.Pointer() {
			return path
		}
		return sharedPath(a.Elem(), b.Elem(), path)
	case reflect.Slice:
		if a.IsNil() || b.IsNil() || a.Len() == 0 {
			return ""
		}
		if a.Pointer() == b.Pointer() {
			return path
		}
		for i := 0; i < a.Len() && i < b.Len(); i++ {
			if p := sharedPath(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i)); p != "" {
				return p
			}
		}
	case reflect.Map:
		if a.IsNil() || b.IsNil() {
			return ""
		}
		if a.Pointer() == b.Pointer() {
			return path
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if p := sharedPath(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name); p != "" {
				return p
			}
		}
	case reflect.Interface:
		if !a.IsNil() && !b.IsNil() {
			return sharedPath(a.Elem(), b.Elem(), path)
		}
	}
	return ""
}
