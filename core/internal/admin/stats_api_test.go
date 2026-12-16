package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

// statsAdmin is an admin server with a sessions registry and the given
// request records in its log.
func statsAdmin(t *testing.T, recs ...store.RequestRecord) (*httptest.Server, *sessions.Registry) {
	t.Helper()
	srv, _, _, st, _, _ := buildAdmin(t)
	reg := sessions.New("")
	srv.opts.Sessions = reg
	for _, r := range recs {
		if err := st.Log.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, reg
}

func getJSON(t *testing.T, url string, out any) int {
	t.Helper()
	resp := authReq(t, http.MethodGet, url, testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode
}

func rec(at time.Time, session, parent, user string) store.RequestRecord {
	return store.RequestRecord{Time: at, Model: "deepseek-v4.1-flash", Status: 200, LatencyMS: 900,
		SessionID: session, ParentSessionID: parent, UserID: user, UserName: user,
		Tokens: store.Tokens{Input: 100, Output: 40}}
}

func TestStatsSessionNamesFromRegistry(t *testing.T) {
	now := time.Now()
	ts, reg := statsAdmin(t,
		rec(now.Add(-3*time.Minute), "ses_p", "", "u1"),
		rec(now.Add(-2*time.Minute), "ses_c", "ses_p", "u1"),
		rec(now.Add(-time.Minute), "ses_x123456", "", "u1"),
		rec(now.Add(-time.Minute), "", "", "u1"))
	reg.Observe(sessions.Request{ID: "ses_p", FirstPrompt: "Fix router", Time: now})
	var out struct {
		Stats struct {
			PerSession map[string]struct {
				Name      string `json:"name"`
				Requests  int    `json:"requests"`
				Subagents int    `json:"subagents"`
			} `json:"perSession"`
		} `json:"stats"`
	}
	if code := getJSON(t, ts.URL+"/api/stats?hours=1", &out); code != 200 {
		t.Fatalf("GET /api/stats = %d", code)
	}
	ps := out.Stats.PerSession
	if ps["ses_p"].Name != "Fix router" || ps["ses_p"].Requests != 2 || ps["ses_p"].Subagents != 1 {
		t.Fatalf("named session = %+v", ps["ses_p"])
	}
	if ps["ses_x123456"].Name != "Session …123456" || ps[""].Name != "Other traffic" {
		t.Fatalf("fallback names = %q, %q", ps["ses_x123456"].Name, ps[""].Name)
	}
}

func TestStatsUserFilterParam(t *testing.T) {
	now := time.Now()
	ts, _ := statsAdmin(t, rec(now.Add(-2*time.Minute), "s1", "", "u1"), rec(now.Add(-time.Minute), "s2", "", "u2"))
	var out struct {
		Stats struct {
			TotalRequests int `json:"totalRequests"`
			Users         []struct {
				UserID string `json:"userId"`
			} `json:"users"`
		} `json:"stats"`
	}
	if code := getJSON(t, ts.URL+"/api/stats?hours=1&userId=u1", &out); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	if out.Stats.TotalRequests != 1 || len(out.Stats.Users) != 2 {
		t.Fatalf("filtered = %d requests, %d users in selector", out.Stats.TotalRequests, len(out.Stats.Users))
	}
}

func TestStatsSeriesEndpoint(t *testing.T) {
	now := time.Now()
	ts, _ := statsAdmin(t, rec(now.Add(-10*time.Minute), "ses_p", "", "u1"), rec(now.Add(-5*time.Minute), "ses_o", "", "u1"))
	var out struct {
		Series struct {
			BucketSeconds int64 `json:"bucketSeconds"`
			Buckets       []struct {
				Requests int `json:"requests"`
			} `json:"buckets"`
		} `json:"series"`
	}
	if code := getJSON(t, ts.URL+"/api/stats/series?hours=1&sessionId=ses_p", &out); code != 200 {
		t.Fatalf("GET series = %d", code)
	}
	n := 0
	for _, b := range out.Series.Buckets {
		n += b.Requests
	}
	if b := len(out.Series.Buckets); b < 30 || b > 31 || out.Series.BucketSeconds != 120 || n != 1 {
		t.Fatalf("series: %d buckets of %ds, %d requests (want 30-31 of 120s, 1 request)", b, out.Series.BucketSeconds, n)
	}
	resp, err := http.Get(ts.URL + "/api/stats/series?hours=1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated series = %d, want 401", resp.StatusCode)
	}
}

// A session's chart covers its own active span (from/to), not the page window.
func TestStatsSeriesFromTo(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	ts, _ := statsAdmin(t, rec(now.Add(-50*time.Minute), "ses_p", "", "u1"), rec(now.Add(-20*time.Minute), "ses_p", "", "u1"))
	var out struct {
		Series struct {
			BucketSeconds int64 `json:"bucketSeconds"`
			Buckets       []struct {
				Requests int `json:"requests"`
			} `json:"buckets"`
		} `json:"series"`
	}
	from, to := now.Add(-50*time.Minute).UTC().Format(time.RFC3339), now.Add(-19*time.Minute).UTC().Format(time.RFC3339)
	if code := getJSON(t, ts.URL+"/api/stats/series?hours=168&sessionId=ses_p&from="+from+"&to="+to, &out); code != 200 {
		t.Fatalf("GET = %d", code)
	}
	n := 0
	for _, b := range out.Series.Buckets {
		n += b.Requests
	}
	if out.Series.BucketSeconds != 120 || len(out.Series.Buckets) < 15 || len(out.Series.Buckets) > 17 || n != 2 {
		t.Fatalf("span series: %d buckets of %ds with %d requests; want ~16 of 120s with 2", len(out.Series.Buckets), out.Series.BucketSeconds, n)
	}
}

// minutes=N selects a window in minutes and overrides hours when > 0.
func TestStatsMinutesParam(t *testing.T) {
	now := time.Now()
	ts, _ := statsAdmin(t,
		rec(now.Add(-10*time.Minute), "s1", "", "u1"),
		rec(now.Add(-45*time.Minute), "s2", "", "u1"),
		rec(now.Add(-3*time.Hour), "s3", "", "u1"))
	total := func(query string) int {
		t.Helper()
		var out struct {
			Stats struct {
				TotalRequests int `json:"totalRequests"`
			} `json:"stats"`
		}
		if code := getJSON(t, ts.URL+"/api/stats?"+query, &out); code != 200 {
			t.Fatalf("GET %s = %d", query, code)
		}
		return out.Stats.TotalRequests
	}
	cases := map[string]int{
		"minutes=30":          1,
		"minutes=60":          2,
		"minutes=30&hours=24": 1, // minutes wins over hours
		"hours=1&minutes=0":   2, // minutes=0 is ignored
		"hours=0":             3, // all history
		"hours=24":            3,
	}
	for q, want := range cases {
		if got := total(q); got != want {
			t.Errorf("%s: %d requests, want %d", q, got, want)
		}
	}
}

func failedRec(at time.Time, user, model string, status int, errText string) store.RequestRecord {
	r := rec(at, "ses_f", "", user)
	r.Model, r.Status, r.Error, r.AccountID = model, status, errText, "acc1"
	return r
}

func TestStatsFailedEndpoint(t *testing.T) {
	now := time.Now()
	long := strings.Repeat("x", 200)
	ts, _ := statsAdmin(t,
		failedRec(now.Add(-5*time.Minute), "u1", "m1", 429, "rate limited"),
		failedRec(now.Add(-10*time.Minute), "u1", "m1", 429, "rate limited"),
		failedRec(now.Add(-20*time.Minute), "u1", "m2", 502, "upstream down"),
		failedRec(now.Add(-40*time.Minute), "u1", "m1", 429, "rate limited"),
		failedRec(now.Add(-3*time.Hour), "u1", "m1", 429, "rate limited"),
		failedRec(now.Add(-2*time.Minute), "u1", "m1", 200, ""),
		failedRec(now.Add(-1*time.Minute), "u1", "m3", 500, long),
		failedRec(now.Add(-4*time.Minute), "u2", "m2", 429, "rate limited"))
	type failedResp struct {
		Failed []struct {
			Model  string `json:"model"`
			Status int    `json:"status"`
		} `json:"failed"`
		Groups []struct {
			Status int    `json:"status"`
			Error  string `json:"error"`
			Count  int    `json:"count"`
		} `json:"groups"`
		Total int `json:"total"`
	}
	get := func(query string) failedResp {
		t.Helper()
		var out failedResp
		if code := getJSON(t, ts.URL+"/api/stats/failed?"+query, &out); code != 200 {
			t.Fatalf("GET %s = %d", query, code)
		}
		return out
	}
	// Window: the 3h-old failure is outside minutes=60; 200s are not failures.
	out := get("minutes=60")
	if out.Total != 6 || len(out.Failed) != 6 {
		t.Fatalf("window total = %d, listed %d; want 6", out.Total, len(out.Failed))
	}
	if out.Failed[0].Status != 500 || out.Failed[0].Model != "m3" {
		t.Fatalf("newest first: %+v", out.Failed[0])
	}
	if g := out.Groups[0]; g.Status != 429 || g.Error != "rate limited" || g.Count != 4 {
		t.Fatalf("top group = %+v", g)
	}
	for _, g := range out.Groups {
		if n := utf8.RuneCountInString(g.Error); n > 120 {
			t.Fatalf("group error not shortened: %d chars", n)
		}
	}
	if u := get("minutes=60&userId=u2"); u.Total != 1 || u.Failed[0].Model != "m2" {
		t.Fatalf("user filter: %+v", u)
	}
	if m := get("minutes=60&model=m2"); m.Total != 2 || len(m.Groups) != 2 {
		t.Fatalf("model filter: %+v", m)
	}
	if l := get("hours=24&limit=2"); l.Total != 7 || len(l.Failed) != 2 {
		t.Fatalf("limit: total %d, listed %d", l.Total, len(l.Failed))
	}
	resp, err := http.Get(ts.URL + "/api/stats/failed?minutes=60")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated failed = %d, want 401", resp.StatusCode)
	}
}
