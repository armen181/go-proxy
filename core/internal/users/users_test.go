package users

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

func TestRegistryCRUDAndTokens(t *testing.T) {
	reg := NewRegistry()

	// Create returns the plaintext token once.
	u, token, err := reg.Create("Alice", true, 0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if u.Name != "Alice" || !u.Enabled {
		t.Fatalf("created user wrong: %+v", u)
	}
	if len(token) != 64 {
		t.Fatalf("token length = %d, want 64", len(token))
	}
	if u.TokenHash != HashToken(token) {
		t.Fatalf("runtime token hash mismatch (should hold the hash)")
	}

	// The stored hash matches.
	got, ok := reg.Get(u.ID)
	if !ok {
		t.Fatalf("get missing")
	}
	if got.TokenHash != HashToken(token) {
		t.Fatalf("stored hash mismatch")
	}

	// ByToken resolves the presented token.
	if id := reg.ByToken(token); id != u.ID {
		t.Fatalf("ByToken = %q, want %q", id, u.ID)
	}
	// Unknown token → "".
	if id := reg.ByToken("nope"); id != "" {
		t.Fatalf("ByToken(unknown) = %q", id)
	}

	// Update toggles enabled.
	if _, err := reg.Update(u.ID, nil, boolPtr(false), nil); err != nil {
		t.Fatalf("update: %v", err)
	}
	if id := reg.ByToken(token); id != "" {
		t.Fatalf("disabled user still resolves: %q", id)
	}
	upd, _ := reg.Get(u.ID)
	if upd.Enabled {
		t.Fatalf("update did not disable")
	}

	// Regenerate invalidates the old token.
	// (Re-enable first — the user was disabled above.)
	if _, err := reg.Update(u.ID, nil, boolPtr(true), nil); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	newTok, err := reg.RegenerateToken(u.ID)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if newTok == token {
		t.Fatalf("regenerated token identical")
	}
	if id := reg.ByToken(token); id != "" {
		t.Fatalf("old token still valid after regenerate")
	}
	if id := reg.ByToken(newTok); id != u.ID {
		t.Fatalf("new token not resolved")
	}

	// Delete removes.
	if err := reg.Delete(u.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok := reg.Get(u.ID); ok {
		t.Fatalf("user still present after delete")
	}
	if id := reg.ByToken(newTok); id != "" {
		t.Fatalf("deleted user token still resolves")
	}
}

func TestRegistryApplyConfig(t *testing.T) {
	cfg := config.New()
	cfg.Users = []config.User{
		{ID: "u1", Name: "Bob", TokenHash: HashToken("tok-bob"), Enabled: true, CreatedAt: time.Now().UTC().Format(time.RFC3339)},
	}
	reg := NewRegistry()
	reg.ApplyConfig(cfg)

	if reg.Count() != 1 {
		t.Fatalf("count = %d", reg.Count())
	}
	if id := reg.ByToken("tok-bob"); id != "u1" {
		t.Fatalf("ByToken = %q", id)
	}
	out := reg.ConfigUsers()
	if len(out) != 1 || out[0].TokenHash == "" {
		t.Fatalf("ConfigUsers wrong: %+v", out)
	}
}

// TestMonthlyBudgetWiring covers the budget round trip: Create stores it,
// Update patches it (nil keeps the current value, negative clamps to 0),
// ApplyConfig/ConfigUsers persist it.
func TestMonthlyBudgetWiring(t *testing.T) {
	reg := NewRegistry()

	// Create with a budget.
	u, _, err := reg.Create("Budgeted", true, 25.0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if u.MonthlyBudget != 25.0 {
		t.Fatalf("created budget = %v, want 25", u.MonthlyBudget)
	}
	got, _ := reg.Get(u.ID)
	if got.MonthlyBudget != 25.0 {
		t.Fatalf("stored budget = %v, want 25", got.MonthlyBudget)
	}

	// Create without a budget defaults to 0 (unlimited).
	free, _, err := reg.Create("Free", true, 0)
	if err != nil {
		t.Fatalf("create free: %v", err)
	}
	if free.MonthlyBudget != 0 {
		t.Fatalf("default budget = %v, want 0", free.MonthlyBudget)
	}

	// Update patches the budget.
	if _, err := reg.Update(u.ID, nil, nil, floatPtr(40)); err != nil {
		t.Fatalf("update budget: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.MonthlyBudget != 40 {
		t.Fatalf("updated budget = %v, want 40", got.MonthlyBudget)
	}

	// nil keeps the current value.
	if _, err := reg.Update(u.ID, nil, boolPtr(true), nil); err != nil {
		t.Fatalf("update nil budget: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.MonthlyBudget != 40 {
		t.Fatalf("nil budget clobbered value: %v", got.MonthlyBudget)
	}

	// Negative clamps to 0 (unlimited).
	if _, err := reg.Update(u.ID, nil, nil, floatPtr(-5)); err != nil {
		t.Fatalf("update negative budget: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.MonthlyBudget != 0 {
		t.Fatalf("negative budget = %v, want 0", got.MonthlyBudget)
	}

	// ApplyConfig reads the budget from config.User.
	cfg := config.New()
	cfg.Users = []config.User{
		{ID: "c1", Name: "Cfg", TokenHash: HashToken("tok-cfg"), Enabled: true, MonthlyBudget: 12.5},
	}
	reg2 := NewRegistry()
	reg2.ApplyConfig(cfg)
	c1, ok := reg2.Get("c1")
	if !ok || c1.MonthlyBudget != 12.5 {
		t.Fatalf("ApplyConfig budget = %+v, ok=%v", c1, ok)
	}

	// ConfigUsers writes it back.
	out := reg2.ConfigUsers()
	if len(out) != 1 || out[0].MonthlyBudget != 12.5 {
		t.Fatalf("ConfigUsers budget = %+v", out)
	}
}

// TestMonthlySpend verifies the calendar-month spend sum: only matching-user
// records in the same year+month as now count.
func TestMonthlySpend(t *testing.T) {
	reg := NewRegistry()
	now := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	recs := []store.RequestRecord{
		{UserID: "u1", Time: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), EstimatedCost: 1.0},
		{UserID: "u1", Time: time.Date(2026, 8, 18, 11, 0, 0, 0, time.UTC), EstimatedCost: 2.5},
		// Same user, previous month → excluded.
		{UserID: "u1", Time: time.Date(2026, 7, 31, 23, 59, 0, 0, time.UTC), EstimatedCost: 99.0},
		// Same user, next year → excluded.
		{UserID: "u1", Time: time.Date(2027, 8, 1, 0, 0, 0, 0, time.UTC), EstimatedCost: 99.0},
		// Different user → excluded.
		{UserID: "u2", Time: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), EstimatedCost: 50.0},
		// Unattributed → excluded.
		{UserID: "", Time: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), EstimatedCost: 50.0},
	}
	if got := reg.MonthlySpend(recs, "u1", now); got != 3.5 {
		t.Fatalf("MonthlySpend(u1) = %v, want 3.5", got)
	}
	if got := reg.MonthlySpend(recs, "u2", now); got != 50.0 {
		t.Fatalf("MonthlySpend(u2) = %v, want 50.0", got)
	}
	if got := reg.MonthlySpend(nil, "u1", now); got != 0 {
		t.Fatalf("MonthlySpend(empty) = %v, want 0", got)
	}
}

func boolPtr(b bool) *bool { return &b }

func floatPtr(f float64) *float64 { return &f }
