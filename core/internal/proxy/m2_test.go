package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// m2Settings returns DefaultSettings with capture + mirroring configured.
func m2Settings() config.Settings {
	s := config.DefaultSettings()
	s.CaptureBodies = true
	s.MirrorEnabled = true
	s.MirrorAccountID = "acct-mirror"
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
	replayed, err := srv.ReplayRequest(body)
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
	if replayed.Mirrored {
		t.Fatalf("replayed request must not be mirrored")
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

// TestIntegrationMirrorSendsCopyAndRecordsMirror verifies traffic mirroring:
// the mirror account receives a copy of the request and a Mirrored record is
// written, while the primary record is also flagged Mirrored.
func TestIntegrationMirrorSendsCopyAndRecordsMirror(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-m"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-m"] = zenResult{status: 200, body: `{"id":"mirror-resp","model":"deepseek-v4-flash"}`}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"mirror me"}],"stream":false}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("primary status = %d, want 200", resp.StatusCode)
	}

	// Two records: primary + mirror. The mirror runs in the background, so
	// wait for its record (written after the mirror call returns) before
	// counting calls.
	recs := waitForRecords(t, st, 2)

	// Both accounts received the request (primary + mirror).
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("primary calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-a"))
	}
	if z.callsFor("/v1/chat/completions:sk-m") != 1 {
		t.Fatalf("mirror calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-m"))
	}
	if len(recs) != 2 {
		t.Fatalf("log len = %d, want 2 (primary + mirror)", len(recs))
	}
	primary := recordByAccount(recs, "acct-a")
	mirror := recordByAccount(recs, "acct-mirror")
	if !primary.Mirrored {
		t.Fatalf("primary record not marked Mirrored: %+v", primary)
	}
	if !mirror.Mirrored {
		t.Fatalf("mirror record not marked Mirrored: %+v", mirror)
	}
	if mirror.AccountID != "acct-mirror" {
		t.Fatalf("mirror account = %q, want acct-mirror", mirror.AccountID)
	}
	if mirror.Model != "deepseek-v4-flash" {
		t.Fatalf("mirror model = %q", mirror.Model)
	}
	if mirror.ReplayID != "" {
		t.Fatalf("mirror must not carry ReplayID: %+v", mirror)
	}
}

// TestIntegrationMirrorFailureDoesNotFailPrimary verifies a failing mirror
// upstream never affects the primary response; the failure lands only on the
// mirror record.
func TestIntegrationMirrorFailureDoesNotFailPrimary(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-m"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	// The mirror account's chat endpoint fails hard (500).
	z.chatBy["sk-m"] = zenResult{status: 500, body: `{"error":"boom"}`}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"mirror fail"}],"stream":false}`)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("primary failed because of mirror: %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "hello from zen") {
		t.Fatalf("primary response wrong: %s", body)
	}

	recs := waitForRecords(t, st, 2)
	primary := recordByAccount(recs, "acct-a")
	if primary.Status != 200 || !primary.Mirrored {
		t.Fatalf("primary record wrong: %+v", primary)
	}
	mirror := recordByAccount(recs, "acct-mirror")
	if !mirror.Mirrored || mirror.Status == 200 {
		t.Fatalf("mirror record wrong: %+v", mirror)
	}
	if mirror.Error == "" {
		t.Fatalf("mirror record should carry the failure: %+v", mirror)
	}
}

// TestIntegrationMirrorSkippedForStreaming verifies streaming requests are not
// mirrored (the mirror target cannot handle SSE) and mirrored/replayed
// requests are not re-mirrored.
func TestIntegrationMirrorSkippedForStreaming(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-m"] = usageOK
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n"
	z.chatBy["sk-a"] = zenResult{status: 200, body: sse, extraHeaders: map[string]string{"Content-Type": "text/event-stream"}}
	z.chatBy["sk-m"] = zenResult{status: 200, body: sse, extraHeaders: map[string]string{"Content-Type": "text/event-stream"}}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, _, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"stream"}],"stream":true}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}
	// Only the primary was called — streaming is never mirrored.
	if z.callsFor("/v1/chat/completions:sk-a") != 1 {
		t.Fatalf("primary calls = %d, want 1", z.callsFor("/v1/chat/completions:sk-a"))
	}
	if z.callsFor("/v1/chat/completions:sk-m") != 0 {
		t.Fatalf("streaming request was mirrored: %d calls", z.callsFor("/v1/chat/completions:sk-m"))
	}
}

// TestIntegrationMirrorModelOverride verifies MirrorModelOverride rewrites the
// mirrored copy's model (and the mirror record's Model field) without touching
// the primary.
func TestIntegrationMirrorModelOverride(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-m"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-m"] = zenResult{status: 200, body: `{"id":"m","model":"grok-4.5"}`}

	settings := m2Settings()
	settings.MirrorModelOverride = "grok-4.5"
	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, settings)
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"override"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("primary status = %d", resp.StatusCode)
	}

	recs := waitForRecords(t, st, 2)
	mirror := recordByAccount(recs, "acct-mirror")
	if mirror.AccountID != "acct-mirror" || mirror.Model != "grok-4.5" {
		t.Fatalf("mirror model not overridden: %+v", mirror)
	}
	// The primary kept its own model.
	if p := recordByAccount(recs, "acct-a"); p.Model != "deepseek-v4-flash" {
		t.Fatalf("primary model changed by mirror override: %+v", p)
	}
}

// TestIntegrationReplaySkipsMirrorAndStreaming verifies a replayed request is
// not mirrored again (replay is a real request but must not loop).
func TestIntegrationReplaySkipsMirror(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-m"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-m"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	// Original request (non-streaming) → mirrored.
	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs, _ := st.Log.Recent(0)
	var orig *store.RequestRecord
	for i := range recs {
		if recs[i].ReplayID == "" && recs[i].Captured {
			orig = &recs[i]
			break
		}
	}
	if orig == nil {
		t.Fatalf("original captured record not found: %+v", recs)
	}

	beforeMirrorCalls := z.callsFor("/v1/chat/completions:sk-m")

	// Replay the original: must NOT re-mirror (no loop).
	body, _ := st.GetBody(orig.ID)
	replayed, err := srv.ReplayRequest(body)
	if err != nil {
		t.Fatalf("ReplayRequest: %v", err)
	}
	if replayed.ReplayID != orig.ID {
		t.Fatalf("replayed ReplayID = %q", replayed.ReplayID)
	}
	if replayed.Mirrored {
		t.Fatalf("replay must not be mirrored")
	}
	if z.callsFor("/v1/chat/completions:sk-m") != beforeMirrorCalls {
		t.Fatalf("replay triggered an extra mirror call: %d", z.callsFor("/v1/chat/completions:sk-m"))
	}
}

// readFile helper removed; see TestIntegrationCaptureWritesBodiesRecord.
var _ = json.Marshal
var _ = time.Now
