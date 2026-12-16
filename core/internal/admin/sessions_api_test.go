package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/sessions"
)

// allDay covers every minute: 00:00–23:59 would leave out the last minute
// before midnight, and a single window cannot span 24h.
var allDay = []peak.WindowSpec{
	{Days: []string{"*"}, From: "00:00", To: "12:00"},
	{Days: []string{"*"}, From: "12:00", To: "00:00"},
}

func buildSessionsAdmin(t *testing.T, sched peak.Schedule) (*httptest.Server, *sessions.Registry) {
	t.Helper()
	srv, _, _, _, _, _ := buildAdmin(t)
	reg := sessions.New("")
	srv.opts.Sessions = reg
	srv.opts.PeakSchedule = func() peak.Schedule { return sched }
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, reg
}

type sessionsResp struct {
	Sessions []struct {
		ID        string   `json:"id"`
		ParentID  string   `json:"parentId"`
		Name      string   `json:"name"`
		PausePeak bool     `json:"pausePeak"`
		Waiting   bool     `json:"waiting"`
		Blocked   bool     `json:"blocked"`
		CacheHit  *float64 `json:"cacheHitPct"`
	} `json:"sessions"`
	Peak struct {
		Active    bool      `json:"active"`
		WindowEnd time.Time `json:"windowEnd"`
		NextStart time.Time `json:"nextStart"`
	} `json:"peak"`
}

