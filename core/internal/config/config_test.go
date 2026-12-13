package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testConfig() *Config {
	return New()
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	cfg := testConfig()
	cfg.Accounts = []Account{
		{ID: "a1", Name: "Work", Key: "sk-secret-key-value", Enabled: true},
		{ID: "a2", Name: "Personal", Key: "sk-another-key", Enabled: false},
	}
	cfg.Routing = []RoutingRule{{Model: "kimi-k3", Chain: []string{"a1", "a2"}}}
	cfg.Settings.SwitchThreshold = 0.90

	data, err := Marshal(cfg, "correct horse battery staple")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	// Envelope shape: no plaintext account data leaks.
	var env map[string]any
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("envelope is not JSON: %v", err)
	}
	if env["kdf"] != "argon2id" {
		t.Fatalf("kdf = %v, want argon2id", env["kdf"])
	}
	if _, ok := env["data"]; !ok {
		t.Fatalf("envelope missing data")
	}
	if strings.Contains(string(data), "sk-secret-key-value") {
		t.Fatalf("plaintext key leaked in encrypted payload")
	}

	var out Config
	if err := Unmarshal(data, "correct horse battery staple", &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if len(out.Accounts) != 2 || out.Accounts[0].Key != "sk-secret-key-value" {
		t.Fatalf("round-trip mismatch: %+v", out.Accounts)
	}
	if out.Settings.SwitchThreshold != 0.90 {
		t.Fatalf("threshold mismatch: %v", out.Settings.SwitchThreshold)
	}
}

func TestWrongPasswordFails(t *testing.T) {
	cfg := testConfig()
	cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
	data, err := Marshal(cfg, "right")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out Config
	if err := Unmarshal(data, "wrong", &out); err == nil {
		t.Fatalf("expected error with wrong password")
	}
}

func TestTamperDetection(t *testing.T) {
	cfg := testConfig()
	data, err := Marshal(cfg, "pw")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	// Flip a byte inside the ciphertext and re-encode the envelope.
	var env encryptedEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}
	env.Data[len(env.Data)/2] ^= 0x01
	tampered, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("remarshal: %v", err)
	}

	var out Config
	if err := Unmarshal(tampered, "pw", &out); err == nil {
		t.Fatalf("expected error on tampered ciphertext")
	}
}

func TestPlaintextMode(t *testing.T) {
	cfg := testConfig()
	cfg.Accounts = []Account{{ID: "a1", Name: "dev", Key: "sk-dev-key", Enabled: true}}
	data, err := Marshal(cfg, "")
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(data), "argon2id") {
		t.Fatalf("plaintext mode produced envelope")
	}
	var out Config
	if err := Unmarshal(data, "", &out); err != nil {
		t.Fatalf("Unmarshal plain: %v", err)
	}
	if out.Accounts[0].Key != "sk-dev-key" {
		t.Fatalf("plain round-trip mismatch")
	}
	// Encrypted + no password must error.
	var out2 Config
	if err := Unmarshal(data, "pw", &out2); err == nil {
		t.Fatalf("expected error: plaintext with password")
	}
}

func TestSaveLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := testConfig()
	cfg.Accounts = []Account{{ID: "a1", Name: "Work", Key: "sk-abc", Enabled: true}}
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Accounts[0].ID != "a1" || loaded.Accounts[0].Name != "Work" {
		t.Fatalf("load mismatch: %+v", loaded.Accounts)
	}
	// File mode must be 0600.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("config file mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestDefaults(t *testing.T) {
	cfg := New()
	if cfg.Settings.ProxyPort != 4880 || cfg.Settings.AdminPort != 4881 {
		t.Fatalf("default ports wrong: %+v", cfg.Settings)
	}
	if cfg.Settings.ProxyBind != "127.0.0.1" {
		t.Fatalf("default proxyBind wrong: %q", cfg.Settings.ProxyBind)
	}
	if cfg.Settings.SwitchThreshold != 0.98 {
		t.Fatalf("default threshold wrong")
	}
	if cfg.Settings.PollIntervalSec != 60 {
		t.Fatalf("default poll interval wrong")
	}
	if !cfg.Settings.NotificationsEnabled() {
		t.Fatalf("notifications must default ON (ARCHITECTURE.md §14 Q4)")
	}
	if len(cfg.Prices) == 0 {
		t.Fatalf("price table empty")
	}
	// Every documented model has an entry (spot checks).
	for _, m := range []string{"grok-4.5", "kimi-k3", "deepseek-v4-flash", "qwen3.8-max", "minimax-m3", "hy3", "glm-5.3", "mimo-v2.5-pro", "gpt-5.6-luna"} {
		if _, ok := cfg.Prices[m]; !ok {
			t.Errorf("price table missing %s", m)
		}
	}
}

