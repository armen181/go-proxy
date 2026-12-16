package router

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A routing snapshot must not share chain slices with the caller's rules.
func TestRebuildSnapshotDoesNotShareRoutingChains(t *testing.T) {
	rules := []config.RoutingRule{{Model: "*", Chain: []string{"a1", "a2"}}}
	snap := copyRules(rules)
	rules[0].Chain[0] = "mutated"
	if snap[0].Chain[0] != "a1" {
		t.Fatalf("snapshot chain aliases caller rules: %v", snap[0].Chain)
	}
}
