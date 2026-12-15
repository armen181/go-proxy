//go:build freewip

// WIP: exercises the opencode-free provider, whose implementation currently
// lives in stash@{0} ("wip-muse-spark") and conflicts with this branch. Run
// these tests with: go test -tags freewip ./...
package router

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// buildMixedRegistry creates a registry with one paid (Go) and one free
// account, both healthy.
func buildMixedRegistry(t *testing.T) *accounts.Registry {
	t.Helper()
	reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	cfg := config.New()
	cfg.Accounts = append(cfg.Accounts,
		config.Account{ID: "paid", Name: "paid", Key: "sk-paid", Enabled: true, Provider: config.ProviderOpenCode},
		config.Account{ID: "free", Name: "free", Key: "", Enabled: true, Provider: config.ProviderOpenCodeFree},
	)
	reg.ApplyConfig(cfg)
	reg.ApplyUsage("paid", okUsage(10))
	reg.ApplyUsage("free", quota.Usage{})
	return reg
}

func TestFreeModelPicksFreeAccount(t *testing.T) {
	reg := buildMixedRegistry(t)
	r := New()
	r.Rebuild(reg, nil, 0.98)
	for _, model := range []string{"mimo-v2.5-free", "opencode-free/mimo-v2.5-free", "big-pickle"} {
		pr := r.Pick(model)
		if pr.Error != nil {
			t.Fatalf("Pick(%q) error: %v", model, pr.Error)
		}
		if pr.AccountID != "free" {
			t.Errorf("Pick(%q) = %q, want free", model, pr.AccountID)
		}
	}
}

func TestPaidModelExcludesFreeAccount(t *testing.T) {
	reg := buildMixedRegistry(t)
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("kimi-k3")
	if pr.Error != nil {
		t.Fatalf("Pick(kimi-k3) error: %v", pr.Error)
	}
	if pr.AccountID != "paid" {
		t.Errorf("Pick(kimi-k3) = %q, want paid", pr.AccountID)
	}
}

func TestFreeModelWithoutFreeAccountErrors(t *testing.T) {
	reg := buildRegistry(t, []string{"a"}, map[string]quota.Usage{"a": okUsage(10)})
	r := New()
	r.Rebuild(reg, nil, 0.98)
	pr := r.Pick("mimo-v2.5-free")
	if pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick(free model, paid-only) = %q/%v, want synthesized limit error", pr.AccountID, pr.Error)
	}
}

func TestFreeCooldownIsTimeBound(t *testing.T) {
	reg := buildMixedRegistry(t)
	r := New()
	r.Rebuild(reg, nil, 0.98)
	// Active cooldown excludes the free account (falls back to error since
	// paid accounts can't serve free models).
	reg.MarkCooldown("free", time.Now().Add(time.Minute), quota.WindowMonthly)
	r.Rebuild(reg, nil, 0.98)
	if pr := r.Pick("mimo-v2.5-free"); pr.AccountID != "" || pr.Error == nil {
		t.Fatalf("Pick during cooldown = %q/%v, want limit error", pr.AccountID, pr.Error)
	}
	// Expired cooldown routes again with no poller involved.
	reg.MarkCooldown("free", time.Now().Add(-time.Second), quota.WindowMonthly)
	r.Rebuild(reg, nil, 0.98)
	if pr := r.Pick("mimo-v2.5-free"); pr.AccountID != "free" {
		t.Errorf("Pick after cooldown expiry = %q/%v, want free", pr.AccountID, pr.Error)
	}
}
