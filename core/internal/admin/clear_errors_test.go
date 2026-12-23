package admin

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

type failedListResp struct {
	Failed []struct {
		Status  int  `json:"status"`
		Cleared bool `json:"cleared"`
	} `json:"failed"`
	Total        int    `json:"total"`
	ClearedCount int    `json:"clearedCount"`
	ClearedAt    string `json:"errorsClearedAt"`
}

type clearResp struct {
	ClearedAt string `json:"errorsClearedAt"`
	Previous  string `json:"previous"`
}

func postClear(t *testing.T, url string, body any) (int, clearResp) {
	t.Helper()
	resp := authReq(t, http.MethodPost, url+"/api/actions/clear-errors", testToken, body)
	defer resp.Body.Close()
	var out clearResp
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, out
}

// "Clear errors" marks every failure until now as seen: the failed list and
// the totals count only newer ones, the cleared ones can still be listed, and
// sending the previous mark back undoes it.
func TestClearErrorsAction(t *testing.T) {
	now := time.Now()
	ts, _ := statsAdmin(t,
		failedRec(now.Add(-10*time.Minute), "u1", "m1", 429, "out of quota"),
		failedRec(now.Add(-5*time.Minute), "u1", "m1", 402, "quota exhausted"),
		failedRec(now.Add(-2*time.Minute), "u1", "m1", 200, ""))
	failed := func(query string) failedListResp {
		t.Helper()
		var out failedListResp
		if code := getJSON(t, ts.URL+"/api/stats/failed?"+query, &out); code != 200 {
			t.Fatalf("GET failed = %d", code)
		}
		return out
	}
	errorCount := func() int {
		t.Helper()
		var out struct {
			Stats struct {
				ErrorRequests int `json:"errorRequests"`
				TotalRequests int `json:"totalRequests"`
			} `json:"stats"`
		}
		if code := getJSON(t, ts.URL+"/api/stats?minutes=60", &out); code != 200 {
			t.Fatalf("GET stats = %d", code)
		}
		if out.Stats.TotalRequests != 3 {
			t.Fatalf("requests %d, want 3 (cleared failures still count as requests)", out.Stats.TotalRequests)
		}
		return out.Stats.ErrorRequests
	}
	if f := failed("minutes=60"); f.Total != 2 || f.ClearedCount != 0 {
		t.Fatalf("before: total %d cleared %d", f.Total, f.ClearedCount)
	}

	code, cl := postClear(t, ts.URL, nil)
	if code != 200 || cl.ClearedAt == "" || cl.Previous != "" {
		t.Fatalf("clear = %d %+v", code, cl)
	}
	if f := failed("minutes=60"); f.Total != 0 || f.ClearedCount != 2 || f.ClearedAt != cl.ClearedAt {
		t.Fatalf("after: %+v", f)
	}
	if n := errorCount(); n != 0 {
		t.Fatalf("stats still count %d failed", n)
	}
	all := failed("minutes=60&cleared=1")
	if all.Total != 2 || len(all.Failed) != 2 || !all.Failed[0].Cleared {
		t.Fatalf("cleared=1: %+v", all)
	}

	// Undo: send the previous mark (none) back.
	if code, _ := postClear(t, ts.URL, map[string]string{"until": cl.Previous}); code != 200 {
		t.Fatalf("undo = %d", code)
	}
	if f := failed("minutes=60"); f.Total != 2 || f.ClearedCount != 0 {
		t.Fatalf("after undo: %+v", f)
	}
	if n := errorCount(); n != 2 {
		t.Fatalf("after undo stats count %d failed, want 2", n)
	}

	if code, _ := postClear(t, ts.URL, map[string]string{"until": now.Add(time.Hour).UTC().Format(time.RFC3339)}); code != http.StatusBadRequest {
		t.Fatalf("a mark in the future = %d, want 400", code)
	}
	if code, _ := postClear(t, ts.URL, map[string]string{"until": "yesterday"}); code != http.StatusBadRequest {
		t.Fatalf("a bad time = %d, want 400", code)
	}
	resp := authReq(t, http.MethodGet, ts.URL+"/api/actions/clear-errors", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", resp.StatusCode)
	}
	resp = authReq(t, http.MethodPost, ts.URL+"/api/actions/clear-errors", "wrong", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", resp.StatusCode)
	}
}

// Cleared failures are left out of the 5-minute health: right after
// "Clear errors" the line is not red because of them.
func TestComputeHealthLeavesOutClearedFailures(t *testing.T) {
	now := time.Now()
	recs := []store.RequestRecord{
		{Time: now.Add(-time.Minute), Status: 429, ErrorCleared: true},
		{Time: now.Add(-2 * time.Minute), Status: 502, ErrorCleared: true},
	}
	if h := ComputeHealth(recs, "", now); h.Level != healthNone || h.Failed != 0 {
		t.Fatalf("level %s, failed %d; want none and 0", h.Level, h.Failed)
	}
}
