package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
)

// parseMetrics extracts every sample line into name → value (last wins),
// skipping # HELP/# TYPE comments. It is a tiny Prometheus-text reader good
// enough for assertions.
func parseMetrics(t *testing.T, text string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, ln := range strings.Split(text, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		// Split on the last space: "name{labels} value".
		idx := strings.LastIndex(ln, " ")
		if idx < 0 {
			t.Fatalf("bad sample line %q", ln)
		}
		name, value := ln[:idx], ln[idx+1:]
		if strings.Contains(value, " ") {
			t.Fatalf("unexpected trailing content in %q", ln)
		}
		var f float64
		if _, err := fmt.Sscanf(value, "%g", &f); err != nil {
			t.Fatalf("parse value %q from %q: %v", value, ln, err)
		}
		out[name] = f
	}
	return out
}

func metricsLine(text, name, labels string) (string, bool) {
	want := name
	if labels != "" {
		want += "{" + labels + "}"
	}
	for _, ln := range strings.Split(text, "\n") {
		if strings.HasPrefix(ln, want+" ") {
			return ln, true
		}
	}
	return "", false
}

func TestStatusClass(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{200, "2xx"}, {299, "2xx"}, {300, "3xx"}, {399, "3xx"},
		{400, "4xx"}, {499, "4xx"}, {500, "5xx"}, {599, "5xx"},
		{0, "error"}, {199, "error"}, {600, "error"},
	}
	for _, c := range cases {
		if got := statusClass(c.status); got != c.want {
			t.Errorf("statusClass(%d) = %q, want %q", c.status, got, c.want)
		}
	}
}

func TestEscapeLabel(t *testing.T) {
	in := `model with \ backslash " and
newline`
	got := escapeLabel(in)
	want := `model with \\ backslash \" and\nnewline`
	if got != want {
		t.Fatalf("escapeLabel = %q, want %q", got, want)
	}
}

func metricsText(recs []store.RequestRecord, in metricsInput) string {
	t := newMetricsTotals()
	for i := range recs {
		t.add(&recs[i])
	}
	return t.text(in)
}

