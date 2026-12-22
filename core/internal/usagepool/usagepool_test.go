package usagepool

import (
	"math"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestFromAccountOpenCodeDefaultsAllowance(t *testing.T) {
	a := accounts.Account{
		ID: "a", Enabled: true, Provider: config.ProviderOpenCode,
		Quota: quota.Usage{
			Rolling: quota.Window{Status: "ok", Percent: 50, ResetsAt: now.Add(time.Hour)},
		},
	}
	aw := FromAccount(a, now)
	w, ok := aw.Windows[Rolling]
	if !ok {
		t.Fatalf("rolling window missing: %+v", aw.Windows)
	}
	if !near(w.AllowanceUSD, DefaultAllowances[config.ProviderOpenCode][0]) {
		t.Fatalf("allowance = %v, want default row", w.AllowanceUSD)
	}
	if !near(w.UsedUSD, 0.5*w.AllowanceUSD) {
		t.Fatalf("used = %v, want 50%% of %v", w.UsedUSD, w.AllowanceUSD)
	}
	if w.Limited {
		t.Fatal("50% must not be limited")
	}
	if _, ok := aw.Windows[Weekly]; ok {
		t.Fatal("empty weekly window must be skipped")
	}
	if _, ok := aw.Windows[Monthly]; ok {
		t.Fatal("empty monthly window must be skipped")
	}
}

func TestFromAccountOpenDesignCredits(t *testing.T) {
	a := accounts.Account{
		ID: "od", Enabled: true, Provider: config.ProviderOpenDesign,
		Quota: quota.Usage{Control: &quota.ControlPlan{Windows: []quota.ControlWindow{
			{DurationSeconds: 18000, LimitCredits: 100000, UsedCredits: 50000, ResetsAt: now.Add(time.Hour)},
			{DurationSeconds: 60, LimitCredits: 1, UsedCredits: 0},
		}}},
	}
	aw := FromAccount(a, now)
	w := aw.Windows[Rolling]
	if !near(w.AllowanceUSD, 10.0) || !near(w.UsedUSD, 5.0) {
		t.Fatalf("got allowance %v used %v, want 10 and 5", w.AllowanceUSD, w.UsedUSD)
	}
	if len(aw.Windows) != 1 {
		t.Fatalf("windows = %d, want 1 (60s window skipped)", len(aw.Windows))
	}
}

func TestFromAccountBenchedIsFullyUsed(t *testing.T) {
	a := accounts.Account{
		ID: "b", Enabled: true, Provider: config.ProviderOpenCode,
		CooldownUntil: now.Add(time.Hour),
		Quota: quota.Usage{
			Weekly: quota.Window{Status: "ok", Percent: 10, ResetsAt: now.Add(24 * time.Hour)},
		},
	}
	w := FromAccount(a, now).Windows[Weekly]
	if !w.Limited || !near(w.UsedUSD, w.AllowanceUSD) {
		t.Fatalf("benched window = %+v, want limited and fully used", w)
	}
}

func TestFromAccountDisabledHasNoWindows(t *testing.T) {
	a := accounts.Account{
		ID: "d", Enabled: false, Provider: config.ProviderOpenCode,
		Quota: quota.Usage{Rolling: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: now.Add(time.Hour)}},
	}
	if n := len(FromAccount(a, now).Windows); n != 0 {
		t.Fatalf("disabled account has %d windows", n)
	}
}

func TestPoolMixedProviders(t *testing.T) {
	go1 := FromAccount(accounts.Account{ID: "go", Enabled: true, Provider: config.ProviderOpenCode,
		Quota: quota.Usage{Rolling: quota.Window{Status: "ok", Percent: 50, Allowance: 12, ResetsAt: now.Add(time.Hour)}}}, now)
	cc := FromAccount(accounts.Account{ID: "cc", Enabled: true, Provider: config.ProviderCommandCode,
		Quota: quota.Usage{Rolling: quota.Window{Status: "ok", Percent: 0, Allowance: 14, ResetsAt: now.Add(2 * time.Hour)}}}, now)
	m := Pool([]AccountWindows{go1, cc}, now)
	if !m.Rolling.Present || m.Rolling.Percent != 23.1 {
		t.Fatalf("rolling = %+v, want present at 23.1%%", m.Rolling)
	}
	if m.Rolling.Limited {
		t.Fatal("pool must not be limited when accounts are free")
	}
	if !m.Rolling.ResetsAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("resetsAt = %v, want the earliest", m.Rolling.ResetsAt)
	}
}

func TestPoolLimitedOnlyWhenAllOut(t *testing.T) {
	out := AccountWindows{ID: "x", Windows: map[Slot]Window{
		Rolling: {AllowanceUSD: 12, UsedUSD: 12, Limited: true, ResetsAt: now.Add(3 * time.Hour)}}}
	free := AccountWindows{ID: "y", Windows: map[Slot]Window{
		Rolling: {AllowanceUSD: 12, UsedUSD: 0, ResetsAt: now.Add(time.Hour)}}}
	if Pool([]AccountWindows{out, free}, now).Rolling.Limited {
		t.Fatal("one free account must keep the pool open")
	}
	out2 := AccountWindows{ID: "z", Windows: map[Slot]Window{
		Rolling: {AllowanceUSD: 12, UsedUSD: 12, Limited: true, ResetsAt: now.Add(2 * time.Hour)}}}
	m := Pool([]AccountWindows{out, out2}, now)
	if !m.Rolling.Limited {
		t.Fatal("all accounts out must be limited")
	}
	if !m.Rolling.ResetsAt.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("resetsAt = %v, want the earliest", m.Rolling.ResetsAt)
	}
}

