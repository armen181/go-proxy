package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/users"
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

// People know the names, not the ids: both work, in any case. A name that
// matches in full wins over names that only contain it.
func TestRequestLogFiltersByName(t *testing.T) {
	srv, _, _, st, _, live := buildAdmin(t)
	if _, err := live.Update(func(c *config.Config) error {
		c.Accounts = []config.Account{{ID: "a1", Name: "Work", Key: "sk-test-1", Enabled: true},
			{ID: "a2", Name: "Work 2", Key: "sk-test-2", Enabled: true}, {ID: "a3", Name: "Home", Key: "sk-test-3", Enabled: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	srv.opts.Registry.ApplyConfig(live.Get())
	reg := users.NewRegistry()
	phone, _, err := reg.Create("Phone", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.opts.Users = reg
	srv.opts.Sessions = sessions.New("")
	srv.opts.Sessions.Observe(sessions.Request{ID: "ses_abc123", Model: "m", Time: time.Now()})
	srv.opts.Sessions.SetTitle("ses_abc123", "Fix the login page")
	for _, r := range []store.RequestRecord{
		{Model: "opencode-go/Kimi-K3", AccountID: "a1", SessionID: "ses_abc123", UserID: phone.ID, UserName: "Phone"},
		{Model: "glm-5.2", AccountID: "a2", SessionID: "ses_def456", UserID: "u-gone", UserName: "Old laptop"},
		{Model: "glm-5.2", AccountID: "a3"},
	} {
		r.Time, r.Status = time.Now(), 200
		if err := st.RecordRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]int{
		"account=Work": 1, "account=work": 1, "account=wor": 2, "account=a1": 1, "account=A1": 1, "account=a": 0, "account=nobody": 0,
		"user=phone": 1, "user=" + phone.ID: 1, "user=laptop": 1, "user=u-gone": 1,
		"session=ses_abc123": 1, "session=ses_abc": 1, "session=ses_": 2, "session=LOGIN": 1, "session=abc1": 1, "session=xyz": 0,
		"model=kimi-k3": 1, "model=KIMI": 1, "account=+Work+": 1, "account=+": 3, "model=opencode-go/kimi-k3": 1, "model=glm-5.2": 2,
	} {
		rec := httptest.NewRecorder()
		srv.handleRequests(rec, httptest.NewRequest(http.MethodGet, "/api/requests?"+query, nil))
		var out struct {
			Requests []store.RequestRecord `json:"requests"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Requests) != want {
			t.Errorf("%s: %d requests, want %d", query, len(out.Requests), want)
		}
	}
}

type timelineAnswer struct {
	Timeline    []SessionTimelinePoint `json:"timeline"`
	ContextEnd  int                    `json:"contextEnd"`
	TotalInput  int                    `json:"totalInputTokens"`
	TotalPaused int64                  `json:"totalPausedMs"`
	AvgFirst    int64                  `json:"avgFirstTokenMs"`
	Saving      int64                  `json:"estimatedCompactionSavingMs"`
	CompactAt   int                    `json:"compactAtTokens"`
}

func timelineOf(t *testing.T, settings func(*config.Config), recs ...store.RequestRecord) timelineAnswer {
	t.Helper()
	srv, _, _, st, _, live := buildAdmin(t)
	if settings != nil {
		if _, err := live.Update(func(c *config.Config) error { settings(c); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	reg := sessions.New("")
	reg.Observe(sessions.Request{ID: "s1", Model: "m", Time: time.Now()})
	srv.opts.Sessions = reg
	for i, r := range recs {
		r.Time = time.Now().Add(time.Duration(i-len(recs)) * time.Minute)
		if r.Model == "" {
			r.Model = "m"
		}
		if err := st.RecordRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	srv.writeSessionTimeline(rec, "s1")
	var out timelineAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func turn(input int, firstMS int64) store.RequestRecord {
	return store.RequestRecord{SessionID: "s1", Status: 200, Tokens: store.Tokens{Input: input, Output: 500, Reported: true}, FirstTokenMS: firstMS, LatencyMS: firstMS + 5000}
}

func TestSessionTimeline(t *testing.T) {
	out := timelineOf(t, nil, store.RequestRecord{SessionID: "s1", Status: 200,
		Tokens: store.Tokens{Input: 100000, Cached: 50000, Output: 1000, Reported: true}, FirstTokenMS: 13000, LatencyMS: 20000,
		PausedMS: 5000, ContextGuard: &store.ContextGuardRecord{DroppedMsgs: 3, EstBefore: 900, EstAfter: 600}})
	// The 5 s on hold are a pause, not a slow first token.
	if len(out.Timeline) != 1 || out.ContextEnd != 101000 || out.AvgFirst != 8000 || out.TotalPaused != 5000 {
		t.Fatalf("timeline = %+v", out)
	}
	pt := out.Timeline[0]
	if pt.FirstTokenMs != 8000 || pt.CachePercent != 50 || pt.PausedMs != 5000 || !pt.GuardCut || pt.GuardDroppedMsgs != 3 {
		t.Fatalf("point = %+v", pt)
	}
}

// "Context now" is the last step, also after a compaction made it small, and
// a failed last request does not empty it.
func TestSessionTimelineContextIsTheLastStep(t *testing.T) {
	failed := store.RequestRecord{SessionID: "s1", Status: 502}
	if out := timelineOf(t, nil, turn(100000, 2000), turn(20000, 2000), failed); out.ContextEnd != 20500 {
		t.Fatalf("context = %d, want 20500", out.ContextEnd)
	}
}

// A subagent has its own context: it is listed, and does not change the
// session's numbers.
func TestSessionTimelineKeepsSubagentsApart(t *testing.T) {
	sub := turn(300000, 60000)
	sub.SessionID, sub.ParentSessionID, sub.PausedMS = "s2", "s1", 1000
	out := timelineOf(t, nil, turn(20000, 2000), sub)
	if len(out.Timeline) != 2 || out.Timeline[1].SessionID != "s2" {
		t.Fatalf("timeline = %+v, want the subagent listed", out.Timeline)
	}
	if out.ContextEnd != 20500 || out.TotalInput != 20000 || out.AvgFirst != 2000 || out.TotalPaused != 0 || out.Saving != 0 {
		t.Fatalf("summary = %+v, want the session's own numbers", out)
	}
}

// Compacting saves the time for the tokens above the threshold, and never
// more than a turn really took.
func TestSessionTimelineCompactionSaving(t *testing.T) {
	small := make([]store.RequestRecord, 11)
	for i := range small {
		small[i] = turn(100000, 2000)
	}
	if out := timelineOf(t, nil, small...); out.Saving != 0 || out.CompactAt != defaultCompactAt {
		t.Fatalf("saving = %d ms at %d, want 0 for turns under the threshold", out.Saving, out.CompactAt)
	}
	held := turn(400000, 3600000+30000)
	held.PausedMS = 3600000
	out := timelineOf(t, nil, turn(300000, 60000), turn(300000, 4000), held)
	// 100k above 200k = 13 s; 4 s is all the second took; 200k above = 26 s.
	if want := int64(13000 + 4000 + 26000); out.Saving != want {
		t.Fatalf("saving = %d ms, want %d", out.Saving, want)
	}
	own := turn(150000, 60000)
	own.UserID = "u-pc"
	set := func(c *config.Config) {
		c.Settings.CompactAtTokens = 120000
		c.Machines = []config.Machine{{ID: "00ff", Name: "HP", Host: "127.0.0.1", Port: 22, User: "a", ConsoleUserID: "u-pc", CompactAtTokens: 50000}}
	}
	if out := timelineOf(t, set, own); out.CompactAt != 50000 || out.Saving != 13000 {
		t.Fatalf("saving = %d ms at %d, want 13000 at the PC's own 50000", out.Saving, out.CompactAt)
	}
	own.UserID = ""
	if out := timelineOf(t, set, own); out.CompactAt != 120000 || out.Saving != 3900 {
		t.Fatalf("saving = %d ms at %d, want 3900 at the general 120000", out.Saving, out.CompactAt)
	}
}
