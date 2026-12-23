package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

func TestRoutingPreviewAndNext(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/routing", testToken, nil)
	var routing struct {
		Next struct {
			AccountID   string `json:"accountId"`
			AccountName string `json:"accountName"`
		} `json:"next"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&routing); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || routing.Next.AccountID != "a1" {
		t.Fatalf("routing next = %+v (status %d), want a1", routing.Next, resp.StatusCode)
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/routing/preview?model=deepseek-v4-flash", testToken, nil)
	var preview struct {
		Model      string   `json:"model"`
		Candidates []string `json:"candidates"`
		Next       *struct {
			AccountID   string `json:"accountId"`
			AccountName string `json:"accountName"`
			Provider    string `json:"provider"`
		} `json:"next"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&preview); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || preview.Model != "deepseek-v4-flash" || preview.Next == nil || preview.Next.AccountID != "a1" {
		t.Fatalf("preview = %+v (status %d)", preview, resp.StatusCode)
	}
	if len(preview.Candidates) == 0 || preview.Candidates[0] != "a1" {
		t.Fatalf("candidates = %v, want a1 first", preview.Candidates)
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/routing/preview", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing model status = %d, want 400", resp.StatusCode)
	}
}

func TestAccountWindowsNormalized(t *testing.T) {
	reset := time.Now().Add(time.Hour).UTC()
	oc := accounts.Account{Provider: config.ProviderOpenCode, Quota: quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 50, Allowance: 40, ResetsAt: reset},
		Weekly:  quota.Window{Status: "ok"},
		Monthly: quota.Window{},
	}}
	wins := accountWindows(oc)
	if len(wins) != 3 {
		t.Fatalf("windows = %d, want 3", len(wins))
	}
	if wins[0].Label != "5-hour" || wins[0].Unit != "usd" || wins[0].Limit != 40 || wins[0].Used != 20 || !wins[0].Known || wins[0].ResetsAt == "" {
		t.Fatalf("rolling window = %+v", wins[0])
	}
	if wins[1].Known || wins[1].Limit != 30 {
		t.Fatalf("unpolled weekly window = %+v", wins[1])
	}

	od := accounts.Account{Provider: config.ProviderOpenDesign, Quota: quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 25, ResetsAt: reset},
		Control: &quota.ControlPlan{Windows: []quota.ControlWindow{{
			DurationSeconds: 18000, UsedCredits: 25, LimitCredits: 100, Percent: 25, ResetsAt: reset,
		}}},
	}}
	wins = accountWindows(od)
	if len(wins) != 2 {
		t.Fatalf("open-design windows = %d, want 2", len(wins))
	}
	if wins[0].Unit != "credits" || wins[0].Used != 25 || wins[0].Limit != 100 || !wins[0].Known {
		t.Fatalf("open-design rolling = %+v", wins[0])
	}
	if wins[1].Unit != "percent" || wins[1].Known {
		t.Fatalf("open-design weekly = %+v", wins[1])
	}
}

func TestQuotaForecastPool(t *testing.T) {
	now := time.Now().UTC()
	reset := now.Add(2 * time.Hour) // 3h into a 5h window
	accts := []accounts.Account{
		{Provider: config.ProviderOpenCode, Enabled: true, Quota: quota.Usage{
			Rolling: quota.Window{Status: "ok", Percent: 75, ResetsAt: reset, Allowance: 12},
		}},
	}
	fc := quotaForecast(accts, now)
	roll, ok := fc["rolling"].(map[string]any)
	if !ok || roll["fullAt"] == nil || roll["allOutAt"] == nil {
		t.Fatalf("forecast = %#v, want fullAt/allOutAt", fc)
	}
	if roll["percent"].(float64) != 75 {
		t.Fatalf("percent = %v", roll["percent"])
	}
	// Per-account normalized windows carry the same projection.
	wins := accountWindows(accts[0])
	if len(wins) != 3 || wins[0].FullAt == "" {
		t.Fatalf("windows = %+v, want fullAt on rolling", wins)
	}
}

// A bench of a minute is no usage, and an account that is off, or whose key
// is rejected, serves nothing in the pool.
func TestQuotaForecastUsesTheRealReadings(t *testing.T) {
	now := time.Now().UTC()
	acct := func(percent float64) accounts.Account {
		return accounts.Account{Provider: config.ProviderOpenCode, Enabled: true, Quota: quota.Usage{
			Monthly: quota.Window{Status: "ok", Percent: percent, ResetsAt: now.Add(10 * 24 * time.Hour), Allowance: 60},
		}}
	}
	benched, off, rejected := acct(10), acct(90), acct(90)
	benched.CooldownUntil = now.Add(time.Minute)
	off.Enabled = false
	rejected.Invalid = true
	fc := quotaForecast([]accounts.Account{acct(10), benched, off, rejected}, now)
	m, _ := fc["monthly"].(map[string]any)
	if m["percent"] != 10.0 || m["limited"] != false || m["fullAt"] != nil || m["allOutAt"] != nil {
		t.Fatalf("monthly = %v, want 10 %% and no forecast", m)
	}
}

func TestQuotaForecastSaysHowLongAllAreOut(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	a := accounts.Account{Provider: config.ProviderOpenCode, Enabled: true, Quota: quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 75, ResetsAt: now.Add(2 * time.Hour), Allowance: 12},
		Monthly: quota.Window{Status: "ok", Percent: 10, ResetsAt: now.Add(10 * 24 * time.Hour), Allowance: 60},
	}}
	fc := quotaForecast([]accounts.Account{a}, now)
	r, _ := fc["rolling"].(map[string]any)
	m, _ := fc["monthly"].(map[string]any)
	from, to := now.Add(time.Hour).Format(time.RFC3339), now.Add(2*time.Hour).Format(time.RFC3339)
	if r["fullAt"] != from || r["allOutAt"] != from || r["allOutUntil"] != to {
		t.Fatalf("rolling = %v, want out from %s to %s", r, from, to)
	}
	if m["fullAt"] != nil || m["allOutAt"] != from {
		t.Fatalf("monthly = %v, want not full, and the same all-out time", m)
	}
}