// sampleReturns is a helper that asserts a sample line exists and returns the
// raw value token for the label shape.
func TestMetricsTextAggregates(t *testing.T) {
	now := time.Now()
	recs := []store.RequestRecord{
		{Time: now, Model: "deepseek-v4-flash", Provider: "opencode", UserID: "u1",
			Status: 200, LatencyMS: 12, Tokens: store.Tokens{Input: 100, Output: 50},
			EstimatedCost: 0.0042},
		{Time: now, Model: "deepseek-v4-flash", Provider: "opencode", UserID: "u2",
			Status: 404, LatencyMS: 300, Tokens: store.Tokens{Input: 10, Output: 5}},
		{Time: now, Model: "glm-5.2", Provider: "commandcode", UserID: "u1",
			Status: 500, LatencyMS: 1200, Tokens: store.Tokens{Input: 7, Output: 3},
			ReplayID: "req-1"},
		{Time: now, Model: "glm-5.2", Provider: "", UserID: "",
			Status: 0, LatencyMS: 4}, // local failure: status_class=error
		{Time: now, Model: "kimi-k3", Provider: "opencode",
			Status: 302, LatencyMS: 8, Tokens: store.Tokens{Input: 1, Output: 1},
			ReplayID: "req-2"},
	}
	text := metricsText(recs, metricsInput{Up: 1, ActiveAccounts: 2, PollerSubscribers: 3,
		AccountStates: map[string]string{"Work": "ok", "Backup": "rate-limited"}})

	m := parseMetrics(t, text)

	// Requests by model/provider/status_class.
	if v, ok := metricsLine(text, "goproxy_requests_total",
		`model="deepseek-v4-flash",provider="opencode",status_class="2xx"`); !ok {
		t.Fatal("missing deepseek 2xx line")
	} else if !strings.HasSuffix(v, " 1") {
		t.Errorf("deepseek 2xx count = %s, want 1", v)
	}
	if v, ok := metricsLine(text, "goproxy_requests_total",
		`model="deepseek-v4-flash",provider="opencode",status_class="4xx"`); !ok {
		t.Fatal("missing deepseek 4xx line")
	} else if !strings.HasSuffix(v, " 1") {
		t.Errorf("deepseek 4xx count = %s, want 1", v)
	}
	if v, ok := metricsLine(text, "goproxy_requests_total",
		`model="glm-5.2",provider="commandcode",status_class="5xx"`); !ok {
		t.Fatal("missing glm 5xx line")
	} else if !strings.HasSuffix(v, " 1") {
		t.Errorf("glm 5xx count = %s, want 1", v)
	}
	if v, ok := metricsLine(text, "goproxy_requests_total",
		`model="glm-5.2",provider="",status_class="error"`); !ok {
		t.Fatal("missing local-failure error-class line")
	} else if !strings.HasSuffix(v, " 1") {
		t.Errorf("error-class count = %s, want 1", v)
	}
	if v, ok := metricsLine(text, "goproxy_requests_total",
		`model="kimi-k3",provider="opencode",status_class="3xx"`); !ok {
		t.Fatal("missing kimi 3xx line")
	} else if !strings.HasSuffix(v, " 1") {
		t.Errorf("kimi 3xx count = %s, want 1", v)
	}

	// Per-user counts.
	if m[`goproxy_requests_total{user="u1"}`] != 2 {
		t.Errorf("u1 requests = %v, want 2", m[`goproxy_requests_total{user="u1"}`])
	}
	if m[`goproxy_requests_total{user="u2"}`] != 1 {
		t.Errorf("u2 requests = %v, want 1", m[`goproxy_requests_total{user="u2"}`])
	}

	// Tokens.
	if m["goproxy_tokens_input_total"] != 118 {
		t.Errorf("input tokens = %v, want 118", m["goproxy_tokens_input_total"])
	}
	if m["goproxy_tokens_output_total"] != 59 {
		t.Errorf("output tokens = %v, want 59", m["goproxy_tokens_output_total"])
	}
	if m["goproxy_tokens_total"] != 177 {
		t.Errorf("total tokens = %v, want 177", m["goproxy_tokens_total"])
	}

	// Errors + replays.
	if m["goproxy_errors_total"] != 3 { // 404, 500, local failure
		t.Errorf("errors = %v, want 3", m["goproxy_errors_total"])
	}
	if m["goproxy_replays_total"] != 2 { // req-1 + req-2
		t.Errorf("replays = %v, want 2", m["goproxy_replays_total"])
	}

	// Cost.
	if m["goproxy_estimated_cost_usd_total"] != 0.0042 {
		t.Errorf("cost = %v, want 0.0042", m["goproxy_estimated_cost_usd_total"])
	}

	// Latency histogram: sum = 12+300+1200+4+8 = 1524, count = 5, and the
	// cumulative buckets check out.
	if m["goproxy_latency_ms_sum"] != 1524 {
		t.Errorf("latency sum = %v, want 1524", m["goproxy_latency_ms_sum"])
	}
	if m["goproxy_latency_ms_count"] != 5 {
		t.Errorf("latency count = %v, want 5", m["goproxy_latency_ms_count"])
	}
	if m[`goproxy_latency_ms_bucket{le="5"}`] != 1 { // latency 4
		t.Errorf("bucket le=5 = %v, want 1", m[`goproxy_latency_ms_bucket{le="5"}`])
	}
	if m[`goproxy_latency_ms_bucket{le="25"}`] != 3 { // 4, 8, 12
		t.Errorf("bucket le=25 = %v, want 3", m[`goproxy_latency_ms_bucket{le="25"}`])
	}
	if m[`goproxy_latency_ms_bucket{le="500"}`] != 4 { // +300
		t.Errorf("bucket le=500 = %v, want 4", m[`goproxy_latency_ms_bucket{le="500"}`])
	}
	if m[`goproxy_latency_ms_bucket{le="+Inf"}`] != 5 {
		t.Errorf("bucket +Inf = %v, want 5", m[`goproxy_latency_ms_bucket{le="+Inf"}`])
	}

	// Runtime gauges.
	if m["goproxy_up"] != 1 {
		t.Errorf("up = %v, want 1", m["goproxy_up"])
	}
	if m["goproxy_active_accounts"] != 2 {
		t.Errorf("active accounts = %v, want 2", m["goproxy_active_accounts"])
	}
	if m["goproxy_poller_subscribers"] != 3 {
		t.Errorf("subscribers = %v, want 3", m["goproxy_poller_subscribers"])
	}
	if m[`goproxy_account_state{account="Backup",state="rate-limited"}`] != 1 {
		t.Errorf("Backup state gauge missing")
	}
	if m[`goproxy_account_state{account="Work",state="ok"}`] != 1 {
		t.Errorf("Work state gauge missing")
	}

	// Content type + help/type blocks present.
	if !strings.Contains(text, "text/plain") && !strings.Contains(text, "# HELP") {
		t.Fatal("missing exposition boilerplate")
	}
	if !strings.Contains(text, "# TYPE goproxy_requests_total counter") {
		t.Fatal("missing counter TYPE line")
	}
	if !strings.Contains(text, "# TYPE goproxy_latency_ms histogram") {
		t.Fatal("missing histogram TYPE line")
	}
}

