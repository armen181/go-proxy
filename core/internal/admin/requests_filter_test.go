package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

func decodeJSONResp(resp *http.Response, v any) error {
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(v)
}

func TestRequestLogFilters(t *testing.T) {
	srv, _, _, st, _, _ := buildAdmin(t)
	now := time.Now().UTC()
	recs := []store.RequestRecord{
		{Time: now.Add(-3 * time.Hour), Model: "m1", AccountID: "a1", SessionID: "s1", UserID: "u1", Status: 200},
		{Time: now.Add(-2 * time.Hour), Model: "m2", AccountID: "a2", SessionID: "s2", UserID: "u2", Status: 500},
		{Time: now.Add(-time.Hour), Model: "m1", AccountID: "a2", SessionID: "s1", UserID: "u1", Status: 429},
	}
	for _, r := range recs {
		if err := st.RecordRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	check := func(query string, want int) {
		t.Helper()
		resp := authReq(t, http.MethodGet, ts.URL+"/api/requests?"+query, testToken, nil)
		defer resp.Body.Close()
		var out struct {
			Requests []store.RequestRecord `json:"requests"`
		}
		if err := decodeJSONResp(resp, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Requests) != want {
			t.Fatalf("%s: %d requests, want %d", query, len(out.Requests), want)
		}
	}
	check("failed=1", 2)
	check("model=m1", 2)
	check("account=a2", 2)
	check("session=s1", 2)
	check("user=u2", 1)
	check("model=m1&account=a2", 1)
	before := url.QueryEscape(now.Add(-90 * time.Minute).Format(time.RFC3339))
	check("before="+before, 2)
}

func TestSessionTimeline(t *testing.T) {
	srv, _, _, st, _, _ := buildAdmin(t)
	reg := sessions.New("")
	reg.Observe(sessions.Request{ID: "s1", Model: "m", Time: time.Now()})
	srv.opts.Sessions = reg
	now := time.Now().UTC()
	if err := st.RecordRequest(store.RequestRecord{Time: now.Add(-time.Minute), Model: "m", SessionID: "s1", Status: 200,
		Tokens: store.Tokens{Input: 100000, Cached: 50000, Output: 1000, Reported: true}, FirstTokenMS: 13000, LatencyMS: 20000,
		PausedMS: 5000, ContextGuard: &store.ContextGuardRecord{DroppedMsgs: 3, EstBefore: 900, EstAfter: 600}}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/sessions/s1/timeline", testToken, nil)
	defer resp.Body.Close()
	var out struct {
		Timeline   []SessionTimelinePoint `json:"timeline"`
		ContextEnd int                    `json:"contextEnd"`
		AvgFirst   int64                  `json:"avgFirstTokenMs"`
		Saving     int64                  `json:"estimatedCompactionSavingMs"`
	}
	if err := decodeJSONResp(resp, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Timeline) != 1 || out.ContextEnd != 101000 || out.AvgFirst != 13000 || out.Saving <= 0 {
		t.Fatalf("timeline = %+v", out)
	}
	pt := out.Timeline[0]
	if pt.CachePercent != 50 || pt.PausedMs != 5000 || !pt.GuardCut || pt.GuardDroppedMsgs != 3 {
		t.Fatalf("point = %+v", pt)
	}
}
