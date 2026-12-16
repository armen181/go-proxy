package main

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// M7: the bench fields must survive the real save (saveState) → state.json →
// load (restoreAccountState) round trip, not just the store struct.
func TestStateRoundTripKeepsBenchFields(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.New()
	cfg.Accounts = []config.Account{
		{ID: "a1", Name: "a1", Key: "sk-a1-000000", Enabled: true, Provider: config.ProviderOpenCode},
		{ID: "m1", Name: "m1", Key: "sk-m1-000000", Enabled: true, Provider: config.ProviderOpenCode},
	}
	newReg := func() *accounts.Registry {
		reg := accounts.NewRegistry(upstream.New("http://127.0.0.1:1"), nil)
		reg.ApplyConfig(cfg)
		return reg
	}

	reg := newReg()
	until := time.Now().Add(3 * time.Hour).Truncate(time.Second)
	reg.MarkBenched("a1", until, quota.WindowRolling, "quota exhausted")
	manual := time.Now().Add(5 * time.Hour).Truncate(time.Second)
	if _, err := reg.Update("m1", accounts.UpdatePatch{Cooldown: &manual}); err != nil {
		t.Fatal(err)
	}
	saveState(st, reg, router.New())

	snap, err := st.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	restored := newReg()
	restoreAccountState(restored, snap)

	a1, _ := restored.Get("a1")
	if !a1.CooldownUntil.Equal(until) || a1.CooldownReason != "quota exhausted" {
		t.Fatalf("a1 bench: until=%v reason=%q, want %v / quota exhausted", a1.CooldownUntil, a1.CooldownReason, until)
	}
	if a1.CooldownLimit != quota.WindowRolling {
		t.Fatalf("a1 cooldown limit = %q, want %q (lost across restart)", a1.CooldownLimit, quota.WindowRolling)
	}
	m1, _ := restored.Get("m1")
	if !m1.CooldownUntil.Equal(manual) || m1.CooldownReason != "manual" {
		t.Fatalf("m1 bench: until=%v reason=%q", m1.CooldownUntil, m1.CooldownReason)
	}
	if !m1.CooldownManual {
		t.Fatal("operator (manual) cooldown came back as upstream-derived after restart")
	}
}