func TestMetricsTextEmptyLog(t *testing.T) {
	text := metricsText(nil, metricsInput{Up: 1})
	m := parseMetrics(t, text)

	// Unlabeled families always render their sample line, even at zero.
	for _, name := range []string{
		"goproxy_tokens_input_total", "goproxy_tokens_output_total",
		"goproxy_tokens_cached_total", "goproxy_tokens_total",
		"goproxy_errors_total", "goproxy_replays_total",
		"goproxy_estimated_cost_usd_total", "goproxy_latency_ms_sum",
		"goproxy_latency_ms_count", "goproxy_active_accounts",
		"goproxy_poller_subscribers",
	} {
		v, ok := m[name]
		if !ok {
			t.Errorf("empty log missing %s", name)
			continue
		}
		if v != 0 {
			t.Errorf("empty log %s = %v, want 0", name, v)
		}
	}
	if m["goproxy_up"] != 1 {
		t.Errorf("empty log up = %v, want 1", m["goproxy_up"])
	}
	// No model/provider label rows on an empty log.
	if strings.Contains(text, "status_class=") {
		t.Errorf("empty log has status_class rows:\n%s", text)
	}
}

func TestMetricsTextLabelEscaping(t *testing.T) {
	recs := []store.RequestRecord{
		{Time: time.Now(), Model: "weird \"model\"\\name\nx", Provider: "opencode",
			UserID: "u\"1", Status: 200},
	}
	text := metricsText(recs, metricsInput{Up: 1})
	if !strings.Contains(text, `model="weird \"model\"\\name\nx"`) {
		t.Errorf("model label not escaped:\n%s", text)
	}
	if !strings.Contains(text, `user="u\"1"`) {
		t.Errorf("user label not escaped:\n%s", text)
	}
	// The output must stay one line per sample: no raw newline characters
	// inside a sample (they are escaped as \n).
	for _, ln := range strings.Split(text, "\n") {
		if strings.Contains(ln, "  ") {
			t.Errorf("raw double space in %q", ln)
		}
	}
}

func TestMetricsTextDeterministic(t *testing.T) {
	now := time.Now()
	recs := []store.RequestRecord{
		{Time: now, Model: "z", Provider: "opencode", UserID: "b", Status: 200, LatencyMS: 1},
		{Time: now, Model: "a", Provider: "commandcode", UserID: "a", Status: 500, LatencyMS: 2},
		{Time: now, Model: "m", Provider: "opencode", UserID: "c", Status: 302, LatencyMS: 3},
	}
	in := metricsInput{Up: 1, ActiveAccounts: 1, PollerSubscribers: 0,
		AccountStates: map[string]string{"beta": "near-limit", "alpha": "ok"}}
	first := metricsText(recs, in)
	for i := 0; i < 20; i++ {
		if got := metricsText(recs, in); got != first {
			t.Fatalf("non-deterministic output on iteration %d", i)
		}
	}
}