func TestNotificationsToggle(t *testing.T) {
	// Absent field → default true (old configs keep notifications ON).
	var s Settings
	if !s.NotificationsEnabled() {
		t.Fatalf("nil Notifications must default true")
	}
	// Explicit false is honored.
	f := false
	s = Settings{Notifications: &f}
	if s.NotificationsEnabled() {
		t.Fatalf("explicit false must be honored")
	}
	// Explicit true is honored.
	tv := true
	s = Settings{Notifications: &tv}
	if !s.NotificationsEnabled() {
		t.Fatalf("explicit true must be honored")
	}
	// Normalize fills the nil default.
	cfg := &Config{}
	cfg.Normalize()
	if cfg.Settings.Notifications == nil || !*cfg.Settings.Notifications {
		t.Fatalf("Normalize must default notifications to true: %+v", cfg.Settings)
	}
}

func TestResponseCacheDefaults(t *testing.T) {
	// Default settings: cache OFF, max size defaulted to 64 MB.
	cfg := New()
	if cfg.Settings.ResponseCache {
		t.Fatalf("response cache must default OFF (opt-in)")
	}
	if cfg.Settings.ResponseCacheMaxMB != 64 {
		t.Fatalf("default response cache size = %d, want 64", cfg.Settings.ResponseCacheMaxMB)
	}
	// Normalize fills a zero max size (old configs / absent field).
	cfg = &Config{Settings: Settings{ResponseCache: true}}
	cfg.Normalize()
	if cfg.Settings.ResponseCacheMaxMB != DefaultResponseCacheMaxMB {
		t.Fatalf("Normalize must default ResponseCacheMaxMB to %d, got %d", DefaultResponseCacheMaxMB, cfg.Settings.ResponseCacheMaxMB)
	}
	// A set value is preserved.
	cfg = &Config{Settings: Settings{ResponseCache: true, ResponseCacheMaxMB: 128}}
	cfg.Normalize()
	if cfg.Settings.ResponseCacheMaxMB != 128 {
		t.Fatalf("set max size lost: %d", cfg.Settings.ResponseCacheMaxMB)
	}
	// The setting round-trips through the live config update.
	live := NewLiveConfig(New())
	updated, err := live.Update(func(c *Config) error {
		c.Settings.ResponseCache = true
		c.Settings.ResponseCacheMaxMB = 32
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !updated.Settings.ResponseCache || updated.Settings.ResponseCacheMaxMB != 32 {
		t.Fatalf("update not applied: %+v", updated.Settings)
	}
}

// TestM2SettingsDefaults verifies the M2 (capture/replay/mirror) settings:
// capture and mirroring default OFF (today's privacy behavior), the bodies
// ring defaults to 64 MB, and Normalize fills a zero max (old configs).
func TestM2SettingsDefaults(t *testing.T) {
	cfg := New()
	if cfg.Settings.CaptureBodies {
		t.Fatalf("CaptureBodies must default OFF (privacy)")
	}
	if cfg.Settings.MirrorEnabled {
		t.Fatalf("MirrorEnabled must default OFF")
	}
	if cfg.Settings.ReplayMaxBodiesMB != DefaultReplayMaxBodiesMB {
		t.Fatalf("default ReplayMaxBodiesMB = %d, want %d", cfg.Settings.ReplayMaxBodiesMB, DefaultReplayMaxBodiesMB)
	}
	// Normalize fills a zero max (old configs / absent field).
	cfg = &Config{Settings: Settings{CaptureBodies: true}}
	cfg.Normalize()
	if cfg.Settings.ReplayMaxBodiesMB != DefaultReplayMaxBodiesMB {
		t.Fatalf("Normalize must default ReplayMaxBodiesMB to %d, got %d", DefaultReplayMaxBodiesMB, cfg.Settings.ReplayMaxBodiesMB)
	}
	// Mirror fields round-trip through the live config update.
	live := NewLiveConfig(New())
	updated, err := live.Update(func(c *Config) error {
		c.Settings.CaptureBodies = true
		c.Settings.MirrorEnabled = true
		c.Settings.MirrorAccountID = "acct-m"
		c.Settings.MirrorModelOverride = "grok-4.5"
		c.Settings.MirrorEndpoint = "https://mirror.example"
		c.Settings.ReplayMaxBodiesMB = 128
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	st := updated.Settings
	if !st.CaptureBodies || !st.MirrorEnabled || st.MirrorAccountID != "acct-m" ||
		st.MirrorModelOverride != "grok-4.5" || st.MirrorEndpoint != "https://mirror.example" ||
		st.ReplayMaxBodiesMB != 128 {
		t.Fatalf("M2 settings not applied: %+v", st)
	}
}

func TestProtocolMap(t *testing.T) {
	cases := map[string]ModelProtocol{
		"grok-4.5":          ProtocolResponses,
		"gpt-5.6-luna":      ProtocolResponses,
		"minimax-m3":        ProtocolMessages,
		"minimax-m2.7":      ProtocolMessages,
		"minimax-m2.5":      ProtocolMessages,
		"qwen3.8-max":       ProtocolMessages,
		"qwen3.7-max":       ProtocolMessages,
		"qwen3.7-plus":      ProtocolMessages,
		"qwen3.6-plus":      ProtocolMessages,
		"qwen3.5-plus":      ProtocolMessages,
		"glm-5.3":           ProtocolChat,
		"kimi-k3":           ProtocolChat,
		"deepseek-v4-flash": ProtocolChat,
		"hy3":               ProtocolChat,
	}
	for model, want := range cases {
		if got := ProtocolForModel(model); got != want {
			t.Errorf("ProtocolForModel(%q) = %q, want %q", model, got, want)
		}
	}
	// Unknown / uncatalogued models default to chat.
	for _, m := range []string{"future-model-9", "", "opencode-go/kimi-k3"} {
		if got := ProtocolForModel(m); got != ProtocolChat {
			t.Errorf("ProtocolForModel(%q) = %q, want chat (default)", m, got)
		}
	}
}

func TestNormalizeClampsThreshold(t *testing.T) {
	cfg := &Config{Settings: Settings{SwitchThreshold: 2.0}}
	cfg.Normalize()
	if cfg.Settings.SwitchThreshold > 1.0 {
		t.Fatalf("threshold not clamped: %v", cfg.Settings.SwitchThreshold)
	}
	cfg = &Config{Settings: Settings{SwitchThreshold: 0.1}}
	cfg.Normalize()
	if cfg.Settings.SwitchThreshold < 0.5 {
		t.Fatalf("threshold not clamped up: %v", cfg.Settings.SwitchThreshold)
	}
}

func TestValidate(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cfg.Routing = []RoutingRule{{Model: "m", Chain: []string{"nope"}}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for unknown chain account")
	}
}

func TestLiveConfig(t *testing.T) {
	live := NewLiveConfig(New())
	updated, err := live.Update(func(c *Config) error {
		c.Settings.SwitchThreshold = 0.80
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Settings.SwitchThreshold != 0.80 {
		t.Fatalf("update not applied")
	}
	// Update rollback on error.
	if _, err := live.Update(func(c *Config) error {
		c.Settings.SwitchThreshold = 0.1
		return errThreshold
	}); err == nil {
		t.Fatalf("expected error")
	}
	if live.Get().Settings.SwitchThreshold != 0.80 {
		t.Fatalf("failed update leaked: %v", live.Get().Settings.SwitchThreshold)
	}
}

var errThreshold = errFn("boom")

type errFn string

func (e errFn) Error() string { return string(e) }

// --- M5 webhook settings ---

func TestWebhookSettingsNormalize(t *testing.T) {
	// URL set + empty events → default list (all.limited + account.state).
	cfg := &Config{Settings: Settings{WebhookURL: "https://hooks.example.com/xyz"}}
	cfg.Normalize()
	got := cfg.Settings.WebhookEventsResolved()
	if len(got) != 2 || got[0] != WebhookEventAllLimited || got[1] != WebhookEventAccountState {
		t.Fatalf("default events = %v, want [all.limited account.state]", got)
	}
	// Custom list is preserved (order kept, unknown + duplicates dropped).
	cfg = &Config{Settings: Settings{
		WebhookURL:    "https://hooks.example.com/xyz",
		WebhookEvents: []string{"config.changed", "quota.updated", "bogus", "config.changed"},
	}}
	cfg.Normalize()
	got = cfg.Settings.WebhookEventsResolved()
	if len(got) != 2 || got[0] != "config.changed" || got[1] != "quota.updated" {
		t.Fatalf("custom events = %v", got)
	}
	// No URL → events and secret are stripped.
	cfg = &Config{Settings: Settings{
		WebhookURL:    "",
		WebhookEvents: []string{"all.limited"},
		WebhookSecret: "s3cret",
	}}
	cfg.Normalize()
	if len(cfg.Settings.WebhookEvents) != 0 || cfg.Settings.WebhookSecret != "" {
		t.Fatalf("no-URL normalize must clear events+secret: %+v", cfg.Settings)
	}
}

func TestWebhookURLValidation(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
	cfg.Settings.WebhookURL = "https://hooks.example.com/xyz"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid https URL rejected: %v", err)
	}
	cfg.Settings.WebhookURL = "http://127.0.0.1:9000/hook"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid http URL rejected: %v", err)
	}
	for _, bad := range []string{"ftp://hooks.example.com", "not a url", "file:///etc/passwd", "https://"} {
		cfg.Settings.WebhookURL = bad
		if err := cfg.Validate(); err == nil {
			t.Fatalf("invalid webhook URL %q accepted", bad)
		}
	}
}

func TestWebhookSettingsRoundTrip(t *testing.T) {
	cfg := New()
	cfg.Settings.WebhookURL = "https://hooks.example.com/xyz"
	cfg.Settings.WebhookSecret = "s3cret"
	cfg.Settings.WebhookEvents = []string{"all.limited", "config.changed"}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	st := loaded.Settings
	if st.WebhookURL != cfg.Settings.WebhookURL || st.WebhookSecret != cfg.Settings.WebhookSecret {
		t.Fatalf("round-trip mismatch: %+v", st)
	}
	if len(st.WebhookEvents) != 2 || st.WebhookEvents[0] != "all.limited" {
		t.Fatalf("events round-trip mismatch: %v", st.WebhookEvents)
	}
}

func TestWebhookEventsResolvedNilWithoutURL(t *testing.T) {
	var s Settings
	if got := s.WebhookEventsResolved(); got != nil {
		t.Fatalf("no URL → resolved = %v, want nil", got)
	}
}

// --- ProxyBind (LAN access) ---

func TestProxyBindDefaults(t *testing.T) {
	// Default settings ship loopback.
	if got := DefaultSettings().ProxyBind; got != DefaultProxyBind {
		t.Fatalf("DefaultSettings().ProxyBind = %q, want %q", got, DefaultProxyBind)
	}
	// Normalize fills an absent bind with loopback (old configs / clients
	// that don't send the field).
	cfg := &Config{}
	cfg.Normalize()
	if cfg.Settings.ProxyBind != DefaultProxyBind {
		t.Fatalf("Normalize must default ProxyBind to %q, got %q", DefaultProxyBind, cfg.Settings.ProxyBind)
	}
	// A set value is preserved.
	cfg = &Config{Settings: Settings{ProxyBind: "0.0.0.0"}}
	cfg.Normalize()
	if cfg.Settings.ProxyBind != "0.0.0.0" {
		t.Fatalf("set ProxyBind lost: %q", cfg.Settings.ProxyBind)
	}
}

func TestProxyBindValidation(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
	for _, ok := range []string{"0.0.0.0", "::", "127.0.0.1", "192.168.1.5"} {
		cfg.Settings.ProxyBind = ok
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid proxyBind %q rejected: %v", ok, err)
		}
	}
	// Hostnames, IPv6-with-zone, and garbage are rejected.
	for _, bad := range []string{"not-an-ip", "localhost", "0.0.0.0/0", "::1%lo", "1.2.3", "example.com"} {
		cfg.Settings.ProxyBind = bad
		if err := cfg.Validate(); err == nil {
			t.Fatalf("invalid proxyBind %q accepted", bad)
		}
	}
}

func TestProxyBindRoundTrip(t *testing.T) {
	cfg := New()
	cfg.Settings.ProxyBind = "0.0.0.0"
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Settings.ProxyBind != "0.0.0.0" {
		t.Fatalf("round-trip mismatch: proxyBind = %q, want %q", loaded.Settings.ProxyBind, "0.0.0.0")
	}
}

// --- Vision bridge ---

func TestVisionBridgeNormalizeNilStaysNil(t *testing.T) {
	cfg := New()
	cfg.Normalize()
	if cfg.Settings.VisionBridge != nil {
		t.Fatalf("Normalize must keep a nil VisionBridge nil, got %+v", cfg.Settings.VisionBridge)
	}
	// An explicitly-disabled block survives Normalize (three-case semantics)
	// but its engine/effort/local are cleared.
	cfg = &Config{Settings: Settings{VisionBridge: &VisionBridgeSettings{
		Enabled: false, Engine: "stale-engine", Effort: "high", Local: &LocalVision{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen2.5vl:3b"},
	}}}
	cfg.Normalize()
	vb := cfg.Settings.VisionBridge
	if vb == nil {
		t.Fatalf("explicit off block lost by Normalize")
	}
	if vb.Enabled {
		t.Fatalf("explicit off flipped to enabled")
	}
	if vb.Engine != "" || vb.Effort != "" || vb.Local != nil {
		t.Fatalf("disabled bridge must carry no engine/effort/local: %+v", vb)
	}
}

func TestVisionBridgeNormalizeKeepsEnabledConfig(t *testing.T) {
	cfg := New()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{
		Enabled: true, Engine: "acct-luna", Effort: "low", Local: &LocalVision{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen2.5vl:3b"},
	}
	cfg.Normalize()
	vb := cfg.Settings.VisionBridge
	if vb == nil || !vb.Enabled || vb.Engine != "acct-luna" || vb.Effort != "low" {
		t.Fatalf("enabled bridge config lost by Normalize: %+v", vb)
	}
	if vb.Local == nil || vb.Local.BaseURL != "http://127.0.0.1:11434/v1" || vb.Local.Model != "qwen2.5vl:3b" {
		t.Fatalf("local config lost by Normalize: %+v", vb.Local)
	}
}

func TestVisionBridgeValidation(t *testing.T) {
	base := func() *Config {
		cfg := New()
		cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
		return cfg
	}
	// Disabled block is never validated.
	cfg := base()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: false, Effort: "bogus"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled bridge must not validate effort: %v", err)
	}
	// Enabled with default (empty) config is valid — no default engine, opt-in.
	cfg = base()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("enabled bridge with empty config rejected: %v", err)
	}
	// Valid effort values.
	for _, ok := range []string{"", "low", "medium", "high"} {
		cfg = base()
		cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Effort: ok}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid effort %q rejected: %v", ok, err)
		}
	}
	// Invalid effort rejected.
	for _, bad := range []string{"ultra", "LOW", "medium-high"} {
		cfg = base()
		cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Effort: bad}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("invalid effort %q accepted", bad)
		}
	}
	// Whitespace-only engine rejected.
	cfg = base()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Engine: "   "}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("whitespace engine accepted")
	}
	// Local URL validation (mirrors webhookURL): http(s) with a host.
	for _, ok := range []string{"http://127.0.0.1:11434/v1", "https://ollama.example.com", "http://localhost:11434"} {
		cfg = base()
		cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{BaseURL: ok, Model: "qwen2.5vl:3b"}}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid local baseUrl %q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"ftp://127.0.0.1", "not a url", "https://", "file:///opt/model"} {
		cfg = base()
		cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{BaseURL: bad, Model: "m"}}
		if err := cfg.Validate(); err == nil {
			t.Fatalf("invalid local baseUrl %q accepted", bad)
		}
	}
	// Local model required when baseUrl set.
	cfg = base()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{BaseURL: "http://127.0.0.1:11434/v1"}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("local without model accepted")
	}
	// Local without baseUrl rejected.
	cfg = base()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{Enabled: true, Local: &LocalVision{Model: "m"}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("local without baseUrl accepted")
	}
}

