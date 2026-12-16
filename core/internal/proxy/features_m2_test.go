// Package proxy_test: M2 (request replay) end-to-end validation against the
// single-upstream stack built by buildE2EReplayStack (defined in e2e_test.go,
// which lives in this external test package). The stack enables CaptureBodies
// and wires the admin API with the proxy server (replay) and the store.
package proxy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// waitForRecords polls the request log until it holds at least n records
// (some records are written after the response) or fails after 3 s.
func waitForRecords(t *testing.T, st *store.Store, n int) []store.RequestRecord {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		recs, _ := st.Log.Recent(0)
		if len(recs) >= n || time.Now().After(deadline) {
			return recs
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// m2Chat POSTs a chat completion to the proxy with a fixed client key.
func m2Chat(t *testing.T, url, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new chat: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer incoming")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("chat: %v", err)
	}
	return resp
}

// m2AdminReq issues an admin API request with the e2e admin token.
func m2AdminReq(t *testing.T, adminTS *httptest.Server, method, path string, body any) *http.Response {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, adminTS.URL+path, rd)
	if err != nil {
		t.Fatalf("new admin req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// TestFeaturesM2Replay covers request replay end to end against the
// single-upstream e2e stack: the captured body of a chat can be fetched, and
// replaying it calls the primary upstream again and logs a record with the
// original id as ReplayID.
func TestFeaturesM2Replay(t *testing.T) {
	proxyTS, adminTS, primary, st, _ := buildE2EReplayStack(t)

	t.Run("replay_captured_body", func(t *testing.T) {
		// A fresh chat to capture (newest primary record).
		before, _ := st.Log.Recent(0)
		resp := m2Chat(t, proxyTS.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"replay me"}],"stream":false}`)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("primary status = %d", resp.StatusCode)
		}

		recs := waitForRecords(t, st, len(before)+1)
		var orig *store.RequestRecord
		for i := range recs {
			if recs[i].ReplayID == "" && recs[i].Captured {
				orig = &recs[i]
				break
			}
		}
		if orig == nil {
			t.Fatalf("no captured original: %+v", recs)
		}
		primaryBefore := primary.callsFor("sk-primary")

		// GET the captured body.
		bodyResp := m2AdminReq(t, adminTS, http.MethodGet, "/api/requests/"+orig.ID+"/body", nil)
		bodyJSON := readBodyM2(t, bodyResp)
		if bodyResp.StatusCode != 200 {
			t.Fatalf("GET body: %d %s", bodyResp.StatusCode, bodyJSON)
		}
		if !strings.Contains(bodyJSON, `"model":"deepseek-v4-flash"`) || !strings.Contains(bodyJSON, "replay me") {
			t.Fatalf("captured body wrong: %s", bodyJSON)
		}

		// Replay it.
		replayResp := m2AdminReq(t, adminTS, http.MethodPost, "/api/requests/"+orig.ID+"/replay", nil)
		replayBody := readBodyM2(t, replayResp)
		if replayResp.StatusCode != 200 {
			t.Fatalf("replay: %d %s", replayResp.StatusCode, replayBody)
		}
		var out struct {
			ReplayID string `json:"replayId"`
			Model    string `json:"model"`
			Status   int    `json:"status"`
		}
		if err := json.Unmarshal([]byte(replayBody), &out); err != nil {
			t.Fatalf("unmarshal replay: %v", err)
		}
		if out.ReplayID != orig.ID {
			t.Fatalf("replayId = %q, want %q", out.ReplayID, orig.ID)
		}
		if out.Model != "deepseek-v4-flash" {
			t.Fatalf("replay model = %q", out.Model)
		}
		if out.Status != 200 {
			t.Fatalf("replay status = %d", out.Status)
		}

		// The log has a new record with ReplayID; primary called again.
		recs, _ = st.Log.Recent(0)
		var replayRec *store.RequestRecord
		for i := range recs {
			if recs[i].ReplayID == orig.ID {
				replayRec = &recs[i]
				break
			}
		}
		if replayRec == nil {
			t.Fatalf("no replay record in log: %+v", recs)
		}
		if primary.callsFor("sk-primary") != primaryBefore+1 {
			t.Fatalf("primary calls after replay = %d, want %d", primary.callsFor("sk-primary"), primaryBefore+1)
		}
	})
}

// readBodyM2 drains and closes a response body (name avoids clashing with the
// package-internal readBody helper in features_backlog_test.go).
func readBodyM2(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}
