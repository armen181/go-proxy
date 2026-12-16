package admin

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
)

type providersResp struct {
	Accounts []struct {
		ID       string `json:"id"`
		Provider string `json:"provider"`
		Windows  []struct {
			Label    string     `json:"label"`
			Seconds  int64      `json:"seconds"`
			Start    time.Time  `json:"start"`
			ResetsAt *time.Time `json:"resetsAt"`
			Sliding  bool       `json:"sliding"`
			Provider *struct {
				Used  float64 `json:"used"`
				Limit float64 `json:"limit"`
				Unit  string  `json:"unit"`
			} `json:"provider"`
			GoProxy        store.WindowTotals `json:"goproxy"`
			GoProxyCredits float64            `json:"goproxyCredits"`
		} `json:"windows"`
	} `json:"accounts"`
}

// odRec is a deepseek-v4.1-flash request on Open-Design: 1M input (800K
// cached) + 100K output = $0.0924 list = charged = 924 credits.
func odRec(at time.Time) store.RequestRecord {
	return store.RequestRecord{Time: at, AccountID: "od1", Provider: "open-design", Model: "deepseek-v4.1-flash",
		Status: 200, EstimatedCost: 99, Tokens: store.Tokens{Input: 1_000_000, Cached: 800_000, Output: 100_000}}
}