func TestVisionBridgeCloneDeepCopies(t *testing.T) {
	cfg := New()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{
		Enabled: true, Engine: "acct-luna", Effort: "low",
		Local: &LocalVision{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen2.5vl:3b"},
	}
	live := NewLiveConfig(cfg)
	got := live.Get()

	if got.Settings.VisionBridge == nil {
		t.Fatalf("clone lost the vision bridge block")
	}
	if got.Settings.VisionBridge == cfg.Settings.VisionBridge {
		t.Fatalf("clone must deep-copy the VisionBridge pointer")
	}
	if got.Settings.VisionBridge.Local == cfg.Settings.VisionBridge.Local {
		t.Fatalf("clone must deep-copy the Local pointer")
	}
	if got.Settings.VisionBridge.Engine != "acct-luna" || got.Settings.VisionBridge.Local.Model != "qwen2.5vl:3b" {
		t.Fatalf("clone content wrong: %+v", got.Settings.VisionBridge)
	}
	// Mutating the clone must not touch the original.
	got.Settings.VisionBridge.Engine = "mutated"
	got.Settings.VisionBridge.Local.BaseURL = "http://mutated"
	if cfg.Settings.VisionBridge.Engine != "acct-luna" || cfg.Settings.VisionBridge.Local.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("clone mutation leaked into the original: %+v", cfg.Settings.VisionBridge)
	}
	// Nil block stays nil across clones.
	if NewLiveConfig(New()).Get().Settings.VisionBridge != nil {
		t.Fatalf("nil VisionBridge must stay nil across clone")
	}
}

