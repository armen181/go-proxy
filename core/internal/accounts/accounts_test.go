package accounts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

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
	reg := NewRegistry(upstream.New(upstream.DefaultBaseURL))
	// No network calls for AddKnown.
	a := reg.AddKnown("Work", "sk-test", true)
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
	reg := NewRegistry(upstream.New(upstream.DefaultBaseURL))
	a1 := reg.AddKnown("A", "sk-a", true)
	a2 := reg.AddKnown("B", "sk-b", true)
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
	reg := NewRegistry(client)

	acct, err := reg.Add(context.Background(), "Good", "sk-good", true)
	if err != nil {
		t.Fatalf("Add with valid key failed: %v", err)
	}
	if acct.State != quota.StateOK {
		t.Fatalf("state = %v, want ok", acct.State)
	}
	if acct.Quota.Monthly.Percent != 42 {
		t.Fatalf("usage not stored: %+v", acct.Quota)
	}

	if _, err := reg.Add(context.Background(), "Bad", "sk-bad", true); err == nil {
		t.Fatalf("Add with invalid key should fail")
	}
}

func TestRegistryApplyUsageAndCooldown(t *testing.T) {
	srv := mockZen(t, map[string]string{})
	reg := NewRegistry(upstream.NewWithClient(srv.URL, &http.Client{}))
	acct := reg.AddKnown("A", "sk-a", true)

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
	reg := NewRegistry(upstream.New(upstream.DefaultBaseURL))
	reg.ApplyConfig(cfg)
	if len(reg.List()) != 2 {
		t.Fatalf("ApplyConfig loaded %d accounts", len(reg.List()))
	}
	snaps := reg.SnapshotForState()
	// Restore into a fresh registry.
	reg2 := NewRegistry(upstream.New(upstream.DefaultBaseURL))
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
	reg := NewRegistry(upstream.New(upstream.DefaultBaseURL))
	reg.AddKnown("A", "sk-a", true)
	refs := reg.PollerAccounts()
	if len(refs) != 1 || refs[0].Key != "sk-a" {
		t.Fatalf("PollerAccounts: %+v", refs)
	}
}
