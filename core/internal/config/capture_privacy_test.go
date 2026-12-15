package config

import (
	"strings"
	"testing"
)

// TestRedactCoversJSONHeadersAndPrefixedKeys verifies the built-in patterns
// scrub JSON-encoded credential fields, Authorization headers (any case) and
// the sk-ant-/sk-proj- key families, none of which the original patterns caught.
func TestRedactCoversJSONHeadersAndPrefixedKeys(t *testing.T) {
	r := NewRedactor(redactSettings())
	inputs := []string{
		`"x-api-key": "abc123def"`,
		"Authorization: Basic Zm9vOmJhcg==",
		"bearer xyz",
		"sk-ant-api03-xxxxxxxxxxxxxxxxxxxx",
		"sk-proj-xxxxxxxxxxxxxxxxxxxx",
		"sk-test-AAAAAAAAAAAAAAAAAAAAAA",
		"vela_ctrl_test0001",
		"sk-amr-test00001",
	}
	for _, in := range inputs {
		out := r.Redact(in)
		if out == in || !strings.Contains(out, "[REDACTED]") {
			t.Errorf("input %q not redacted: %q", in, out)
		}
		for _, secret := range []string{"abc123def", "Zm9vOmJhcg", "xyz", "xxxxxxxx", "AAAAAAAA", "test0001", "test00001"} {
			if strings.Contains(out, secret) {
				t.Errorf("secret %q survived redaction of %q: %q", secret, in, out)
			}
		}
	}
	// Ordinary prompt words must not be eaten by the sk- pattern.
	if got := r.Redact("risk-assessment-policy-document"); got != "risk-assessment-policy-document" {
		t.Errorf("false positive on ordinary text: %q", got)
	}
}

// TestBodiesRetentionHoursDefaultAndBounds verifies the bodies retention
// setting defaults to 24 h when unset and is bounded to [1, 720] h.
func TestBodiesRetentionHoursDefaultAndBounds(t *testing.T) {
	c := &Config{Settings: DefaultSettings()}
	c.Normalize()
	if c.Settings.BodiesRetentionHours != 24 {
		t.Fatalf("default bodiesRetentionHours = %d, want 24", c.Settings.BodiesRetentionHours)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	c.Settings.BodiesRetentionHours = 720
	if err := c.Validate(); err != nil {
		t.Fatalf("720h must be valid: %v", err)
	}
	c.Settings.BodiesRetentionHours = 721
	if err := c.Validate(); err == nil {
		t.Fatalf("721h must be rejected")
	}
	c.Settings.BodiesRetentionHours = -1
	if err := c.Validate(); err == nil {
		t.Fatalf("negative retention must be rejected")
	}
}