func TestPoolSlotNobodyHasIsNotPresent(t *testing.T) {
	a := AccountWindows{ID: "a", Windows: map[Slot]Window{Rolling: {AllowanceUSD: 12}}}
	m := Pool([]AccountWindows{a}, now)
	if m.Monthly.Present || !m.Rolling.Present || !m.Any() {
		t.Fatalf("meters = %+v", m)
	}
	if (Meters{}).Any() {
		t.Fatal("empty meters must report Any false")
	}
}

func TestForAccountsPicksTightestSlot(t *testing.T) {
	a := AccountWindows{ID: "a", Windows: map[Slot]Window{
		Rolling: {AllowanceUSD: 12, UsedUSD: 2, ResetsAt: now.Add(time.Hour)},
		Weekly:  {AllowanceUSD: 30, UsedUSD: 29, ResetsAt: now.Add(48 * time.Hour)},
	}}
	b := ForAccounts([]AccountWindows{a}, now)
	if !b.OK || b.Slot != Weekly {
		t.Fatalf("budget = %+v, want weekly", b)
	}
	if !near(b.LimitUSD, 30) || !near(b.SpentUSD, 29) || !b.ResetsAt.Equal(now.Add(48*time.Hour)) {
		t.Fatalf("budget figures = %+v", b)
	}
}

func TestForAccountsOnlyGivenAccounts(t *testing.T) {
	a := AccountWindows{ID: "a", Windows: map[Slot]Window{Rolling: {AllowanceUSD: 12, UsedUSD: 1}}}
	b := AccountWindows{ID: "b", Windows: map[Slot]Window{Rolling: {AllowanceUSD: 100, UsedUSD: 0}}}
	got := ForAccounts([]AccountWindows{a}, now)
	if !near(got.LimitUSD, 12) {
		t.Fatalf("limit = %v, want 12 (account b must be ignored)", got.LimitUSD)
	}
	_ = b
}

func TestForAccountsNoWindows(t *testing.T) {
	if ForAccounts(nil, now).OK {
		t.Fatal("no windows must give OK false")
	}
}

// TestPoolIgnoresStaleResetTimes: a reading whose reset is already in the past
// must not pull the pool's reset time back into the past.
func TestPoolIgnoresStaleResetTimes(t *testing.T) {
	stale := AccountWindows{ID: "stale", Windows: map[Slot]Window{
		Rolling: {AllowanceUSD: 12, UsedUSD: 1, ResetsAt: now.Add(-time.Hour)}}}
	fresh := AccountWindows{ID: "fresh", Windows: map[Slot]Window{
		Rolling: {AllowanceUSD: 12, UsedUSD: 1, ResetsAt: now.Add(2 * time.Hour)}}}
	m := Pool([]AccountWindows{stale, fresh}, now)
	if !m.Rolling.ResetsAt.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("Pool resetsAt = %v, want the future reset %v", m.Rolling.ResetsAt, now.Add(2*time.Hour))
	}
	b := ForAccounts([]AccountWindows{stale, fresh}, now)
	if !b.ResetsAt.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("ForAccounts resetsAt = %v, want the future reset", b.ResetsAt)
	}
	onlyStale := ForAccounts([]AccountWindows{stale}, now)
	if !onlyStale.ResetsAt.IsZero() {
		t.Fatalf("only stale resets: resetsAt = %v, want zero", onlyStale.ResetsAt)
	}
}

// What was used stays what was used: a bench only says until when the
// account serves nothing.
func TestReadingsKeepTheRealUsageOfABenchedAccount(t *testing.T) {
	now := time.Now()
	a := accounts.Account{ID: "a", Enabled: true, CooldownUntil: now.Add(time.Minute), Quota: quota.Usage{
		Monthly: quota.Window{Status: "ok", Percent: 10, ResetsAt: now.Add(100 * time.Hour), Allowance: 60},
	}}
	r := Readings(a, now)
	if w := r.Windows[Monthly]; w.UsedUSD != 6 || w.Limited || !r.BenchedUntil.Equal(a.CooldownUntil) {
		t.Fatalf("readings = %+v, want $6 used and the bench's end", r)
	}
	if m := Pool([]AccountWindows{r}, now).Monthly; m.Percent != 10 || !m.Limited {
		t.Fatalf("pool = %+v, want 10 %% and no account that can serve", m)
	}
	a.CooldownUntil = now.Add(-time.Second)
	if r := Readings(a, now); !r.BenchedUntil.IsZero() {
		t.Fatalf("an ended bench is still reported: %+v", r)
	}
	a.Enabled = false
	if r := Readings(a, now); len(r.Windows) != 0 {
		t.Fatalf("a disabled account has readings: %+v", r)
	}
}