func TestVisionBridgeRoundTrip(t *testing.T) {
	cfg := New()
	cfg.Settings.VisionBridge = &VisionBridgeSettings{
		Enabled: true, Engine: "acct-luna", Effort: "medium",
		Local: &LocalVision{BaseURL: "http://127.0.0.1:11434/v1", Model: "qwen2.5vl:3b"},
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	vb := loaded.Settings.VisionBridge
	if vb == nil || !vb.Enabled || vb.Engine != "acct-luna" || vb.Effort != "medium" {
		t.Fatalf("round-trip mismatch: %+v", vb)
	}
	if vb.Local == nil || vb.Local.BaseURL != "http://127.0.0.1:11434/v1" || vb.Local.Model != "qwen2.5vl:3b" {
		t.Fatalf("round-trip local mismatch: %+v", vb.Local)
	}
}

// --- Tool-result aging settings (TOOL_RESULT_AGING_REQUIREMENTS.md §3.5) ---

func TestToolResultAgingNormalizeNilStaysNil(t *testing.T) {
	cfg := New()
	cfg.Normalize()
	if cfg.Settings.ToolResultAging != nil {
		t.Fatalf("Normalize must keep a nil ToolResultAging nil, got %+v", cfg.Settings.ToolResultAging)
	}
}

func TestToolResultAgingNormalizeClamps(t *testing.T) {
	// Out-of-range values are clamped to the sane ranges.
	cfg := &Config{Settings: Settings{ToolResultAging: &ToolResultAgingSettings{
		Enabled:          true,
		MinBytes:         64, // < 1 KiB floor → clamped up
		Frontier:         -2, // < 1 → 0 (aging package default, 4)
		RetentionTTLDays: 9999,
	}}}
	cfg.Normalize()
	tr := cfg.Settings.ToolResultAging
	if tr == nil || !tr.Enabled {
		t.Fatalf("block lost: %+v", tr)
	}
	if tr.MinBytes != MinToolResultAgingBytes {
		t.Fatalf("MinBytes = %d, want clamped %d", tr.MinBytes, MinToolResultAgingBytes)
	}
	if tr.Frontier != 0 {
		t.Fatalf("Frontier = %d, want 0 (default)", tr.Frontier)
	}
	if tr.RetentionTTLDays != MaxToolResultAgingTTLDays {
		t.Fatalf("RetentionTTLDays = %d, want clamped %d", tr.RetentionTTLDays, MaxToolResultAgingTTLDays)
	}
	// Zero values stay zero (aging package defaults apply at the hook).
	cfg = &Config{Settings: Settings{ToolResultAging: &ToolResultAgingSettings{Enabled: true}}}
	cfg.Normalize()
	tr = cfg.Settings.ToolResultAging
	if tr.MinBytes != 0 || tr.Frontier != 0 || tr.RetentionTTLDays != 0 {
		t.Fatalf("zero values not preserved: %+v", tr)
	}
	// Negative TTL → 0 (receipts only).
	cfg = &Config{Settings: Settings{ToolResultAging: &ToolResultAgingSettings{RetentionTTLDays: -5}}}
	cfg.Normalize()
	if tr = cfg.Settings.ToolResultAging; tr.RetentionTTLDays != 0 {
		t.Fatalf("negative TTL = %d, want 0", tr.RetentionTTLDays)
	}
}

func TestToolResultAgingValidate(t *testing.T) {
	base := func() *Config {
		cfg := New()
		cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
		return cfg
	}
	// Absent block: never validated.
	cfg := base()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("absent block rejected: %v", err)
	}
	// Valid block passes.
	cfg = base()
	cfg.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: 4096, Frontier: 4, RetentionTTLDays: 7}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid block rejected: %v", err)
	}
	// Frontier 0 means "use the aging package default" — valid (the app's
	// enable-toggle sends frontier:0; rejecting it made aging un-enablable).
	cfg = base()
	cfg.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: 4096, Frontier: 0, RetentionTTLDays: 7}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("frontier 0 (default) rejected: %v", err)
	}
	// Out-of-range values rejected (what Normalize would clamp).
	bad := []struct {
		name string
		mut  func(tr *ToolResultAgingSettings)
	}{
		{"minBytes too small", func(tr *ToolResultAgingSettings) { tr.MinBytes = 100 }},
		{"frontier negative", func(tr *ToolResultAgingSettings) { tr.Frontier = -1 }},
		{"ttl too large", func(tr *ToolResultAgingSettings) { tr.RetentionTTLDays = 999 }},
		{"ttl negative", func(tr *ToolResultAgingSettings) { tr.RetentionTTLDays = -1 }},
	}
	for _, b := range bad {
		c := base()
		c.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: 4096, Frontier: 4, RetentionTTLDays: 7}
		b.mut(c.Settings.ToolResultAging)
		if err := c.Validate(); err == nil {
			t.Fatalf("%s: accepted", b.name)
		}
	}
}

