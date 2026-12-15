//go:build freewip

// WIP: exercises the opencode-free provider, whose implementation currently
// lives in stash@{0} ("wip-muse-spark") and conflicts with this branch. Run
// these tests with: go test -tags freewip ./...
package accounts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// freeCatalogServer serves a fake public Zen catalog with free models.
func freeCatalogServer(t *testing.T, ids []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("free catalog request sent Authorization %q, want none", got)
		}
		models := make([]map[string]string, 0, len(ids))
		for _, id := range ids {
			models = append(models, map[string]string{"id": id, "object": "model"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models})
	}))
}

func TestAddFreeAccountWithoutKey(t *testing.T) {
	srv := freeCatalogServer(t, []string{"kimi-k3", "mimo-v2.5-free", "big-pickle"})
	defer srv.Close()
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.SetFreeClient(upstream.NewWithClient(srv.URL, srv.Client()))
	acct, err := reg.Add(context.Background(), "Free", "", true, config.ProviderOpenCodeFree)
	if err != nil {
		t.Fatalf("Add free without key: %v", err)
	}
	if acct.Provider != config.ProviderOpenCodeFree {
		t.Errorf("provider = %q, want opencode-free", acct.Provider)
	}
}

func TestAddFreeAccountRejectsEmptyCatalog(t *testing.T) {
	srv := freeCatalogServer(t, []string{"kimi-k3"})
	defer srv.Close()
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.SetFreeClient(upstream.NewWithClient(srv.URL, srv.Client()))
	if _, err := reg.Add(context.Background(), "Free", "", true, config.ProviderOpenCodeFree); err == nil {
		t.Fatal("Add free with paid-only catalog succeeded, want error")
	}
}

func TestPaidAccountStillRequiresKey(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	if _, err := reg.Add(context.Background(), "Paid", "", true, config.ProviderOpenCode); err == nil {
		t.Fatal("Add paid without key succeeded, want error")
	}
}

func TestFreeCooldownRecoversWithoutPoller(t *testing.T) {
	srv := freeCatalogServer(t, []string{"mimo-v2.5-free"})
	defer srv.Close()
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	reg.SetFreeClient(upstream.NewWithClient(srv.URL, srv.Client()))
	acct, err := reg.Add(context.Background(), "Free", "", true, config.ProviderOpenCodeFree)
	if err != nil {
		t.Fatalf("Add free: %v", err)
	}
	future := time.Now().Add(time.Minute)
	reg.MarkCooldown(acct.ID, future, "monthly")
	got, ok := reg.Get(acct.ID)
	if !ok {
		t.Fatal("account vanished")
	}
	if got.Quota.HardLimited() {
		t.Error("free cooldown poisoned quota (no poller would heal it)")
	}
	if got.CooldownUntil.IsZero() {
		t.Error("free cooldown missing CooldownUntil gate")
	}
	// Success heals display state + cooldown.
	reg.MarkSucceeded(acct.ID)
	got, _ = reg.Get(acct.ID)
	if got.State != "ok" || !got.CooldownUntil.IsZero() {
		t.Errorf("after success: state=%q cooldown=%v, want ok/zero", got.State, got.CooldownUntil)
	}
	// Paid accounts are untouched by the success hook (no probe: AddKnown).
	paid := reg.AddKnown("Paid", "sk-x", true, config.ProviderOpenCode)
	reg.MarkCooldown(paid.ID, future, "monthly")
	reg.MarkSucceeded(paid.ID)
	if g, _ := reg.Get(paid.ID); g.State != "rate-limited" {
		t.Errorf("paid state after MarkSucceeded = %q, want rate-limited (poller owns it)", g.State)
	}
}
