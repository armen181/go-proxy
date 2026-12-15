package config

import (
	"strings"
	"testing"
)

// TestValidateRejectsOutOfRangeSizes: the poll interval is capped at one day,
// and every MB setting must lie in [0, 4096].
func TestValidateRejectsOutOfRangeSizes(t *testing.T) {
	cases := []struct {
		name  string
		apply func(*Config)
		want  string // substring of the error; "" means accepted
	}{
		{"poll interval at cap", func(c *Config) { c.Settings.PollIntervalSec = 86400 }, ""},
		{"poll interval above cap", func(c *Config) { c.Settings.PollIntervalSec = 86401 }, "pollIntervalSec"},
		{"cache MB at max", func(c *Config) { c.Settings.ResponseCacheMaxMB = 4096 }, ""},
		{"cache MB above max", func(c *Config) { c.Settings.ResponseCacheMaxMB = 4097 }, "responseCacheMaxMB"},
		{"cache MB negative", func(c *Config) { c.Settings.ResponseCacheMaxMB = -1 }, "responseCacheMaxMB"},
		{"replay bodies MB above max", func(c *Config) { c.Settings.ReplayMaxBodiesMB = 5000 }, "replayMaxBodiesMB"},
		{"replay bodies MB negative", func(c *Config) { c.Settings.ReplayMaxBodiesMB = -3 }, "replayMaxBodiesMB"},
	}
	for _, c := range cases {
		cfg := New()
		c.apply(cfg)
		err := cfg.Validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: error = %v, want mention of %q", c.name, err, c.want)
		}
	}
}
