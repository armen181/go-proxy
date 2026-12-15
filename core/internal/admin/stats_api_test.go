package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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