func providersAdmin(t *testing.T, now time.Time) *httptest.Server {
	t.Helper()
	srv, reg, _, st, _, _ := buildAdmin(t)
	cfg := config.New()
	cfg.Accounts = []config.Account{
		{ID: "a1", Name: "Work", Key: "sk-abc12345", Enabled: true},
		{ID: "od1", Name: "OD", Key: "sk-amr-abc12345", Enabled: true, Provider: config.ProviderOpenDesign},
	}
	reg.ApplyConfig(cfg)
	reg.ApplyUsage("od1", quota.Usage{Control: &quota.ControlPlan{Windows: []quota.ControlWindow{
		{Name: "5 hours", UsedCredits: 9.4, LimitCredits: 18, DurationSeconds: 18000, ResetsAt: now.Add(2 * time.Hour)},
		{Name: "7 days", UsedCredits: 31, LimitCredits: 55, DurationSeconds: 604800, ResetsAt: now.Add(72 * time.Hour)},
	}}})
	reg.ApplyUsage("a1", quota.Usage{
		Rolling: quota.Window{Status: "ok", Percent: 50, ResetsAt: now.Add(time.Hour)},
		Weekly:  quota.Window{Status: "ok", Percent: 20, ResetsAt: now.Add(48 * time.Hour)},
	})
	for _, r := range []store.RequestRecord{
		odRec(now.Add(-time.Hour)),          // in the 5h window (started now-3h) and the 7d one
		odRec(now.Add(-4 * time.Hour)),      // 7d only
		odRec(now.Add(-5 * 24 * time.Hour)), // before the 7d window (started now-4d)
	} {
		if err := st.Log.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestStatsProvidersWindowsUseProviderResetTimes(t *testing.T) {
	now := time.Now()
	ts := providersAdmin(t, now)
	var out providersResp
	if code := getJSON(t, ts.URL+"/api/stats/providers", &out); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	var od, oc = -1, -1
	for i, a := range out.Accounts {
		switch a.ID {
		case "od1":
			od = i
		case "a1":
			oc = i
		}
	}
	if od < 0 || oc < 0 || len(out.Accounts[od].Windows) != 2 {
		t.Fatalf("accounts = %+v", out.Accounts)
	}
	w5, w7 := out.Accounts[od].Windows[0], out.Accounts[od].Windows[1]
	if math.Abs(w5.Start.Sub(now.Add(-3*time.Hour)).Seconds()) > 2 || w5.Sliding || w5.Seconds != 18000 {
		t.Fatalf("5h window start %v (want %v), sliding %v", w5.Start, now.Add(-3*time.Hour), w5.Sliding)
	}
	if w5.GoProxy.Requests != 1 || math.Abs(w5.GoProxy.Charged-0.0924) > 1e-9 || math.Abs(w5.GoProxy.ListUSD-0.0924) > 1e-9 ||
		math.Abs(w5.GoProxyCredits-924) > 1e-6 {
		t.Fatalf("5h GoProxy totals = %+v", w5.GoProxy)
	}
	if w5.Provider == nil || w5.Provider.Used != 9.4 || w5.Provider.Limit != 18 || w5.Provider.Unit != "credits" {
		t.Fatalf("5h provider figure = %+v", w5.Provider)
	}
	if w7.GoProxy.Requests != 2 {
		t.Fatalf("7d GoProxy requests = %d, want 2", w7.GoProxy.Requests)
	}
	roll := out.Accounts[oc].Windows[0]
	if !roll.Sliding || roll.Provider == nil || roll.Provider.Used != 6 || roll.Provider.Unit != "usd" {
		t.Fatalf("OpenCode rolling window = %+v", roll)
	}
}

func TestStatsProviderRequestsCSV(t *testing.T) {
	now := time.Now()
	ts := providersAdmin(t, now)
	from := now.Add(-3 * time.Hour).UTC().Format(time.RFC3339)
	to := now.Add(time.Minute).UTC().Format(time.RFC3339)
	resp := authReq(t, http.MethodGet, ts.URL+"/api/stats/providers/requests?account=od1&format=csv&from="+from+"&to="+to, testToken, nil)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "text/csv") || len(lines) != 2 ||
		!strings.HasPrefix(lines[0], "time,") || !strings.Contains(lines[1], "deepseek-v4.1-flash") {
		t.Fatalf("csv %d %q:\n%s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
}

func TestStatsCostIsRepricedFromTokens(t *testing.T) {
	now := time.Now()
	ts := providersAdmin(t, now)
	var out struct {
		Stats struct {
			EstimatedCost float64 `json:"estimatedCost"`
		} `json:"stats"`
	}
	if code := getJSON(t, ts.URL+"/api/stats?hours=24", &out); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	if math.Abs(out.Stats.EstimatedCost-2*0.0924) > 1e-9 {
		t.Fatalf("stats cost = %v, want %v (stored 99 per record ignored)", out.Stats.EstimatedCost, 2*0.0924)
	}
}

// A window whose reset time the provider never reported carries none (not
// the zero date, which the page showed as "Jan 1").
func TestStatsProvidersOmitUnknownResetTime(t *testing.T) {
	ts := providersAdmin(t, time.Now())
	resp := authReq(t, http.MethodGet, ts.URL+"/api/stats/providers", testToken, nil)
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(b), "0001-01-01") {
		t.Fatalf("zero time in response: %s", b)
	}
}

// The user filter narrows GoProxy's own count to that user's requests; the
// provider's figure stays account-wide and the response says it is filtered.
func TestStatsProvidersUserFilter(t *testing.T) {
	now := time.Now()
	ts := providersAdmin(t, now)
	var all providersResp
	if code := getJSON(t, ts.URL+"/api/stats/providers", &all); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	var none struct {
		UserFiltered bool           `json:"userFiltered"`
		Accounts     []limitAccount `json:"accounts"`
	}
	if code := getJSON(t, ts.URL+"/api/stats/providers?userId=nobody", &none); code != 200 {
		t.Fatalf("GET filtered = %d", code)
	}
	if !none.UserFiltered {
		t.Fatalf("userFiltered = false for a filtered request")
	}
	for _, a := range none.Accounts {
		if a.ID != "od1" {
			continue
		}
		for _, w := range a.Windows {
			if w.GoProxy.Requests != 0 || w.GoProxy.Charged != 0 {
				t.Fatalf("%s: user with no requests still counted %+v", w.Label, w.GoProxy)
			}
			if w.Provider == nil || w.Provider.Used == 0 {
				t.Fatalf("%s: provider figure must stay account-wide, got %+v", w.Label, w.Provider)
			}
		}
	}
	if all.Accounts == nil {
		t.Fatalf("unfiltered accounts missing")
	}
	var plain struct {
		UserFiltered bool `json:"userFiltered"`
	}
	if code := getJSON(t, ts.URL+"/api/stats/providers", &plain); code != 200 || plain.UserFiltered {
		t.Fatalf("unfiltered userFiltered = %v (code %d)", plain.UserFiltered, code)
	}
}