// TestMetricsTextOpenDesignProvider: per-provider accounting labels an
// open-design request like any other provider (no provider allow-list to
// update — the label is the account's provider string).
func TestMetricsTextOpenDesignProvider(t *testing.T) {
	recs := []store.RequestRecord{
		{Time: time.Now(), Model: "deepseek-v4.1-flash", Provider: "open-design",
			Status: 200, LatencyMS: 42, Tokens: store.Tokens{Input: 20, Output: 10, Total: 30}},
	}
	text := metricsText(recs, metricsInput{Up: 1})
	if _, ok := metricsLine(text, "goproxy_requests_total",
		`model="deepseek-v4.1-flash",provider="open-design",status_class="2xx"`); !ok {
		t.Fatalf("open-design provider label missing:\n%s", text)
	}
}

func TestMetricsHonestGaugesAndFirstToken(t *testing.T) {
	recs := []store.RequestRecord{
		{Time: time.Now(), Model: "m", Provider: "opencode", Status: 200, LatencyMS: 900000, FirstTokenMS: 700000,
			Tries: []store.RequestTry{{AccountID: "a", Status: 502}, {AccountID: "a", Status: 502}, {AccountID: "b", Status: 200}}},
		{Time: time.Now(), Model: "m", Provider: "opencode", Status: store.StatusClientLeft, LatencyMS: 900000},
	}
	text := metricsText(recs, metricsInput{Up: 1, InFlight: 2, Held: 1, Benched: 1,
		QuotaPercents: []metricsQuota{{Account: "Work", Window: "rolling", Percent: 62}}})
	for _, want := range []string{
		`goproxy_latency_ms_bucket{le="600000"} 0`,
		"goproxy_latency_ms_count 2",
		"# TYPE goproxy_first_token_ms histogram",
		"goproxy_first_token_ms_sum 700000",
		"goproxy_first_token_ms_count 1",
		"goproxy_failovers_total 1", // a second try on the same account is none
		"goproxy_errors_total 0",    // the user stopped the second request
		"goproxy_in_flight_requests 2",
		"goproxy_held_requests 1",
		"goproxy_benched_accounts 1",
		`goproxy_account_quota_percent{account="Work",window="rolling"} 62`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, text)
		}
	}
}

// metricsBody scrapes the server like Prometheus does.
func metricsBody(t *testing.T, srv *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.handleMetrics(rec, httptest.NewRequest(http.MethodGet, "/api/metrics", nil))
	return rec.Body.String()
}

// A rate limit of 30 seconds used to show every window of the account as 100 %.
func TestMetricsQuotaPercentIsTheRealReading(t *testing.T) {
	reg := accounts.NewRegistry(nil, nil)
	reg.ApplyConfig(&config.Config{Accounts: []config.Account{{ID: "a1", Name: "Work", Key: "sk-test-1", Enabled: true}}})
	reg.ApplyUsage("a1", quota.Usage{Rolling: quota.Window{Status: "ok", Percent: 20, ResetsAt: time.Now().Add(time.Hour)}})
	reg.MarkCooldown("a1", time.Now().Add(30*time.Second), "")
	body := metricsBody(t, New(Options{Registry: reg}))
	if line, _ := metricsLine(body, "goproxy_account_quota_percent", `account="Work",window="rolling"`); !strings.HasSuffix(line, " 20") {
		t.Fatalf("quota line = %q, want 20:\n%s", line, body)
	}
}

func addRequests(t *testing.T, st *store.Store, n int, rec store.RequestRecord) {
	t.Helper()
	for range n {
		rec.Time = time.Now()
		if err := st.RecordRequest(rec); err != nil {
			t.Fatal(err)
		}
	}
}

