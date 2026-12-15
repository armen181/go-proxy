package config

import (
	"slices"
	"testing"
)

// The cache guard's cache.blocked event must survive normalization (unknown
// webhook event names are silently dropped).
func TestNormalizeKeepsCacheBlockedWebhookEvent(t *testing.T) {
	c := New()
	c.Settings.WebhookURL = "https://hooks.example.com/x"
	c.Settings.WebhookEvents = []string{"cache.blocked", "all.limited"}
	c.Normalize()
	if !slices.Contains(c.Settings.WebhookEvents, "cache.blocked") {
		t.Fatalf("cache.blocked dropped: %v", c.Settings.WebhookEvents)
	}
}
