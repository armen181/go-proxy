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
	u, token, err := reg.Create("Alice", true, 0, 0, 0, nil, nil)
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
	if _, err := reg.Update(u.ID, nil, boolPtr(false), nil, nil, nil, nil, nil); err != nil {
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
	if _, err := reg.Update(u.ID, nil, boolPtr(true), nil, nil, nil, nil, nil); err != nil {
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
	u, _, err := reg.Create("Budgeted", true, 25.0, 0, 0, nil, nil)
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
	free, _, err := reg.Create("Free", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatalf("create free: %v", err)
	}
	if free.MonthlyBudget != 0 {
		t.Fatalf("default budget = %v, want 0", free.MonthlyBudget)
	}

	// Update patches the budget.
	if _, err := reg.Update(u.ID, nil, nil, floatPtr(40), nil, nil, nil, nil); err != nil {
		t.Fatalf("update budget: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.MonthlyBudget != 40 {
		t.Fatalf("updated budget = %v, want 40", got.MonthlyBudget)
	}

	// nil keeps the current value.
	if _, err := reg.Update(u.ID, nil, boolPtr(true), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("update nil budget: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.MonthlyBudget != 40 {
		t.Fatalf("nil budget clobbered value: %v", got.MonthlyBudget)
	}

	// Negative clamps to 0 (unlimited).
	if _, err := reg.Update(u.ID, nil, nil, floatPtr(-5), nil, nil, nil, nil); err != nil {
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

func intPtr(i int) *int { return &i }

// TestRateLimitAllow covers the Allow rate limiter: under-limit requests are
// allowed and counted, at-limit requests are rejected with retry-after, TPM
// accumulates token estimates, and the RPM bucket resets across a minute
// boundary (deterministic via the injected clock).
func TestRateLimitAllow(t *testing.T) {
	reg := NewRegistry()
	reg.ApplyConfig(&config.Config{Users: []config.User{
		{ID: "u1", Name: "RPM1", TokenHash: HashToken("tok-1"), Enabled: true, RPM: 2},
		{ID: "u2", Name: "TPM", TokenHash: HashToken("tok-2"), Enabled: true, TPM: 100},
		{ID: "u3", Name: "Free", TokenHash: HashToken("tok-3"), Enabled: true},
	}})

	base := time.Date(2026, 8, 18, 12, 0, 30, 0, time.UTC) // :30 → retryAfter 30

	// Under the RPM cap → allowed.
	if ok, ra := reg.allowAt("u1", 0, base); !ok || ra != 0 {
		t.Fatalf("1st rpm: ok=%v ra=%d, want true/0", ok, ra)
	}
	if ok, _ := reg.allowAt("u1", 0, base); !ok {
		t.Fatalf("2nd rpm: want allowed")
	}
	// At the cap → rejected with seconds until rollover (30s in).
	if ok, ra := reg.allowAt("u1", 0, base); ok || ra != 30 {
		t.Fatalf("3rd rpm: ok=%v ra=%d, want false/30", ok, ra)
	}

	// TPM accumulates estimates: 2×50 allowed, third (50) pushes past 100.
	if ok, _ := reg.allowAt("u2", 50, base); !ok {
		t.Fatalf("tpm 1st: want allowed")
	}
	if ok, _ := reg.allowAt("u2", 50, base); !ok {
		t.Fatalf("tpm 2nd: want allowed")
	}
	if ok, ra := reg.allowAt("u2", 50, base); ok || ra != 30 {
		t.Fatalf("tpm 3rd: ok=%v ra=%d, want false/30", ok, ra)
	}
	// Rejected requests must NOT increment the token count.
	if ok, _ := reg.allowAt("u2", 50, base); ok {
		t.Fatalf("tpm after reject: still allowed")
	}

	// Unlimited user is always allowed.
	for i := 0; i < 5; i++ {
		if ok, _ := reg.allowAt("u3", 100000, base); !ok {
			t.Fatalf("free user rejected")
		}
	}
	// Unknown user is always allowed.
	if ok, _ := reg.allowAt("ghost", 999, base); !ok {
		t.Fatalf("unknown user rejected")
	}

	// Minute boundary: the RPM bucket resets (same second, next minute).
	next := base.Add(time.Minute)
	if ok, _ := reg.allowAt("u1", 0, next); !ok {
		t.Fatalf("rpm after minute rollover: want allowed")
	}
	if ok, _ := reg.allowAt("u1", 0, next); !ok {
		t.Fatalf("rpm 2nd after rollover: want allowed")
	}
	if ok, ra := reg.allowAt("u1", 0, next); ok || ra != 30 {
		t.Fatalf("rpm 3rd after rollover: ok=%v ra=%d, want false/30", ok, ra)
	}

	// Retry-after varies with the second within the minute (u2's TPM bucket
	// still sits in the 12:00 minute from the checks above: 100 tokens used).
	towardEnd := time.Date(2026, 8, 18, 12, 0, 59, 0, time.UTC)
	if ok, ra := reg.allowAt("u2", 1, towardEnd); ok || ra != 1 {
		t.Fatalf("tpm toward end of minute: ok=%v ra=%d, want false/1", ok, ra)
	}
}

// TestRateLimitWiring covers the rpm/tpm round trip through Create, Update
// (nil keeps, negative clamps), ApplyConfig and ConfigUsers.
func TestRateLimitWiring(t *testing.T) {
	reg := NewRegistry()

	// Create with limits.
	u, _, err := reg.Create("Limited", true, 0, 10, 10000, nil, nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if u.RPM != 10 || u.TPM != 10000 {
		t.Fatalf("created limits rpm=%d tpm=%d, want 10/10000", u.RPM, u.TPM)
	}
	got, _ := reg.Get(u.ID)
	if got.RPM != 10 || got.TPM != 10000 {
		t.Fatalf("stored limits rpm=%d tpm=%d", got.RPM, got.TPM)
	}

	// Create without limits defaults to 0 (unlimited).
	free, _, err := reg.Create("Free", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatalf("create free: %v", err)
	}
	if free.RPM != 0 || free.TPM != 0 {
		t.Fatalf("default limits rpm=%d tpm=%d, want 0/0", free.RPM, free.TPM)
	}

	// Update patches the limits.
	if _, err := reg.Update(u.ID, nil, nil, nil, intPtr(20), intPtr(20000), nil, nil); err != nil {
		t.Fatalf("update limits: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.RPM != 20 || got.TPM != 20000 {
		t.Fatalf("updated limits rpm=%d tpm=%d, want 20/20000", got.RPM, got.TPM)
	}

	// nil keeps the current values.
	if _, err := reg.Update(u.ID, nil, boolPtr(true), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("update nil limits: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.RPM != 20 || got.TPM != 20000 {
		t.Fatalf("nil limits clobbered: rpm=%d tpm=%d", got.RPM, got.TPM)
	}

	// Negative clamps to 0 (unlimited).
	if _, err := reg.Update(u.ID, nil, nil, nil, intPtr(-5), intPtr(-1), nil, nil); err != nil {
		t.Fatalf("update negative limits: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if got.RPM != 0 || got.TPM != 0 {
		t.Fatalf("negative limits = rpm=%d tpm=%d, want 0/0", got.RPM, got.TPM)
	}

	// ApplyConfig reads the limits from config.User.
	cfg := config.New()
	cfg.Users = []config.User{
		{ID: "c1", Name: "Cfg", TokenHash: HashToken("tok-cfg"), Enabled: true, RPM: 7, TPM: 700},
	}
	reg2 := NewRegistry()
	reg2.ApplyConfig(cfg)
	c1, ok := reg2.Get("c1")
	if !ok || c1.RPM != 7 || c1.TPM != 700 {
		t.Fatalf("ApplyConfig limits = %+v, ok=%v", c1, ok)
	}

	// ConfigUsers writes them back.
	out := reg2.ConfigUsers()
	if len(out) != 1 || out[0].RPM != 7 || out[0].TPM != 700 {
		t.Fatalf("ConfigUsers limits = %+v", out)
	}

	// Delete resets the limiter state (a fresh Allow is granted).
	reg3 := NewRegistry()
	reg3.ApplyConfig(&config.Config{Users: []config.User{
		{ID: "d1", Name: "D", TokenHash: HashToken("tok-d"), Enabled: true, RPM: 1},
	}})
	if ok, _ := reg3.allowAt("d1", 0, base()); !ok {
		t.Fatalf("first allow rejected")
	}
	if ok, _ := reg3.allowAt("d1", 0, base()); ok {
		t.Fatalf("second allow should be rejected at rpm=1")
	}
	if err := reg3.Delete("d1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if ok, _ := reg3.allowAt("d1", 0, base()); !ok {
		t.Fatalf("allow after delete should pass (unknown user)")
	}
}

func base() time.Time {
	return time.Date(2026, 8, 18, 12, 0, 30, 0, time.UTC)
}

// TestModelAllowed covers the per-user model access check: an empty allowed
// list permits every model, denied models block regardless of allowed, denied
// wins over allowed, and vendor-prefixed ids match their bare normalized form.
func TestModelAllowed(t *testing.T) {
	reg := NewRegistry()
	reg.ApplyConfig(&config.Config{Users: []config.User{
		{ID: "u1", Name: "All", TokenHash: HashToken("tok-1"), Enabled: true},
		{ID: "u2", Name: "Only", TokenHash: HashToken("tok-2"), Enabled: true,
			AllowedModels: []string{"deepseek-v4-flash"}},
		{ID: "u3", Name: "NoLuna", TokenHash: HashToken("tok-3"), Enabled: true,
			DeniedModels: []string{"gpt-5.6-luna"}},
		{ID: "u4", Name: "Conflict", TokenHash: HashToken("tok-4"), Enabled: true,
			AllowedModels: []string{"deepseek-v4-flash", "gpt-5.6-luna"},
			DeniedModels:  []string{"gpt-5.6-luna"}},
		{ID: "u5", Name: "Prefixed", TokenHash: HashToken("tok-5"), Enabled: true,
			AllowedModels: []string{"deepseek/deepseek-v4-flash"}},
		{ID: "u6", Name: "DeniedPrefixed", TokenHash: HashToken("tok-6"), Enabled: true,
			DeniedModels: []string{"commandcode/deepseek/deepseek-v4-flash"}},
	}})

	// u1: empty allowed → every model allowed.
	for _, m := range []string{"deepseek-v4-flash", "gpt-5.6-luna", "anything-else"} {
		if !reg.ModelAllowed("u1", m) {
			t.Fatalf("u1 (%q) should be allowed (empty allowed list)", m)
		}
	}

	// u2: allowed list restricts.
	if !reg.ModelAllowed("u2", "deepseek-v4-flash") {
		t.Fatalf("u2 should be allowed deepseek-v4-flash (on the allowed list)")
	}
	if reg.ModelAllowed("u2", "gpt-5.6-luna") {
		t.Fatalf("u2 should be denied gpt-5.6-luna (not on the allowed list)")
	}

	// u3: denied list blocks.
	if reg.ModelAllowed("u3", "gpt-5.6-luna") {
		t.Fatalf("u3 should be denied gpt-5.6-luna")
	}
	if !reg.ModelAllowed("u3", "deepseek-v4-flash") {
		t.Fatalf("u3 should be allowed deepseek-v4-flash (only denied gpt-5.6-luna)")
	}

	// u4: denied wins over allowed.
	if reg.ModelAllowed("u4", "gpt-5.6-luna") {
		t.Fatalf("u4 should be denied gpt-5.6-luna (denied wins over allowed)")
	}
	if !reg.ModelAllowed("u4", "deepseek-v4-flash") {
		t.Fatalf("u4 should be allowed deepseek-v4-flash")
	}

	// u5/u6: vendor-prefixed entries match bare ids and vice versa.
	if !reg.ModelAllowed("u5", "deepseek-v4-flash") {
		t.Fatalf("u5 bare model should match prefixed allowed entry")
	}
	if reg.ModelAllowed("u6", "deepseek-v4-flash") {
		t.Fatalf("u6 bare model should be denied by prefixed denied entry")
	}
	if !reg.ModelAllowed("u5", "commandcode/deepseek/deepseek-v4-flash") {
		t.Fatalf("u5 provider-scoped model should match prefixed allowed entry")
	}

	// Unknown user → always allowed.
	if !reg.ModelAllowed("ghost", "anything") {
		t.Fatalf("unknown user should be allowed")
	}
}

// TestModelAccessWiring covers the allowed/denied round trip through Create,
// Update (nil keeps the current lists), ApplyConfig and ConfigUsers.
func TestModelAccessWiring(t *testing.T) {
	reg := NewRegistry()

	// Create with lists.
	allowed := []string{"deepseek-v4-flash"}
	denied := []string{"gpt-5.6-luna"}
	u, _, err := reg.Create("Models", true, 0, 0, 0, &allowed, &denied)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(u.AllowedModels) != 1 || u.AllowedModels[0] != "deepseek-v4-flash" {
		t.Fatalf("created allowedModels = %v", u.AllowedModels)
	}
	if len(u.DeniedModels) != 1 || u.DeniedModels[0] != "gpt-5.6-luna" {
		t.Fatalf("created deniedModels = %v", u.DeniedModels)
	}
	got, _ := reg.Get(u.ID)
	if len(got.AllowedModels) != 1 || len(got.DeniedModels) != 1 {
		t.Fatalf("stored lists = %+v", got)
	}

	// Create without lists defaults to empty (all allowed).
	free, _, err := reg.Create("Free", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatalf("create free: %v", err)
	}
	if len(free.AllowedModels) != 0 || len(free.DeniedModels) != 0 {
		t.Fatalf("default lists = %+v", free)
	}

	// Update replaces the lists.
	newAllowed := []string{"gpt-5.6-luna"}
	newDenied := []string{"kimi-k3"}
	if _, err := reg.Update(u.ID, nil, nil, nil, nil, nil, &newAllowed, &newDenied); err != nil {
		t.Fatalf("update lists: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if len(got.AllowedModels) != 1 || got.AllowedModels[0] != "gpt-5.6-luna" {
		t.Fatalf("updated allowedModels = %v", got.AllowedModels)
	}
	if len(got.DeniedModels) != 1 || got.DeniedModels[0] != "kimi-k3" {
		t.Fatalf("updated deniedModels = %v", got.DeniedModels)
	}
	if !reg.ModelAllowed(u.ID, "gpt-5.6-luna") || reg.ModelAllowed(u.ID, "kimi-k3") {
		t.Fatalf("updated model access wrong")
	}

	// nil keeps the current lists.
	if _, err := reg.Update(u.ID, nil, boolPtr(true), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("update nil lists: %v", err)
	}
	got, _ = reg.Get(u.ID)
	if len(got.AllowedModels) != 1 || got.AllowedModels[0] != "gpt-5.6-luna" {
		t.Fatalf("nil lists clobbered allowed: %v", got.AllowedModels)
	}
	if len(got.DeniedModels) != 1 || got.DeniedModels[0] != "kimi-k3" {
		t.Fatalf("nil lists clobbered denied: %v", got.DeniedModels)
	}

	// ApplyConfig reads the lists from config.User.
	cfg := config.New()
	cfg.Users = []config.User{
		{ID: "c1", Name: "Cfg", TokenHash: HashToken("tok-cfg"), Enabled: true,
			AllowedModels: []string{"deepseek-v4-flash"},
			DeniedModels:  []string{"gpt-5.6-luna"}},
	}
	reg2 := NewRegistry()
	reg2.ApplyConfig(cfg)
	c1, ok := reg2.Get("c1")
	if !ok || len(c1.AllowedModels) != 1 || c1.AllowedModels[0] != "deepseek-v4-flash" {
		t.Fatalf("ApplyConfig allowed = %+v, ok=%v", c1, ok)
	}
	if len(c1.DeniedModels) != 1 || c1.DeniedModels[0] != "gpt-5.6-luna" {
		t.Fatalf("ApplyConfig denied = %+v", c1.DeniedModels)
	}

	// ConfigUsers writes them back.
	out := reg2.ConfigUsers()
	if len(out) != 1 || len(out[0].AllowedModels) != 1 || out[0].AllowedModels[0] != "deepseek-v4-flash" {
		t.Fatalf("ConfigUsers allowed = %+v", out)
	}
	if len(out[0].DeniedModels) != 1 || out[0].DeniedModels[0] != "gpt-5.6-luna" {
		t.Fatalf("ConfigUsers denied = %+v", out[0].DeniedModels)
	}
}
