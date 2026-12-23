package accounts

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// A refused key is not forever: the provider's sign-in may have been down. A
// reading or a test with the same key proves it good; without either the
// account may be asked again after a while.
func TestRefusedKeyComesBack(t *testing.T) {
	srv := fakeOpenCodeUpstream(t, http.StatusOK, http.StatusOK)
	reg := NewRegistry(upstream.New(srv.URL), nil)
	reg.AddKnown("a", "sk-test-a", true, config.ProviderOpenCode)
	id := reg.List()[0].ID
	get := func() Account { a, _ := reg.Get(id); return a }

	reg.MarkInvalid(id, "bad key")
	a := get()
	now := time.Now()
	if !a.Invalid || !a.KeyRefused(now) || a.KeyRefused(now.Add(6*time.Minute)) {
		t.Fatalf("after a 401: %+v", a)
	}
	// Refused again and again: asked less often, once an hour at least.
	for range 10 {
		reg.MarkInvalid(id, "bad key")
	}
	if a := get(); !a.KeyRefused(now.Add(50*time.Minute)) || a.KeyRefused(now.Add(61*time.Minute)) {
		t.Errorf("after many: next try %v", a.InvalidRetryAt.Sub(now))
	}
	// An Open-Design plan reading uses another key and proves nothing.
	reg.ApplyUsage(id, quota.Usage{Advisory: true})
	reg.ApplyUsage(id, quota.Usage{Unsupported: true})
	if a := get(); !a.Invalid {
		t.Error("a reading with another key cleared the flag")
	}
	reg.ApplyUsage(id, quota.Usage{})
	if a := get(); a.Invalid || a.InvalidMsg != "" || a.State != quota.StateOK {
		t.Errorf("after a good reading: %+v", a)
	}
	reg.MarkInvalid(id, "bad key")
	if a := get(); a.KeyRefused(now.Add(6 * time.Minute)) {
		t.Error("the wait did not start again from the beginning")
	}
	if _, err := reg.Test(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if a := get(); a.Invalid {
		t.Error("a good test does not clear the flag")
	}
}

// Two requests at once: the bench that ends later counts, and nobody but the
// user ends the user's own pause.
func TestBenchKeepsTheLaterEnd(t *testing.T) {
	reg := NewRegistry(upstream.New(""), nil)
	reg.AddKnown("a", "sk-test-a", true, config.ProviderOpenCode)
	id := reg.List()[0].ID
	now := time.Now()
	get := func() Account { a, _ := reg.Get(id); return a }
	reg.MarkBenched(id, now.Add(5*time.Hour), "", "quota exhausted")
	reg.MarkBenched(id, now.Add(time.Minute), "", "rate limited")
	if a := get(); a.CooldownReason != "quota exhausted" || a.CooldownUntil.Sub(now) < 4*time.Hour {
		t.Errorf("bench = %s until %v", a.CooldownReason, a.CooldownUntil.Sub(now))
	}
	reg.MarkBenched(id, now.Add(9*time.Hour), "", "quota exhausted")
	if a := get(); a.CooldownUntil.Sub(now) < 8*time.Hour {
		t.Errorf("the longer one = %v", a.CooldownUntil.Sub(now))
	}
	until := now.Add(time.Hour)
	if _, err := reg.Update(id, UpdatePatch{Cooldown: &until}); err != nil {
		t.Fatal(err)
	}
	reg.MarkBenched(id, now.Add(20*time.Hour), quota.WindowWeekly, "quota exhausted")
	if a := get(); !a.CooldownManual || a.CooldownReason != "manual" || !a.CooldownUntil.Equal(until) || !a.Quota.HardLimited() {
		t.Errorf("the user's pause = %+v", a)
	}
	// Once it is over, a bench counts again.
	past := now.Add(-time.Second)
	if _, err := reg.Update(id, UpdatePatch{Cooldown: &past}); err != nil {
		t.Fatal(err)
	}
	reg.MarkBenched(id, now.Add(time.Minute), "", "rate limited")
	if a := get(); a.CooldownManual || a.CooldownReason != "rate limited" {
		t.Errorf("after the pause = %+v", a)
	}
}

// Ends of benches are wall clock times: Go's own clock stands still while the
// computer sleeps, and a bench would last longer by that time.
func TestBenchEndIsAWallClockTime(t *testing.T) {
	reg := NewRegistry(upstream.New(""), nil)
	reg.AddKnown("a", "sk-test-a", true, config.ProviderOpenCode)
	id := reg.List()[0].ID
	check := func(what string, end time.Time) {
		t.Helper()
		if end.IsZero() || strings.Contains(end.String(), "m=") {
			t.Errorf("%s ends at %v", what, end)
		}
	}
	reg.MarkBenched(id, time.Now().Add(time.Hour), "", "rate limited")
	a, _ := reg.Get(id)
	check("a bench", a.CooldownUntil)
	until := time.Now().Add(2 * time.Hour)
	if _, err := reg.Update(id, UpdatePatch{Cooldown: &until}); err != nil {
		t.Fatal(err)
	}
	a, _ = reg.Get(id)
	check("a pause", a.CooldownUntil)
	reg.MarkInvalid(id, "bad key")
	a, _ = reg.Get(id)
	check("a refused key", a.InvalidRetryAt)
}

// Open-Design: the plan reading uses another key, but the account's own is
// checked along with it. When that works again, the account is back at once.
func TestOwnKeyCheckedWithAPlanReading(t *testing.T) {
	reg := NewRegistry(upstream.New(""), nil)
	reg.AddKnown("a", "sk-test-a", true, config.ProviderOpenDesign)
	id := reg.List()[0].ID
	for _, u := range []quota.Usage{{Advisory: true}, {Advisory: true, Unsupported: true}} {
		reg.MarkInvalid(id, "bad key")
		reg.ApplyUsage(id, u)
		if a, _ := reg.Get(id); !a.Invalid {
			t.Error("a reading that did not try the key cleared the flag")
		}
		u.KeyWorks = true
		reg.ApplyUsage(id, u)
		if a, _ := reg.Get(id); a.Invalid || a.State != quota.StateOK {
			t.Errorf("the key works, but the account is refused: %+v", a)
		}
	}
}