func getSessions(t *testing.T, url string) sessionsResp {
	t.Helper()
	resp := authReq(t, http.MethodGet, url+"/api/sessions", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/sessions = %d", resp.StatusCode)
	}
	var out sessionsResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSessionsAPIListToggleResume(t *testing.T) {
	always, _ := peak.Parse(allDay, nil)
	ts, reg := buildSessionsAdmin(t, always)
	now := time.Now()
	reg.Observe(sessions.Request{ID: "ses_main", Time: now, FirstPrompt: "Fix the router", Input: 1000, Cached: 900})
	reg.Observe(sessions.Request{ID: "ses_sub", ParentID: "ses_main", Time: now})

	out := getSessions(t, ts.URL)
	if len(out.Sessions) != 2 || !out.Peak.Active || out.Peak.WindowEnd.IsZero() {
		t.Fatalf("list = %+v", out)
	}
	var main *struct {
		ID        string   `json:"id"`
		ParentID  string   `json:"parentId"`
		Name      string   `json:"name"`
		PausePeak bool     `json:"pausePeak"`
		Waiting   bool     `json:"waiting"`
		Blocked   bool     `json:"blocked"`
		CacheHit  *float64 `json:"cacheHitPct"`
	}
	for i := range out.Sessions {
		if out.Sessions[i].ID == "ses_main" {
			main = &out.Sessions[i]
		}
	}
	if main == nil || main.Name != "Fix the router" || main.CacheHit == nil || *main.CacheHit != 90 {
		t.Fatalf("main session = %+v", main)
	}

	resp := authReq(t, http.MethodPut, ts.URL+"/api/sessions/ses_main", testToken, map[string]any{"pausePeak": true})
	resp.Body.Close()
	if resp.StatusCode != 200 || !reg.PausePeak("ses_main", "") {
		t.Fatalf("toggle status %d", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPut, ts.URL+"/api/sessions/nope", testToken, map[string]any{"pausePeak": true})
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("unknown session toggle = %d", resp.StatusCode)
	}

	reg.Observe(sessions.Request{ID: "ses_main", Time: time.Now(), Paused: true})
	if out := getSessions(t, ts.URL); !findWaiting(out, "ses_main") {
		t.Fatalf("paused session not shown as waiting: %+v", out.Sessions)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/sessions/ses_main/resume", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 || !reg.Resumed("ses_main", "", time.Now()) {
		t.Fatalf("resume status %d", resp.StatusCode)
	}
	if out := getSessions(t, ts.URL); findWaiting(out, "ses_main") {
		t.Fatal("resumed session still waiting")
	}
}

func findWaiting(out sessionsResp, id string) bool {
	for _, s := range out.Sessions {
		if s.ID == id {
			return s.Waiting
		}
	}
	return false
}

func TestSessionsResumeOffPeakIsConflict(t *testing.T) {
	never, _ := peak.Parse(nil, nil)
	ts, reg := buildSessionsAdmin(t, never)
	reg.Observe(sessions.Request{ID: "s", Time: time.Now()})
	resp := authReq(t, http.MethodPost, ts.URL+"/api/sessions/s/resume", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("resume off-peak = %d, want 409", resp.StatusCode)
	}
}

func TestSessionsSummaryInState(t *testing.T) {
	always, _ := peak.Parse(allDay, nil)
	ts, reg := buildSessionsAdmin(t, always)
	reg.Observe(sessions.Request{ID: "a", Time: time.Now()})
	reg.Observe(sessions.Request{ID: "b", Time: time.Now()})
	reg.SetPausePeak("b", true)
	reg.Observe(sessions.Request{ID: "b", Time: time.Now(), Paused: true})
	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	var st map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	sum, _ := st["sessions"].(map[string]any)
	if sum["active"] != float64(2) || sum["waiting"] != float64(1) || sum["pausedSwitch"] != float64(1) {
		t.Fatalf("state.sessions = %v", sum)
	}
}

func TestSessionsAPICustomHours(t *testing.T) {
	never, _ := peak.Parse(nil, nil)
	ts, reg := buildSessionsAdmin(t, never)
	reg.Observe(sessions.Request{ID: "s1", Time: time.Now()})
	put := func(body map[string]any) int {
		resp := authReq(t, http.MethodPut, ts.URL+"/api/sessions/s1", testToken, body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := put(map[string]any{"pauseWindows": []any{map[string]any{"days": []string{"*"}, "from": "00:00", "to": "12:00"}, map[string]any{"days": []string{"*"}, "from": "12:00", "to": "00:00"}}}); code != 200 {
		t.Fatalf("set custom hours = %d", code)
	}
	if w := reg.PauseWindows("s1", ""); len(w) != 2 {
		t.Fatalf("stored windows = %v", w)
	}
	// The session's own schedule is reported (active now), unlike the global one.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/sessions", testToken, nil)
	var out struct {
		Sessions []struct {
			ID         string `json:"id"`
			PauseHours struct {
				Custom    bool              `json:"custom"`
				Active    bool              `json:"active"`
				WindowEnd time.Time         `json:"windowEnd"`
				Windows   []peak.WindowSpec `json:"windows"`
			} `json:"pauseHours"`
		} `json:"sessions"`
		Peak struct {
			Active bool `json:"active"`
		} `json:"peak"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if len(out.Sessions) != 1 || !out.Sessions[0].PauseHours.Custom || !out.Sessions[0].PauseHours.Active || out.Peak.Active {
		t.Fatalf("view = %+v", out)
	}
	if code := put(map[string]any{"pauseWindows": []any{map[string]any{"days": []string{"funday"}, "from": "1", "to": "2"}}}); code != 400 {
		t.Fatalf("invalid hours = %d, want 400", code)
	}
	if code := put(map[string]any{"pauseWindows": nil}); code != 200 || reg.PauseWindows("s1", "") != nil {
		t.Fatalf("clear custom hours = %d, windows %v", code, reg.PauseWindows("s1", ""))
	}
	// Resume now uses the session's own window.
	put(map[string]any{"pausePeak": true, "pauseWindows": []any{map[string]any{"days": []string{"*"}, "from": "00:00", "to": "12:00"}, map[string]any{"days": []string{"*"}, "from": "12:00", "to": "00:00"}}})
	resp = authReq(t, http.MethodPost, ts.URL+"/api/sessions/s1/resume", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("resume during the session's own window = %d", resp.StatusCode)
	}
}

func TestSessionsDefaultsEndpoint(t *testing.T) {
	always, _ := peak.Parse(allDay, nil)
	ts, _ := buildSessionsAdmin(t, always)

	resp := authReq(t, http.MethodPut, ts.URL+"/api/sessions/defaults", testToken, map[string]any{"pauseNewSessions": true})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT defaults = %d", resp.StatusCode)
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/sessions/defaults", testToken, nil)
	var got struct {
		PauseNewSessions bool `json:"pauseNewSessions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !got.PauseNewSessions {
		t.Fatal("GET defaults should show pauseNewSessions true")
	}

	var list struct {
		Defaults struct {
			PauseNewSessions bool `json:"pauseNewSessions"`
		} `json:"defaults"`
	}
	resp = authReq(t, http.MethodGet, ts.URL+"/api/sessions", testToken, nil)
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !list.Defaults.PauseNewSessions {
		t.Fatal("GET /api/sessions should carry defaults.pauseNewSessions true")
	}

	resp = authReq(t, http.MethodPut, ts.URL+"/api/sessions/defaults", testToken, map[string]any{"pauseNewSessions": "yes please"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad body = %d, want 400", resp.StatusCode)
	}

	resp = authReq(t, http.MethodPut, ts.URL+"/api/sessions/defaults", "", map[string]any{"pauseNewSessions": false})
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", resp.StatusCode)
	}
}
