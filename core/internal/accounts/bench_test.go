package accounts

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

func newBenchRegistry() *Registry {
	return NewRegistry(upstream.New("http://127.0.0.1:1"), nil)
}

func TestMarkBenchedStoresReason(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("od", "sk-test-a", true, config.ProviderOpenDesign)
	until := time.Now().Add(96 * time.Hour).UTC().Truncate(time.Second)
	reg.MarkBenched(a.ID, until, "", "quota exhausted")
	got, _ := reg.Get(a.ID)
	if !got.CooldownUntil.Equal(until) || got.CooldownReason != "quota exhausted" {
		t.Fatalf("until=%v reason=%q", got.CooldownUntil, got.CooldownReason)
	}
	if got.CooldownManual {
		t.Fatal("an upstream-derived bench must not be manual")
	}
}

func TestMarkCooldownLeavesReasonEmpty(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("od", "sk-test-a", true, config.ProviderOpenDesign)
	reg.MarkBenched(a.ID, time.Now().Add(time.Hour), "", "quota exhausted")
	reg.MarkCooldown(a.ID, time.Now().Add(time.Hour), "")
	if got, _ := reg.Get(a.ID); got.CooldownReason != "" {
		t.Fatalf("reason=%q", got.CooldownReason)
	}
}

func TestClearCooldownClearsReason(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("od", "sk-test-a", true, config.ProviderOpenDesign)
	reg.MarkBenched(a.ID, time.Now().Add(time.Hour), "", "quota exhausted")
	if _, err := reg.Update(a.ID, UpdatePatch{ClearCooldown: true}); err != nil {
		t.Fatal(err)
	}
	got, _ := reg.Get(a.ID)
	if !got.CooldownUntil.IsZero() || got.CooldownReason != "" {
		t.Fatalf("until=%v reason=%q", got.CooldownUntil, got.CooldownReason)
	}
}

// Open-Design quota readings are advisory: a poll must not lift a bench that
// came from a 402 "quota exhausted" — otherwise the empty account would be
// retried on every request.
func TestAdvisoryPollKeepsBench(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("od", "sk-test-a", true, config.ProviderOpenDesign)
	until := time.Now().Add(96 * time.Hour)
	reg.MarkBenched(a.ID, until, "", "quota exhausted")
	reg.ApplyUsage(a.ID, quota.Usage{Advisory: true})
	got, _ := reg.Get(a.ID)
	if !got.CooldownUntil.Equal(until) || got.CooldownReason != "quota exhausted" {
		t.Fatalf("bench lifted by advisory poll: until=%v reason=%q", got.CooldownUntil, got.CooldownReason)
	}
}

// OpenCode / Command Code usage APIs are authoritative: a healthy poll may
// bring a benched account back early (existing behaviour), and the reason goes
// with it.
func TestHealthyAuthoritativePollClearsBench(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("oc", "sk-test-b", true, config.ProviderOpenCode)
	reg.MarkBenched(a.ID, time.Now().Add(time.Hour), "", "rate limited")
	healthy := quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 5},
		Weekly:  quota.Window{Status: "ok", Percent: 5},
		Monthly: quota.Window{Status: "ok", Percent: 5},
	}
	reg.ApplyUsage(a.ID, healthy)
	got, _ := reg.Get(a.ID)
	if !got.CooldownUntil.IsZero() || got.CooldownReason != "" {
		t.Fatalf("until=%v reason=%q", got.CooldownUntil, got.CooldownReason)
	}
}

func TestStateRoundTripKeepsBenchReason(t *testing.T) {
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "od1", Name: "od", Key: "sk-test-a", Enabled: true, Provider: config.ProviderOpenDesign}}
	reg := newBenchRegistry()
	reg.ApplyConfig(cfg)
	until := time.Now().Add(96 * time.Hour).UTC().Truncate(time.Second)
	reg.MarkBenched("od1", until, "", "quota exhausted")
	raw, err := json.Marshal(reg.SnapshotForState())
	if err != nil {
		t.Fatal(err)
	}
	var snaps []SnapshotAccount
	if err := json.Unmarshal(raw, &snaps); err != nil {
		t.Fatal(err)
	}

	fresh := newBenchRegistry()
	fresh.ApplyConfig(cfg)
	fresh.RestoreState(snaps)
	got, ok := fresh.Get("od1")
	if !ok || !got.CooldownUntil.Equal(until) || got.CooldownReason != "quota exhausted" {
		t.Fatalf("ok=%v until=%v reason=%q", ok, got.CooldownUntil, got.CooldownReason)
	}
}
