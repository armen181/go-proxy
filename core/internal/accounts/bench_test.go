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
	reg.MarkBenched(a.ID, time.Now().Add(time.Hour), "", "quota exhausted")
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

// Review I3: an Open-Design bench (no quota window named) must not flip the
// account to rate-limited — that state outlives the bench (advisory polls
// never reclassify) and makes the VPN managers drop the account's container.
func TestAdvisoryBenchKeepsState(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("od", "sk-test-a", true, config.ProviderOpenDesign)
	before, _ := reg.Get(a.ID)
	reg.MarkBenched(a.ID, time.Now().Add(96*time.Hour), "", "quota exhausted")
	got, _ := reg.Get(a.ID)
	if got.State == quota.StateRateLimited || got.State != before.State {
		t.Fatalf("state %q → %q", before.State, got.State)
	}
}

// Review I4: Clear also releases a quota window the bench marked, so a
// topped-up account is actually routable again.
func TestClearCooldownResetsMarkedWindow(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("oc", "sk-test-b", true, config.ProviderOpenCode)
	reg.ApplyUsage(a.ID, quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 5},
		Weekly:  quota.Window{Status: "ok", Percent: 5},
		Monthly: quota.Window{Status: "ok", Percent: 5},
	})
	reg.MarkBenched(a.ID, time.Now().Add(96*time.Hour), quota.WindowMonthly, "quota exhausted")
	if got, _ := reg.Get(a.ID); !got.Quota.HardLimited() {
		t.Fatal("precondition: monthly window should be marked")
	}
	if _, err := reg.Update(a.ID, UpdatePatch{ClearCooldown: true}); err != nil {
		t.Fatal(err)
	}
	got, _ := reg.Get(a.ID)
	if got.Quota.HardLimited() || got.State == quota.StateRateLimited {
		t.Fatalf("still limited after Clear: state=%q monthly=%+v", got.State, got.Quota.Monthly)
	}
}

// Review M2: a usage poll says nothing about per-minute rate limits, so it
// must not lift a "rate limited" bench (only its expiry or Clear does).
func TestHealthyPollKeepsRateLimitBench(t *testing.T) {
	reg := newBenchRegistry()
	a := reg.AddKnown("oc", "sk-test-b", true, config.ProviderOpenCode)
	reg.MarkBenched(a.ID, time.Now().Add(60*time.Second), "", "rate limited")
	reg.ApplyUsage(a.ID, quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 5},
		Weekly:  quota.Window{Status: "ok", Percent: 5},
		Monthly: quota.Window{Status: "ok", Percent: 5},
	})
	if got, _ := reg.Get(a.ID); got.CooldownUntil.IsZero() {
		t.Fatal("rate-limit bench lifted by a usage poll")
	}
}

// Review I3 (restart path): restoring a persisted Open-Design bench keeps the
// saved state instead of forcing rate-limited.
func TestRestoreAdvisoryBenchKeepsState(t *testing.T) {
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "od1", Name: "od", Key: "sk-test-a", Enabled: true, Provider: config.ProviderOpenDesign}}
	reg := newBenchRegistry()
	reg.ApplyConfig(cfg)
	reg.MarkBenched("od1", time.Now().Add(96*time.Hour), "", "quota exhausted")
	snaps := reg.SnapshotForState()
	fresh := newBenchRegistry()
	fresh.ApplyConfig(cfg)
	fresh.RestoreState(snaps)
	got, _ := fresh.Get("od1")
	if got.State == quota.StateRateLimited || got.CooldownUntil.IsZero() {
		t.Fatalf("state=%q until=%v", got.State, got.CooldownUntil)
	}
}

// A reading with a full window benches the account until that window resets,
// for an Open-Design control-plane reading too; a reading that is not full
// does not.
func TestFullReadingBenchesUntilReset(t *testing.T) {
	for _, advisory := range []bool{true, false} {
		reg := newBenchRegistry()
		a := reg.AddKnown("acct", "sk-test-a", true, config.ProviderOpenDesign)
		weekly := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
		reg.ApplyUsage(a.ID, quota.Usage{Rolling: quota.Window{Percent: 99, ResetsAt: time.Now().Add(time.Hour)}, Advisory: advisory})
		if got, _ := reg.Get(a.ID); !got.CooldownUntil.IsZero() {
			t.Fatalf("advisory=%v: benched below 100 %%: %v", advisory, got.CooldownUntil)
		}
		reg.ApplyUsage(a.ID, quota.Usage{
			Rolling:  quota.Window{Percent: 20, ResetsAt: time.Now().Add(time.Hour)},
			Weekly:   quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: weekly},
			Advisory: advisory,
		})
		got, _ := reg.Get(a.ID)
		if !got.CooldownUntil.Equal(weekly) || got.CooldownReason != "quota full" {
			t.Fatalf("advisory=%v: until %v reason %q, want the weekly reset and \"quota full\"", advisory, got.CooldownUntil, got.CooldownReason)
		}
	}
}

// The bench that came from a reading ends with a reading that shows room again
// (the provider reset the window early, or the plan was changed). A refusal by
// the provider itself and the owner's own pause stay.
func TestReadingEndsItsOwnBench(t *testing.T) {
	full := quota.Usage{Advisory: true, Weekly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(48 * time.Hour)}}
	room := quota.Usage{Advisory: true, Weekly: quota.Window{Status: "ok", Percent: 95, ResetsAt: time.Now().Add(48 * time.Hour)}}
	reg := newBenchRegistry()
	id := reg.AddKnown("acct", "sk-test-a", true, config.ProviderOpenDesign).ID
	get := func() Account { a, _ := reg.Get(id); return a }

	reg.ApplyUsage(id, full)
	reg.ApplyUsage(id, room)
	if a := get(); !a.CooldownUntil.IsZero() || a.CooldownReason != "" {
		t.Errorf("still benched until %v (%s)", a.CooldownUntil, a.CooldownReason)
	}
	reg.ApplyUsage(id, full)
	reg.ApplyUsage(id, quota.Usage{Advisory: true, Unsupported: true})
	if get().CooldownUntil.IsZero() {
		t.Error("a reading that failed ended the bench")
	}
	reg.ApplyUsage(id, room)
	reg.MarkBenched(id, time.Now().Add(time.Hour), "", "quota exhausted")
	reg.ApplyUsage(id, room)
	if a := get(); a.CooldownReason != "quota exhausted" {
		t.Errorf("the provider's refusal was lifted: %+v", a)
	}
	until := time.Now().Add(time.Hour)
	if _, err := reg.Update(id, UpdatePatch{Cooldown: &until}); err != nil {
		t.Fatal(err)
	}
	reg.ApplyUsage(id, room)
	if a := get(); !a.CooldownManual || a.CooldownUntil.IsZero() {
		t.Errorf("the owner's pause was lifted: %+v", a)
	}
}
