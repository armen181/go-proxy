// Package proxy_test: M2 (request replay + traffic mirroring) end-to-end
// validation against the dual-mock stack built by buildE2EMirrorStack
// (defined in e2e_test.go, which lives in this external test package).
//
// buildE2EMirrorStack already enables CaptureBodies + MirrorEnabled and wires
// the admin API with the proxy server (replay) + store.
package proxy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/store"
)

// mirrorChat POSTs a chat completion to the proxy with a fixed client key.
func mirrorChat(t *testing.T, url, body string) *http.Response {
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

// mirrorAdminReq issues an admin API request with the e2e admin token.
func mirrorAdminReq(t *testing.T, adminTS *httptest.Server, method, path string, body any) *http.Response {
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

// TestFeaturesM2ReplayAndMirroring covers M2 end to end against the
// dual-mock mirror stack:
//   - (a) a non-streaming chat hits the primary AND the mirror; the log has
//     2 records, both Mirrored=true, with the primary/mirror account ids;
//   - (b) a failing mirror upstream leaves the primary 200 and puts the error
//     only on the mirror record;
//   - (c) replay via the admin API: GET the captured body, POST replay →
//     replayId == original id, model matches, a new record carries
//     ReplayID, the primary upstream is called again, the mirror is NOT;
//   - (d) a streaming chat never reaches the mirror.
func TestFeaturesM2ReplayAndMirroring(t *testing.T) {
	proxyTS, adminTS, primary, mirror, st, primaryID, mirrorID := buildE2EMirrorStack(t)

	t.Run("mirror_sends_copy", func(t *testing.T) {
		resp := mirrorChat(t, proxyTS.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("primary status = %d", resp.StatusCode)
		}
		if primary.callsFor("sk-primary") != 1 {
			t.Fatalf("primary calls = %d, want 1", primary.callsFor("sk-primary"))
		}
		recs := waitForRecords(t, st, 2)
		if mirror.callsFor("sk-mirror") != 1 {
			t.Fatalf("mirror calls = %d, want 1", mirror.callsFor("sk-mirror"))
		}
		if len(recs) != 2 {
			t.Fatalf("log len = %d, want 2 (primary + mirror)", len(recs))
		}
		primaryRec, mirrorRec := recordByAccount(recs, primaryID), recordByAccount(recs, mirrorID)
		if !primaryRec.Mirrored || primaryRec.AccountID != primaryID {
			t.Fatalf("primary record wrong: %+v", primaryRec)
		}
		if !mirrorRec.Mirrored || mirrorRec.AccountID != mirrorID {
			t.Fatalf("mirror record wrong: %+v", mirrorRec)
		}
		if !primaryRec.Captured || primaryRec.ID == "" {
			t.Fatalf("primary not captured: %+v", primaryRec)
		}
	})

	t.Run("mirror_failure_isolated", func(t *testing.T) {
		mirror.mu.Lock()
		mirror.status["sk-mirror"] = 500
		mirror.mu.Unlock()

		resp := mirrorChat(t, proxyTS.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"fail"}],"stream":false}`)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("primary failed because of mirror: %d %s", resp.StatusCode, body)
		}
		if !strings.Contains(string(body), `"id":"ok"`) {
			t.Fatalf("primary response wrong: %s", body)
		}

		recs := waitForRecords(t, st, 4)
		if p := recordByAccount(recs, primaryID); p.Status != 200 || !p.Mirrored {
			t.Fatalf("primary record wrong: %+v", p)
		}
		m := recordByAccount(recs, mirrorID)
		if !m.Mirrored || m.Status == 200 {
			t.Fatalf("mirror record should carry the failure: %+v", m)
		}
		if m.Error == "" {
			t.Fatalf("mirror record missing error: %+v", m)
		}

		// Reset the forced failure so the replay subtest runs clean.
		mirror.mu.Lock()
		delete(mirror.status, "sk-mirror")
		mirror.mu.Unlock()
	})

	t.Run("replay_captured_body", func(t *testing.T) {
		// A fresh chat to capture (newest primary record).
		before, _ := st.Log.Recent(0)
		resp := mirrorChat(t, proxyTS.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"replay me"}],"stream":false}`)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("primary status = %d", resp.StatusCode)
		}

		// The mirror copy of this chat is written in the background. Wait for
		// its record (primary + mirror) before the mirror call count is read as
		// a baseline; otherwise the copy lands mid-test and looks like a replay.
		recs := waitForRecords(t, st, len(before)+2)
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
		mirrorBefore := mirror.callsFor("sk-mirror")

		// GET the captured body.
		bodyResp := mirrorAdminReq(t, adminTS, http.MethodGet, "/api/requests/"+orig.ID+"/body", nil)
		bodyJSON := readBodyM2(t, bodyResp)
		if bodyResp.StatusCode != 200 {
			t.Fatalf("GET body: %d %s", bodyResp.StatusCode, bodyJSON)
		}
		if !strings.Contains(bodyJSON, `"model":"deepseek-v4-flash"`) || !strings.Contains(bodyJSON, "replay me") {
			t.Fatalf("captured body wrong: %s", bodyJSON)
		}

		// Replay it.
		replayResp := mirrorAdminReq(t, adminTS, http.MethodPost, "/api/requests/"+orig.ID+"/replay", nil)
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

		// The log has a new record with ReplayID; primary called again;
		// mirror calls UNCHANGED (replay never mirrors).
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
		if mirror.callsFor("sk-mirror") != mirrorBefore {
			t.Fatalf("replay mirrored again: %d != %d", mirror.callsFor("sk-mirror"), mirrorBefore)
		}
	})

	t.Run("streaming_not_mirrored", func(t *testing.T) {
		before := mirror.callsFor("sk-mirror")
		resp := mirrorChat(t, proxyTS.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"stream"}],"stream":true}`)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("stream status = %d", resp.StatusCode)
		}
		if mirror.callsFor("sk-mirror") != before {
			t.Fatalf("streaming request was mirrored: %d != %d", mirror.callsFor("sk-mirror"), before)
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