// TestToolResultAgingTTLMinOneDayClamp verifies the {0} ∪ [1,365] range
// (R3.4 / §3.5): 0 stays 0 (receipts only), 1 is the smallest positive day,
// and values in between (not representable for int days — 0<v<1) are the
// only "gap". Validate accepts 0 and >= 1, rejects out-of-range values.
func TestToolResultAgingTTLMinOneDayClamp(t *testing.T) {
	if MinRetentionTTLDays != 1 {
		t.Fatalf("MinRetentionTTLDays = %d, want 1", MinRetentionTTLDays)
	}
	// 0 = receipts only: preserved by Normalize, accepted by Validate.
	cfg := &Config{Settings: Settings{ToolResultAging: &ToolResultAgingSettings{RetentionTTLDays: 0}}}
	cfg.Normalize()
	if cfg.Settings.ToolResultAging.RetentionTTLDays != 0 {
		t.Fatalf("TTL 0 must stay 0 (receipts only), got %d", cfg.Settings.ToolResultAging.RetentionTTLDays)
	}
	base := func() *Config {
		c := New()
		c.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
		return c
	}
	// 0 and 1 are valid; 0.5 is not representable (int days) — the range is
	// {0} ∪ [1,365] and the gap is enforced structurally.
	for _, ttl := range []int{0, 1} {
		c := base()
		c.Settings.ToolResultAging = &ToolResultAgingSettings{Frontier: 1, RetentionTTLDays: ttl}
		if err := c.Validate(); err != nil {
			t.Fatalf("TTL %d rejected: %v", ttl, err)
		}
	}
	// Out of range is rejected (the clamp rejects anything below 0 or above
	// 365 — a positive value is always >= the 1-day floor).
	for _, ttl := range []int{-1, 999} {
		c := base()
		c.Settings.ToolResultAging = &ToolResultAgingSettings{Frontier: 1, RetentionTTLDays: ttl}
		if err := c.Validate(); err == nil {
			t.Fatalf("TTL %d accepted, want rejection", ttl)
		}
	}
}

