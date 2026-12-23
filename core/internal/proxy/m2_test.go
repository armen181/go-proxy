package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// m2Settings returns DefaultSettings with body capture enabled.
func m2Settings() config.Settings {
	s := config.DefaultSettings()
	s.CaptureBodies = true
	return s
}

// TestIntegrationCaptureWritesBodiesRecord verifies that with CaptureBodies on
// the request record gets an ID + Captured=true and the body lands in the
// bodies log (keyed by id), while requests.log stays content-free.
func TestIntegrationCaptureWritesBodiesRecord(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"capture me"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("request log len = %d, want 1", len(recs))
	}
	rec := recs[0]
	if rec.ID == "" {
		t.Fatalf("record has no id: %+v", rec)
	}
	if !rec.Captured {
		t.Fatalf("record not marked Captured: %+v", rec)
	}

	body, ok := st.GetBody(rec.ID)
	if !ok {
		t.Fatalf("body not captured for id %q", rec.ID)
	}
	if body.Path != "/v1/chat/completions" || body.Method != http.MethodPost {
		t.Fatalf("body record path/method = %s %s", body.Method, body.Path)
	}
	if !strings.Contains(string(body.RequestJSON), "capture me") {
		t.Fatalf("body JSON missing content: %s", body.RequestJSON)
	}

	// The request record itself must never serialize prompt content (the
	// bodies live only in the bodies log).
	raw, _ := json.Marshal(rec)
	if strings.Contains(string(raw), "capture me") {
		t.Fatalf("request record JSON leaked prompt content: %s", raw)
	}
}

// TestIntegrationCaptureDisabledStaysClean verifies the default (capture off)
// never assigns ids or writes bodies.
func TestIntegrationCaptureDisabledStaysClean(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"secret"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs, _ := st.Log.Recent(0)
	if len(recs) != 1 || recs[0].ID != "" || recs[0].Captured {
		t.Fatalf("capture must stay off by default: %+v", recs)
	}
	if _, ok := st.GetBody("anything"); ok {
		t.Fatalf("bodies log must be empty when capture is off")
	}
}

// TestIntegrationReplayReplaysCapturedBody verifies the replay path: a
// captured request is re-forwarded through serveInference, producing a NEW
// record with ReplayID=<original id> and the same model; the upstream sees the
// same body.
func TestIntegrationReplayReplaysCapturedBody(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"replay me"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs, _ := st.Log.Recent(0)
	orig := recs[0]
	if orig.ID == "" || !orig.Captured {
		t.Fatalf("original not captured: %+v", orig)
	}

	body, _ := st.GetBody(orig.ID)
	replayed, err := srv.ReplayRequest(t.Context(), body)
	if err != nil {
		t.Fatalf("ReplayRequest: %v", err)
	}
	if replayed.ReplayID != orig.ID {
		t.Fatalf("replayed ReplayID = %q, want %q", replayed.ReplayID, orig.ID)
	}
	if replayed.Model != "deepseek-v4-flash" {
		t.Fatalf("replayed model = %q", replayed.Model)
	}
	if replayed.Status != 200 {
		t.Fatalf("replayed status = %d, want 200: %s", replayed.Status, replayed.Error)
	}

	// The replay is a NEW record in the log (3 records: original + replay).
	recs, _ = st.Log.Recent(0)
	if len(recs) != 2 {
		t.Fatalf("log len = %d, want 2 (original + replay)", len(recs))
	}
	if recs[0].ReplayID != orig.ID {
		t.Fatalf("log replay record missing ReplayID: %+v", recs[0])
	}
	// The upstream was called twice (original + replay).
	if z.callsFor("/v1/chat/completions:sk-a") != 2 {
		t.Fatalf("upstream calls = %d, want 2", z.callsFor("/v1/chat/completions:sk-a"))
	}
}