// Prometheus reads a counter that goes down as a restart. The request log is
// trimmed to half its size again and again; the counters must not follow it.
func TestMetricsCountersNeverGoDown(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := store.NewRequestLog(filepath.Join(t.TempDir(), "requests.log"), 16<<10)
	if err != nil {
		t.Fatal(err)
	}
	st.Log = log
	rec := store.RequestRecord{Model: "m", Provider: "opencode", UserID: "u", Status: 200, LatencyMS: 7, Tokens: store.Tokens{Input: 10, Output: 5}}
	addRequests(t, st, 20, rec) // before this start
	srv := New(Options{Store: st})
	const name = `goproxy_requests_total{model="m",provider="opencode",status_class="2xx"}`
	if v := parseMetrics(t, metricsBody(t, srv))["goproxy_tokens_input_total"]; v != 0 {
		t.Fatalf("input tokens right after the start = %v, want 0", v)
	}
	total := 0
	for i := range 40 {
		n := i % 9
		addRequests(t, st, n, rec)
		total += n
		m := parseMetrics(t, metricsBody(t, srv))
		if m[name] != float64(total) || m["goproxy_tokens_input_total"] != float64(10*total) {
			t.Fatalf("scrape %d: %v requests, %v input tokens, want %d and %d", i, m[name], m["goproxy_tokens_input_total"], total, 10*total)
		}
	}
	if recs, _ := st.Log.Recent(0); len(recs) >= total {
		t.Fatalf("the log still has all %d requests: the test does not trim it", len(recs))
	}
}

func TestMetricsFirstTokenLeavesOutTheHold(t *testing.T) {
	text := metricsText([]store.RequestRecord{{Time: time.Now(), Model: "m", Status: 200, LatencyMS: 10803000, FirstTokenMS: 10802000, PausedMS: 10800000}}, metricsInput{Up: 1})
	if m := parseMetrics(t, text); m["goproxy_first_token_ms_sum"] != 2000 || m[`goproxy_first_token_ms_bucket{le="2500"}`] != 1 {
		t.Fatalf("first token sum = %v, want 2000", m["goproxy_first_token_ms_sum"])
	}
}

// Two series with the same labels make Prometheus reject the whole scrape.
func TestMetricsAccountsWithTheSameName(t *testing.T) {
	reg := accounts.NewRegistry(nil, nil)
	reg.ApplyConfig(&config.Config{Settings: config.DefaultSettings(), Accounts: []config.Account{
		{ID: "a1", Name: "Work", Key: "sk-test-1", Enabled: true}, {ID: "a2", Name: "Work", Key: "sk-test-2", Enabled: true},
		{ID: "a3", Name: "Home", Key: "sk-test-3", Enabled: true}}})
	for i, id := range []string{"a1", "a2", "a3"} {
		reg.ApplyUsage(id, quota.Usage{Rolling: quota.Window{Status: "ok", Percent: float64(10 * (i + 1)), ResetsAt: time.Now().Add(time.Hour)}})
	}
	body := metricsBody(t, New(Options{Registry: reg}))
	for _, want := range []string{
		`goproxy_account_quota_percent{account="Work (a1)",window="rolling"} 10`,
		`goproxy_account_quota_percent{account="Work (a2)",window="rolling"} 20`,
		`goproxy_account_quota_percent{account="Home",window="rolling"} 30`,
		`goproxy_account_state{account="Work (a1)",state="ok"} 1`,
		`goproxy_account_state{account="Work (a2)",state="ok"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	seen := map[string]bool{}
	for _, ln := range strings.Split(body, "\n") {
		if i := strings.LastIndex(ln, " "); i > 0 && !strings.HasPrefix(ln, "#") {
			if seen[ln[:i]] {
				t.Errorf("series twice: %s", ln[:i])
			}
			seen[ln[:i]] = true
		}
	}
}

// Two scrapes at once count every request one time.
func TestMetricsScrapesAtOnce(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(Options{Store: st})
	addRequests(t, st, 50, store.RequestRecord{Model: "m", Status: 200, Tokens: store.Tokens{Input: 1}})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { metricsBody(t, srv) })
	}
	wg.Wait()
	if v := parseMetrics(t, metricsBody(t, srv))["goproxy_tokens_input_total"]; v != 50 {
		t.Fatalf("input tokens = %v, want 50", v)
	}
}