func TestToolResultAgingCloneDeepCopies(t *testing.T) {
	cfg := New()
	cfg.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: 8192, Frontier: 6, RetentionTTLDays: 30}
	live := NewLiveConfig(cfg)
	got := live.Get()
	if got.Settings.ToolResultAging == nil {
		t.Fatalf("clone lost the toolResultAging block")
	}
	if got.Settings.ToolResultAging == cfg.Settings.ToolResultAging {
		t.Fatalf("clone must deep-copy the ToolResultAging pointer")
	}
	if got.Settings.ToolResultAging.MinBytes != 8192 || got.Settings.ToolResultAging.RetentionTTLDays != 30 {
		t.Fatalf("clone content wrong: %+v", got.Settings.ToolResultAging)
	}
	got.Settings.ToolResultAging.Enabled = false
	if !cfg.Settings.ToolResultAging.Enabled {
		t.Fatalf("clone mutation leaked into the original")
	}
	// Nil block stays nil across clones.
	if NewLiveConfig(New()).Get().Settings.ToolResultAging != nil {
		t.Fatalf("nil ToolResultAging must stay nil across clone")
	}
}

func TestToolResultAgingRoundTrip(t *testing.T) {
	cfg := New()
	cfg.Settings.ToolResultAging = &ToolResultAgingSettings{Enabled: true, MinBytes: 4096, Frontier: 3, RetentionTTLDays: 14}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := cfg.Save(path, "pw"); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "pw")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tr := loaded.Settings.ToolResultAging
	if tr == nil || !tr.Enabled || tr.MinBytes != 4096 || tr.Frontier != 3 || tr.RetentionTTLDays != 14 {
		t.Fatalf("round-trip mismatch: %+v", tr)
	}
	// Absent block stays nil after Load (three-case semantics).
	path2 := filepath.Join(t.TempDir(), "config.json")
	plain := New()
	if err := plain.Save(path2, ""); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded2, err := Load(path2, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded2.Settings.ToolResultAging != nil {
		t.Fatalf("absent block must stay nil: %+v", loaded2.Settings.ToolResultAging)
	}
}

