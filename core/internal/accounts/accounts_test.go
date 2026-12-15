package accounts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// errPollTest stands in for an upstream usage-poll failure.
var errPollTest = errors.New("poll failed")

// mockZen serves /v1/usage with per-key responses.
func mockZen(t *testing.T, usageByKey map[string]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		key := ""
		if len(auth) > 7 && auth[:7] == "Bearer " {
			key = auth[7:]
		}
		body, ok := usageByKey[key]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestMaskKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"sk-abcdefghijklmnopqrstuvwxyz1234", "sk-…1234"},
		{"", ""},
		{"short", "•••••"},
	}
	for _, c := range cases {
		if got := MaskKey(c.in); got != c.want {
			t.Errorf("MaskKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRegistryCRUD(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	// No network calls for AddKnown.
	a := reg.AddKnown("Work", "sk-test", true, config.ProviderOpenCode)
	if a.ID == "" {
		t.Fatalf("missing id")
	}
	if got, ok := reg.Get(a.ID); !ok || got.Name != "Work" {
		t.Fatalf("Get failed: %+v", got)
	}
	if len(reg.List()) != 1 {
		t.Fatalf("List len = %d", len(reg.List()))
	}
	name := "Work2"
	if _, err := reg.Update(a.ID, UpdatePatch{Name: &name}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := reg.Delete(a.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := reg.Delete(a.ID); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestRegistryOrder(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	a1 := reg.AddKnown("A", "sk-a", true, config.ProviderOpenCode)
	a2 := reg.AddKnown("B", "sk-b", true, config.ProviderOpenCode)
	if err := reg.SetOrder([]string{a2.ID, a1.ID}); err != nil {
		t.Fatalf("SetOrder: %v", err)
	}
	got := reg.Order()
	if got[0] != a2.ID || got[1] != a1.ID {
		t.Fatalf("order = %v", got)
	}
	if err := reg.SetOrder([]string{a1.ID}); err == nil {
		t.Fatalf("expected error for missing account")
	}
}

func TestRegistryAddValidatesKey(t *testing.T) {
	srv := mockZen(t, map[string]string{
		"sk-good": `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T16:47:46.782Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.000Z"},"monthly":{"status":"ok","percent":42,"resetsAt":"2026-08-25T12:53:38.000Z"}}}`,
	})
	client := upstream.NewWithClient(srv.URL, &http.Client{})
	reg := NewRegistry(client, nil)

	acct, err := reg.Add(context.Background(), "Good", "sk-good", true, config.ProviderOpenCode)
	if err != nil {
		t.Fatalf("Add with valid key failed: %v", err)
	}
	if acct.State != quota.StateOK {
		t.Fatalf("state = %v, want ok", acct.State)
	}
	if acct.Quota.Monthly.Percent != 42 {
		t.Fatalf("usage not stored: %+v", acct.Quota)
	}

	if _, err := reg.Add(context.Background(), "Bad", "sk-bad", true, config.ProviderOpenCode); err == nil {
		t.Fatalf("Add with invalid key should fail")
	}
}

func TestRegistryApplyUsageAndCooldown(t *testing.T) {
	srv := mockZen(t, map[string]string{})
	reg := NewRegistry(upstream.NewWithClient(srv.URL, &http.Client{}), nil)
	acct := reg.AddKnown("A", "sk-a", true, config.ProviderOpenCode)

	okUsage := quota.Usage{Monthly: quota.Window{Status: "ok", Percent: 10, ResetsAt: time.Now().Add(24 * time.Hour)}}
	prev, next := reg.ApplyUsage(acct.ID, okUsage)
	if prev != quota.StateUnknown || next != quota.StateOK {
		t.Fatalf("ApplyUsage transition = %v→%v", prev, next)
	}

	limitUsage := quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(time.Hour)}}
	prev, next = reg.ApplyUsage(acct.ID, limitUsage)
	if next != quota.StateRateLimited {
		t.Fatalf("ApplyUsage limited = %v", next)
	}

	// Cooldown marking.
	until := time.Now().Add(30 * time.Minute)
	reg.MarkCooldown(acct.ID, until, quota.WindowMonthly)
	a, _ := reg.Get(acct.ID)
	if a.IsHealthy() {
		t.Fatalf("expected unhealthy during cooldown")
	}
	if a.Quota.Monthly.Status != "rate-limited" {
		t.Fatalf("cooldown did not mark window rate-limited: %+v", a.Quota.Monthly)
	}
}

func TestRegistryApplyConfigAndRestoreState(t *testing.T) {
	cfg := config.New()
	cfg.Accounts = []config.Account{
		{ID: "a1", Name: "Work", Key: "sk-1", Enabled: true},
		{ID: "a2", Name: "Personal", Key: "sk-2", Enabled: false},
	}
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.ApplyConfig(cfg)
	if len(reg.List()) != 2 {
		t.Fatalf("ApplyConfig loaded %d accounts", len(reg.List()))
	}
	snaps := reg.SnapshotForState()
	// Restore into a fresh registry.
	reg2 := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg2.ApplyConfig(cfg)
	u := quota.Usage{Monthly: quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: time.Now().Add(9 * 24 * time.Hour)}}
	snaps[0].Quota = u
	snaps[0].State = quota.StateRateLimited
	reg2.RestoreState(snaps)
	a, _ := reg2.Get("a1")
	if !a.Quota.HardLimited() {
		t.Fatalf("RestoreState did not apply quota")
	}
}

func TestRegistryPollerSourceContract(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.AddKnown("A", "sk-a", true, config.ProviderOpenCode)
	refs := reg.PollerAccounts()
	if len(refs) != 1 || refs[0].Key != "sk-a" {
		t.Fatalf("PollerAccounts: %+v", refs)
	}
}

func TestRegistryCommandCodeAdd(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha/billing/credits":
			if r.Header.Get("Authorization") != "Bearer sk-cmd" {
				t.Fatalf("auth = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"credits":{"belowThreshold":false,"monthlyCredits":60,"purchasedCredits":0,"freeCredits":0},
			  "windowLimits":{"limited":true,"fiveHour":{"used":2,"cap":14,"exceeded":false,"resetAt":1786965931514},
			  "weekly":{"used":2,"cap":35,"exceeded":false,"resetAt":1787552731514}}}`))
		case "/alpha/billing/subscriptions":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2026-09-18T18:33:20.000Z"}}`))
		case "/alpha/usage/summary":
			_, _ = w.Write([]byte(`{"totalCost":1.5}`))
		case "/provider/v1/models":
			// GOAT-plan credential: 200 → entitled (noApiAccess stays false).
			if r.Header.Get("Authorization") != "Bearer sk-cmd" {
				t.Fatalf("entitlement auth = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	command := upstream.NewCommandClientWithClient(srv.URL, &http.Client{})
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), command)

	acct, err := reg.Add(context.Background(), "Command", "sk-cmd", true, config.ProviderCommandCode)
	if err != nil {
		t.Fatalf("Add commandcode: %v", err)
	}
	if acct.Provider != config.ProviderCommandCode {
		t.Fatalf("provider = %q", acct.Provider)
	}
	if acct.Quota.Rolling.Percent < 14.2 || acct.Quota.Rolling.Percent > 14.3 {
		t.Fatalf("rolling percent = %v (want ~14.3)", acct.Quota.Rolling.Percent)
	}
	if acct.NoApiAccess {
		t.Fatalf("entitled key must not be flagged noApiAccess")
	}
	refs := reg.PollerAccounts()
	if len(refs) != 1 || refs[0].Provider != config.ProviderCommandCode {
		t.Fatalf("PollerAccounts: %+v", refs)
	}
}

// TestRegistryCommandCodeAddPlanGated: a commandcode key whose entitlement
// probe answers 403 upgrade_required is added fine but flagged NoApiAccess.
func TestRegistryCommandCodeAddPlanGated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha/billing/credits":
			_, _ = w.Write([]byte(`{"credits":{"belowThreshold":false,"monthlyCredits":60,"purchasedCredits":0,"freeCredits":0},
			  "windowLimits":{"limited":true,"fiveHour":{"used":2,"cap":14,"exceeded":false,"resetAt":1786965931514},
			  "weekly":{"used":2,"cap":35,"exceeded":false,"resetAt":1787552731514}}}`))
		case "/alpha/billing/subscriptions":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"active","planId":"individual-goat","currentPeriodEnd":"2026-09-18T18:33:20.000Z"}}`))
		case "/alpha/usage/summary":
			_, _ = w.Write([]byte(`{"totalCost":1.5}`))
		case "/provider/v1/models":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"type":"upgrade_required","message":"Your Go plan doesn't include API access"}}`))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	command := upstream.NewCommandClientWithClient(srv.URL, &http.Client{})
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), command)

	acct, err := reg.Add(context.Background(), "GoPlan", "sk-go", true, config.ProviderCommandCode)
	if err != nil {
		t.Fatalf("Add commandcode: %v", err)
	}
	if !acct.NoApiAccess {
		t.Fatalf("plan-gated key must be flagged noApiAccess")
	}
	if acct.Invalid {
		t.Fatalf("plan-gated key must NOT be marked invalid")
	}
	// The flag also surfaces on List (consulted from the remembered memory).
	listed, ok := reg.Get(acct.ID)
	if !ok || !listed.NoApiAccess {
		t.Fatalf("List/Get must surface NoApiAccess: %+v", listed)
	}
}

