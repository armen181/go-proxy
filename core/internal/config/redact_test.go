package config

import (
	"strings"
	"testing"
)

// redactSettings returns DefaultSettings with redaction enabled and the
// default replacement.
func redactSettings() Settings {
	s := DefaultSettings()
	s.RedactEnabled = true
	return s
}

// TestRedactorBuiltins verifies the built-in patterns scrub sk-keys, user_
// ids, bearer tokens, x-api-key header values, emails and IPv4 addresses.
func TestRedactorBuiltins(t *testing.T) {
	r := NewRedactor(redactSettings())
	if !r.Enabled() {
		t.Fatalf("redactor must be enabled when RedactEnabled is on")
	}
	in := `key=sk-abcdefghijklmnopqrstuvwxyz user=user_abcdefghijklmnopqrstuvwxyz ` +
		`auth=Bearer abcdefghijklmnopqrstuvwxyz.ABCDEFG ` +
		`x-api-key: 1234567890abcdef contact=alice.smith@example.com ip=192.168.1.100`
	out := r.Redact(in)
	for _, want := range []string{
		"sk-", "user_", "Bearer ", "x-api-key: ", "alice.smith@example.com", "192.168.1.100",
	} {
		if strings.Contains(out, want) {
			t.Errorf("builtin redaction missed %q: %s", want, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("replacement missing from output: %s", out)
	}
}

// TestRedactorUserPatterns verifies user-supplied patterns are applied on top
// of the built-ins.
func TestRedactorUserPatterns(t *testing.T) {
	s := redactSettings()
	s.RedactPatterns = []string{`secret-\d+`}
	r := NewRedactor(s)
	out := r.Redact("my secret-12345 and sk-abcdefghijklmnopqrstuvwxyz")
	if strings.Contains(out, "secret-12345") {
		t.Fatalf("user pattern not applied: %s", out)
	}
	if strings.Contains(out, "sk-") {
		t.Fatalf("builtin not applied alongside user pattern: %s", out)
	}
}

// TestRedactorReplacementOverride verifies a custom replacement string.
func TestRedactorReplacementOverride(t *testing.T) {
	s := redactSettings()
	s.RedactReplacement = "***"
	r := NewRedactor(s)
	out := r.Redact("contact alice@example.com and sk-abcdefghijklmnopqrstuvwxyz")
	if strings.Contains(out, "alice@example.com") || strings.Contains(out, "sk-") {
		t.Fatalf("not redacted: %s", out)
	}
	if !strings.Contains(out, "***") {
		t.Fatalf("custom replacement missing: %s", out)
	}
	if strings.Contains(out, "[REDACTED]") {
		t.Fatalf("default replacement leaked over custom: %s", out)
	}
}

// TestRedactorDisabled verifies a Redactor built from disabled settings is
// inert (no-op passthrough) and Redact on a nil receiver is safe.
func TestRedactorDisabled(t *testing.T) {
	r := NewRedactor(DefaultSettings()) // RedactEnabled=false
	if r.Enabled() {
		t.Fatalf("disabled settings must produce an inert redactor")
	}
	in := "sk-abcdefghijklmnopqrstuvwxyz alice@example.com"
	if out := r.Redact(in); out != in {
		t.Fatalf("disabled redactor modified input: %s", out)
	}
	var nilR *Redactor
	if out := nilR.Redact(in); out != in {
		t.Fatalf("nil redactor modified input: %s", out)
	}
}

// TestValidateRedactPatterns verifies invalid RE2 user patterns fail
// Validate and valid ones pass.
func TestValidateRedactPatterns(t *testing.T) {
	cfg := New()
	cfg.Accounts = []Account{{ID: "a1", Name: "x", Key: "sk-1", Enabled: true}}
	cfg.Settings.RedactPatterns = []string{`[unclosed`}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected validation error for invalid pattern")
	} else if !strings.Contains(err.Error(), "redactPatterns") {
		t.Fatalf("error should mention redactPatterns: %v", err)
	}
	cfg.Settings.RedactPatterns = []string{`sk-[A-Za-z0-9]+`}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid pattern rejected: %v", err)
	}
}

// TestRedactSettingsRoundTrip verifies the M4 settings fields default,
// normalize and round-trip through the live config update.
func TestRedactSettingsRoundTrip(t *testing.T) {
	cfg := New()
	if cfg.Settings.RedactEnabled {
		t.Fatalf("RedactEnabled must default OFF")
	}
	if cfg.Settings.RedactReplacement != DefaultRedactReplacement {
		t.Fatalf("default replacement = %q, want %q", cfg.Settings.RedactReplacement, DefaultRedactReplacement)
	}
	// Normalize fills an empty replacement (old configs / absent field).
	cfg = &Config{Settings: Settings{RedactEnabled: true}}
	cfg.Normalize()
	if cfg.Settings.RedactReplacement != DefaultRedactReplacement {
		t.Fatalf("Normalize must default RedactReplacement to %q, got %q", DefaultRedactReplacement, cfg.Settings.RedactReplacement)
	}
	// Live update round-trips all three fields.
	live := NewLiveConfig(New())
	updated, err := live.Update(func(c *Config) error {
		c.Settings.RedactEnabled = true
		c.Settings.RedactPatterns = []string{`custom-.*`}
		c.Settings.RedactReplacement = "***"
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	st := updated.Settings
	if !st.RedactEnabled || st.RedactReplacement != "***" || len(st.RedactPatterns) != 1 || st.RedactPatterns[0] != `custom-.*` {
		t.Fatalf("M4 settings not applied: %+v", st)
	}
}