// --- Provider groups ---

func TestProviderGroupRoundTrip(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{
		{ID: "a1", Name: "Work", Key: "sk-1", Enabled: true},
		{ID: "a2", Name: "Backup", Key: "sk-2", Enabled: true},
	}
	cfg.Groups = []ProviderGroup{
		{ID: "grp-1", Name: "Pool", Accounts: []string{"a1", "a2"}, Models: []string{"deepseek-v4-flash", "glm-5.2"}, Enabled: true},
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := cfg.Save(path, ""); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := Load(path, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(loaded.Groups) != 1 {
		t.Fatalf("groups lost in round-trip: %+v", loaded.Groups)
	}
	g := loaded.Groups[0]
	if g.ID != "grp-1" || g.Name != "Pool" || len(g.Accounts) != 2 || len(g.Models) != 2 || !g.Enabled {
		t.Fatalf("group round-trip mismatch: %+v", g)
	}
}

func TestProviderGroupValidate(t *testing.T) {
	base := func() *Config {
		cfg := New()
		cfg.Accounts = []Account{{ID: "a1", Name: "Work", Key: "sk-1", Enabled: true}}
		return cfg
	}
	// Valid.
	cfg := base()
	cfg.Groups = []ProviderGroup{{ID: "g1", Name: "Pool", Accounts: []string{"a1"}, Enabled: true}}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid group rejected: %v", err)
	}
	// Empty member list rejected.
	cfg = base()
	cfg.Groups = []ProviderGroup{{ID: "g1", Name: "Pool", Accounts: nil, Enabled: true}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for empty member list")
	}
	// Unknown account rejected.
	cfg = base()
	cfg.Groups = []ProviderGroup{{ID: "g1", Name: "Pool", Accounts: []string{"ghost"}, Enabled: true}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for unknown account")
	}
	// Duplicate name rejected.
	cfg = base()
	cfg.Groups = []ProviderGroup{
		{ID: "g1", Name: "Pool", Accounts: []string{"a1"}, Enabled: true},
		{ID: "g2", Name: "pool", Accounts: []string{"a1"}, Enabled: true},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for duplicate group name")
	}
	// Duplicate id rejected.
	cfg = base()
	cfg.Groups = []ProviderGroup{
		{ID: "g1", Name: "Pool", Accounts: []string{"a1"}, Enabled: true},
		{ID: "g1", Name: "Other", Accounts: []string{"a1"}, Enabled: true},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for duplicate group id")
	}
	// Duplicate member account rejected.
	cfg = base()
	cfg.Groups = []ProviderGroup{{ID: "g1", Name: "Pool", Accounts: []string{"a1", "a1"}, Enabled: true}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for duplicate member account")
	}
}

func TestProviderGroupNormalize(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{{ID: "a1", Name: "Work", Key: "sk-1", Enabled: true}}
	// Missing id is filled; unknown members are dropped; names trimmed.
	cfg.Groups = []ProviderGroup{
		{Name: "  Pool  ", Accounts: []string{"a1", "ghost", "a1"}, Enabled: true},
	}
	cfg.Normalize()
	if len(cfg.Groups) != 1 {
		t.Fatalf("groups lost in normalize: %+v", cfg.Groups)
	}
	g := cfg.Groups[0]
	if g.ID == "" {
		t.Fatalf("missing group id not filled")
	}
	if g.Name != "Pool" {
		t.Fatalf("name not trimmed: %q", g.Name)
	}
	if len(g.Accounts) != 1 || g.Accounts[0] != "a1" {
		t.Fatalf("members not deduped/filtered: %v", g.Accounts)
	}
}

// --- Open-Design provider ---

func TestProviderKindOpenDesign(t *testing.T) {
	if !ProviderOpenDesign.Valid() {
		t.Fatalf("open-design must be a valid provider kind")
	}
	if got := ProviderOpenDesign.String(); got != "open-design" {
		t.Fatalf("String() = %q, want open-design", got)
	}
	if got := ProviderKind("").String(); got != string(ProviderOpenCode) {
		t.Fatalf("empty String() = %q, want opencode", got)
	}
	for _, p := range []ProviderKind{ProviderOpenCode, ProviderCommandCode, ProviderOpenDesign} {
		if !p.Valid() {
			t.Fatalf("provider %q must be valid", p)
		}
	}
	if ProviderKind("bogus").Valid() {
		t.Fatalf("unknown provider must be invalid")
	}
	if DefaultOpenDesignUpstream != "https://amr-link.open-design.ai/v1" {
		t.Fatalf("DefaultOpenDesignUpstream = %q", DefaultOpenDesignUpstream)
	}
}

func TestOpenDesignAccountValidatesAndWiringIsNotPersisted(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{
		{ID: "a1", Name: "OD", Key: "sk-amr-test", Enabled: true, Provider: ProviderOpenDesign},
	}
	cfg.OpenDesignUpstream = DefaultOpenDesignUpstream
	cfg.OpenDesignAPIKey = "sk-amr-secret-never-persisted"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("open-design account rejected: %v", err)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(data), "sk-amr-secret-never-persisted") {
		t.Fatalf("open-design API key must never be persisted: %s", data)
	}
	if strings.Contains(string(data), "openDesign") {
		t.Fatalf("open-design runtime wiring must not be serialized: %s", data)
	}
}