func TestRegistryCommandCodeWithoutClient(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	if _, err := reg.Add(context.Background(), "C", "k", true, config.ProviderCommandCode); err == nil {
		t.Fatal("expected error when command client is nil")
	}
}

// TestRegistryOpenDesignAdd: an open-design account is validated with a live
// catalog fetch (there is no usage endpoint); the reported quota is zero and
// a rejected key fails validation.
func TestRegistryOpenDesignAdd(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		auth = r.Header.Get("Authorization")
		if auth != "Bearer sk-amr-test" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid token"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4.1-flash"}]}`))
	}))
	defer srv.Close()
	od := upstream.NewOpenDesignClientWithClient(srv.URL+"/v1", "", &http.Client{})
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.SetOpenDesignClient(od)

	acct, err := reg.Add(context.Background(), "Open-Design", "sk-amr-test", true, config.ProviderOpenDesign)
	if err != nil {
		t.Fatalf("Add open-design: %v", err)
	}
	if acct.Provider != config.ProviderOpenDesign {
		t.Fatalf("provider = %q", acct.Provider)
	}
	if !acct.Quota.IsZero() {
		t.Fatalf("quota = %+v, want zero (no usage endpoint)", acct.Quota)
	}
	if auth != "Bearer sk-amr-test" {
		t.Fatalf("probe auth = %q", auth)
	}
	// A rejected key fails validation.
	if _, err := reg.Add(context.Background(), "Bad", "sk-bad", true, config.ProviderOpenDesign); err == nil {
		t.Fatal("expected validation failure for a rejected key")
	}
	// Without the client the provider reports a clear configuration error.
	reg2 := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	if _, err := reg2.Add(context.Background(), "X", "sk-x", true, config.ProviderOpenDesign); err == nil {
		t.Fatal("expected error when open-design client is nil")
	}
}

// --- poll-driven cooldown retirement + staleness (F1/F3/F7) ---

// healthyUsage is a fully-healthy snapshot (every window well under threshold).
func healthyUsage(percent float64) quota.Usage {
	return quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: percent, ResetsAt: time.Now().Add(2 * time.Hour)},
		Weekly:  quota.Window{Status: "ok", Percent: percent, ResetsAt: time.Now().Add(30 * time.Hour)},
		Monthly: quota.Window{Status: "ok", Percent: percent, ResetsAt: time.Now().Add(9 * 24 * time.Hour)},
	}
}

// TestApplyUsageRetiresUpstreamCooldown: a 429 cooldown must not outlive the
// condition that caused it. The usage API is the source of truth for the
// windows, so a poll that proves the account healthy retires the cooldown —
// otherwise one GoUsageLimitError benched the account for the full retry-after
// (up to the monthly reset, days away) after it had already recovered.
func TestApplyUsageRetiresUpstreamCooldown(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	a := reg.AddKnown("a", "sk-a", true, config.ProviderOpenCode)

	reg.MarkCooldown(a.ID, time.Now().Add(48*time.Hour), quota.WindowMonthly)
	got, _ := reg.Get(a.ID)
	if got.CooldownUntil.IsZero() || got.CooldownManual {
		t.Fatalf("cooldown = %v manual = %v, want an upstream cooldown", got.CooldownUntil, got.CooldownManual)
	}
	if got.State != quota.StateRateLimited {
		t.Fatalf("state = %q, want rate-limited", got.State)
	}

	reg.ApplyUsage(a.ID, healthyUsage(10))
	got, _ = reg.Get(a.ID)
	if !got.CooldownUntil.IsZero() || got.CooldownLimit != "" {
		t.Fatalf("cooldown survived a healthy poll: %v / %q", got.CooldownUntil, got.CooldownLimit)
	}
	if got.State != quota.StateOK {
		t.Fatalf("state = %q, want ok", got.State)
	}
}

// TestApplyUsageKeepsCooldownWhileStillHot: a poll that still shows a hot
// window leaves the cooldown in place.
func TestApplyUsageKeepsCooldownWhileStillHot(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	a := reg.AddKnown("a", "sk-a", true, config.ProviderOpenCode)
	until := time.Now().Add(48 * time.Hour)
	reg.MarkCooldown(a.ID, until, quota.WindowMonthly)

	reg.ApplyUsage(a.ID, healthyUsage(99.5)) // over the 0.98 threshold
	got, _ := reg.Get(a.ID)
	if got.CooldownUntil.IsZero() {
		t.Fatal("cooldown retired while the poll still shows a hot window")
	}
	if got.State != quota.StateNearLimit {
		t.Fatalf("state = %q, want near-limit", got.State)
	}
}

// TestApplyUsageKeepsManualCooldown: an operator-imposed cooldown is not an
// upstream signal and must survive a healthy poll until it is cleared.
func TestApplyUsageKeepsManualCooldown(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	a := reg.AddKnown("a", "sk-a", true, config.ProviderOpenCode)

	until := time.Now().Add(48 * time.Hour)
	if _, err := reg.Update(a.ID, UpdatePatch{Cooldown: &until}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ := reg.Get(a.ID)
	if !got.CooldownManual {
		t.Fatal("operator cooldown not flagged manual")
	}

	reg.ApplyUsage(a.ID, healthyUsage(5))
	got, _ = reg.Get(a.ID)
	if got.CooldownUntil.IsZero() {
		t.Fatal("operator cooldown was retired by a poll")
	}

	if _, err := reg.Update(a.ID, UpdatePatch{ClearCooldown: true}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	got, _ = reg.Get(a.ID)
	if !got.CooldownUntil.IsZero() || got.CooldownManual {
		t.Fatalf("explicit clear left %v manual=%v", got.CooldownUntil, got.CooldownManual)
	}
}

// TestApplyUsageNotifiesOnEveryPoll: the router snapshot compares each account
// percent against the switch threshold, so it must be rebuilt on EVERY poll —
// not only when an account changes state — or routing runs on a percent that
// can be a whole poll interval stale.
func TestApplyUsageNotifiesOnEveryPoll(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	var notifies int
	reg.SetOnChange(func() { notifies++ })
	a := reg.AddKnown("a", "sk-a", true, config.ProviderOpenCode)

	notifies = 0
	// ok → ok: no state transition, but the percent changed every time.
	reg.ApplyUsage(a.ID, healthyUsage(10))
	reg.ApplyUsage(a.ID, healthyUsage(20))
	reg.ApplyUsage(a.ID, healthyUsage(30))
	if notifies != 3 {
		t.Fatalf("notify count = %d, want 3 (one per poll)", notifies)
	}
}

// TestApplyPollFailureMarksStale: a broken usage endpoint must not leave an
// account routing on an arbitrarily old percent forever.
func TestApplyPollFailureMarksStale(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	a := reg.AddKnown("a", "sk-a", true, config.ProviderOpenCode)
	reg.ApplyUsage(a.ID, healthyUsage(10))

	for i := 1; i < maxPollFailures; i++ {
		reg.ApplyPollFailure(a.ID, errPollTest)
		got, _ := reg.Get(a.ID)
		if got.Stale {
			t.Fatalf("stale after %d failures, want %d", i, maxPollFailures)
		}
		if got.PollFailures != i {
			t.Fatalf("pollFailures = %d, want %d", got.PollFailures, i)
		}
	}
	reg.ApplyPollFailure(a.ID, errPollTest)
	got, _ := reg.Get(a.ID)
	if !got.Stale || got.PollFailures != maxPollFailures {
		t.Fatalf("stale = %v failures = %d, want stale after %d", got.Stale, got.PollFailures, maxPollFailures)
	}

	// A successful poll clears both the streak and the flag.
	reg.ApplyUsage(a.ID, healthyUsage(10))
	got, _ = reg.Get(a.ID)
	if got.Stale || got.PollFailures != 0 {
		t.Fatalf("recovery left stale = %v failures = %d", got.Stale, got.PollFailures)
	}
}

// TestApplyPollFailureUnknownAccount: a failure for a deleted account is a no-op.
func TestApplyPollFailureUnknownAccount(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.ApplyPollFailure("missing", errPollTest) // must not panic
}

// TestHasHotAccount drives the poller's fast-mode heuristic: fast polling
// while any account sits within the margin of the switch threshold.
func TestHasHotAccount(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	if reg.HasHotAccount() {
		t.Fatal("empty registry reported hot")
	}

	a := reg.AddKnown("a", "sk-a", true, config.ProviderOpenCode)
	if reg.HasHotAccount() {
		t.Fatal("unknown quota reported hot")
	}

	// 94%: below the 98% threshold but inside the 5-point margin.
	reg.ApplyUsage(a.ID, healthyUsage(94))
	if !reg.HasHotAccount() {
		t.Fatal("account inside the threshold margin not reported hot")
	}

	// Comfortably clear → not hot.
	reg.ApplyUsage(a.ID, healthyUsage(10))
	if reg.HasHotAccount() {
		t.Fatal("healthy account reported hot")
	}

	// Near-limit / rate-limited states are hot regardless of percent.
	reg.ApplyUsage(a.ID, healthyUsage(99))
	if !reg.HasHotAccount() {
		t.Fatal("near-limit account not reported hot")
	}

	// Disabled accounts never make the poller run fast.
	no := false
	if _, err := reg.Update(a.ID, UpdatePatch{Enabled: &no}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if reg.HasHotAccount() {
		t.Fatal("disabled account reported hot")
	}
}

// TestApplyUsageUnknownAccount: a poll result for a deleted account is a no-op.
func TestApplyUsageUnknownAccount(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	prev, next := reg.ApplyUsage("missing", healthyUsage(10))
	if prev != quota.StateUnknown || next != quota.StateUnknown {
		t.Fatalf("ApplyUsage(missing) = %v/%v, want unknown/unknown", prev, next)
	}
}

// TestAdvisoryUsageNeverChangesState: an Open-Design control-plane reading is
// display-only. It is stored for the gauges but never classifies the account,
// never makes it hot, and never clears/dirties cooldown state.
func TestAdvisoryUsageNeverChangesState(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	a := reg.AddKnown("od1", "sk-amr-runtime", true, config.ProviderOpenDesign)
	key := "vela_ctrl_control"
	if _, err := reg.Update(a.ID, UpdatePatch{ControlKey: &key}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	advisory := quota.Usage{
		Rolling:  quota.Window{Status: "rate-limited", Percent: 100},
		Weekly:   quota.Window{Status: "rate-limited", Percent: 100},
		Advisory: true,
	}
	prev, next := reg.ApplyUsage(a.ID, advisory)
	if prev != quota.StateUnknown || next != quota.StateUnknown {
		t.Fatalf("advisory ApplyUsage = %v/%v, want unknown/unknown", prev, next)
	}
	got, _ := reg.Get(a.ID)
	if got.State != quota.StateUnknown {
		t.Fatalf("state = %v, want unknown (advisory must not classify)", got.State)
	}
	if !got.QuotaAdvisory {
		t.Fatal("QuotaAdvisory not set")
	}
	if got.CooldownUntil != (time.Time{}) {
		t.Fatalf("advisory usage set a cooldown: %v", got.CooldownUntil)
	}
	if reg.HasHotAccount() {
		t.Fatal("advisory usage made the account hot")
	}

	// The same shape from an authoritative credential does classify.
	auth := advisory
	auth.Advisory = false
	prev, next = reg.ApplyUsage(a.ID, auth)
	if prev != quota.StateUnknown || next != quota.StateRateLimited {
		t.Fatalf("authoritative ApplyUsage = %v/%v, want unknown/rate-limited", prev, next)
	}
	got, _ = reg.Get(a.ID)
	if got.QuotaAdvisory {
		t.Fatal("QuotaAdvisory stayed set after an authoritative reading")
	}
}

// TestControlKeyConfigRoundTrip: the control key follows the account through
// ApplyConfig → ConfigAccounts, and is dropped when the provider changes.
func TestControlKeyConfigRoundTrip(t *testing.T) {
	cfg := config.New()
	cfg.Accounts = []config.Account{{
		ID: "a1", Name: "OD", Key: "sk-amr-runtime", ControlKey: "vela_ctrl_control",
		Enabled: true, Provider: config.ProviderOpenDesign,
	}}
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.ApplyConfig(cfg)

	out := reg.ConfigAccounts()
	if len(out) != 1 || out[0].ControlKey != "vela_ctrl_control" {
		t.Fatalf("config accounts = %+v, want the control key preserved", out)
	}

	// Switching away from open-design clears it.
	oc := config.ProviderOpenCode
	if _, err := reg.Update("a1", UpdatePatch{Provider: &oc}); err != nil {
		t.Fatalf("Update provider: %v", err)
	}
	got, _ := reg.Get("a1")
	if got.ControlKey != "" {
		t.Fatalf("control key = %q, want cleared on provider change", got.ControlKey)
	}
}
