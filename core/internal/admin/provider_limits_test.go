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
// cached) + 100K output = $0.1848 list × 0.42 = 777 credits ($0.0777).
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
	if w5.GoProxy.Requests != 1 || math.Abs(w5.GoProxy.Charged-0.0777) > 1e-9 || math.Abs(w5.GoProxy.ListUSD-0.1848) > 1e-9 ||
		math.Abs(w5.GoProxyCredits-777) > 1e-6 {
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
	if !strings.HasSuffix(lines[0], ",credits") || !strings.HasSuffix(lines[1], ",777") {
		t.Errorf("csv has no plan credits (want 777 last):\n%s", b)
	}
	var out struct {
		Requests []struct {
			ListUSD float64 `json:"listUsd"`
			Charged float64 `json:"charged"`
			Credits float64 `json:"credits"`
		} `json:"requests"`
	}
	if code := getJSON(t, ts.URL+"/api/stats/providers/requests?account=od1&from="+from+"&to="+to, &out); code != 200 || len(out.Requests) != 1 {
		t.Fatalf("GET = %d, %+v", code, out)
	}
	if r := out.Requests[0]; math.Abs(r.ListUSD-0.1848) > 1e-9 || math.Abs(r.Charged-0.0777) > 1e-9 || math.Abs(r.Credits-777) > 1e-6 {
		t.Errorf("request = %+v, want list 0.1848, charged 0.0777, 777 credits", r)
	}
}

// An hourly summary row stands for many requests: it is priced as that many
// average ones, not as one long-context request.
func TestSummaryRowsArePricedPerRequest(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	rec := store.RequestRecord{Provider: "open-design", Model: "claude-haiku-5.5", Count: 10, Status: 200,
		Tokens: store.Tokens{Input: 500_000}}
	list, charged, known := srv.costFunc()(&rec)
	if !known || math.Abs(list-0.05) > 1e-9 || math.Abs(charged-0.2) > 1e-9 {
		t.Fatalf("ten summed requests = list %v charged %v known %v, want 0.05 and 0.2", list, charged, known)
	}
}

// A request that waited until the peak hours ended costs the off-peak price in
// Statistics too, as in its record.
func TestStatisticsPriceARequestWhenItWasSent(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	rec := store.RequestRecord{Provider: "opencode", Model: "deepseek-v4.1-flash", Status: 200,
		Time:   time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC),
		Tokens: store.Tokens{Input: 1_000_000, Cached: 800_000, Output: 100_000}}
	if _, charged, _ := srv.costFunc()(&rec); math.Abs(charged-0.1824) > 1e-9 {
		t.Fatalf("in peak hours: %v, want 0.1824", charged)
	}
	rec.SentAt = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	if _, charged, _ := srv.costFunc()(&rec); math.Abs(charged-0.0924) > 1e-9 {
		t.Fatalf("sent after them: %v, want 0.0924", charged)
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
	if math.Abs(out.Stats.EstimatedCost-2*0.0777) > 1e-9 {
		t.Fatalf("stats cost = %v, want %v (stored 99 per record ignored)", out.Stats.EstimatedCost, 2*0.0777)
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

// The account card shows GoProxy's own count next to the provider's: plan
// credits and list price per window, for Open-Design accounts only.
func TestStateShowsOpenDesignCreditsPerWindow(t *testing.T) {
	ts := providersAdmin(t, time.Now())
	type window struct {
		Name    string  `json:"name"`
		Credits float64 `json:"goproxyCredits"`
		ListUSD float64 `json:"goproxyListUsd"`
	}
	read := func() map[string][]window {
		var st struct {
			Accounts []struct {
				ID      string   `json:"id"`
				Windows []window `json:"windows"`
			} `json:"accounts"`
		}
		if code := getJSON(t, ts.URL+"/api/state", &st); code != 200 {
			t.Fatalf("GET /api/state = %d", code)
		}
		out := map[string][]window{}
		for _, a := range st.Accounts {
			out[a.ID] = a.Windows
		}
		return out
	}
	// Counted in the background, so the first answer may not have it yet.
	var got map[string][]window
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got = read()
		if (len(got["od1"]) == 2 && got["od1"][0].Credits > 0) || time.Now().After(deadline) {
			break
		}
	}
	od := got["od1"]
	if len(od) != 2 || od[0].Name != "rolling" || math.Abs(od[0].Credits-777) > 1e-6 || math.Abs(od[0].ListUSD-0.1848) > 1e-9 {
		t.Errorf("5-hour window = %+v, want 777 credits, list 0.1848", od)
	}
	if len(od) == 2 && (math.Abs(od[1].Credits-2*777) > 1e-6 || math.Abs(od[1].ListUSD-2*0.1848) > 1e-9) {
		t.Errorf("7-day window = %+v, want two requests", od[1])
	}
	for _, w := range got["a1"] {
		if w.Credits != 0 || w.ListUSD != 0 {
			t.Errorf("OpenCode window carries Open-Design credits: %+v", w)
		}
	}
}