// TestControlKeyPersists: the Open-Design control key is part of the account
// and survives a save/load round-trip (the file envelope protects it).
func TestControlKeyPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg := New()
	cfg.Accounts = []Account{{
		ID: "a1", Name: "OD", Key: "sk-amr-runtime", ControlKey: "vela_ctrl_control",
		Enabled: true, Provider: ProviderOpenDesign,
	}}
	if err := cfg.Save(path, ""); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(path, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got.Accounts) != 1 || got.Accounts[0].ControlKey != "vela_ctrl_control" {
		t.Fatalf("accounts = %+v, want the control key preserved", got.Accounts)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// A control key on a non-open-design account is rejected.
	got.Accounts[0].Provider = ProviderOpenCode
	if err := got.Validate(); err == nil {
		t.Fatal("expected validation to reject a control key on an opencode account")
	}
}

// TestRedactorScrubsOpenDesignKeys: both credential shapes are scrubbed.
func TestRedactorScrubsOpenDesignKeys(t *testing.T) {
	s := DefaultSettings()
	s.RedactEnabled = true
	r := NewRedactor(s)
	out := r.Redact("runtime sk-amr-abcdefghijkl control vela_ctrl_abcdefghijkl")
	if strings.Contains(out, "sk-amr-") || strings.Contains(out, "vela_ctrl_") {
		t.Fatalf("redacted = %q, want both keys scrubbed", out)
	}
}
