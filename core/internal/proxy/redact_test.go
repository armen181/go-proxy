package proxy

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// redactSettings returns m2Settings (capture on) with redaction enabled and a
// custom replacement, exercising the override path.
func redactSettings() config.Settings {
	s := m2Settings()
	s.RedactEnabled = true
	s.RedactReplacement = "***"
	return s
}

// TestIntegrationRedactCapture verifies that with capture + redact on, the
// stored BodyRecord's requestJSON is scrubbed (no sk- key, no email) while the
// primary forwarded request still carries the raw body upstream, and replaying
// the redacted body works (200, no crash).
func TestIntegrationRedactCapture(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, redactSettings())
	ts := setupServer(t, srv)

	body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"email alice@example.com key sk-abcdefghijklmnopqrstuvwxyz"}]}`
	resp := doChat(t, ts.URL, body)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 1 || recs[0].ID == "" || !recs[0].Captured {
		t.Fatalf("record not captured: %+v", recs)
	}

	got, ok := st.GetBody(recs[0].ID)
	if !ok {
		t.Fatalf("body not found for id %q", recs[0].ID)
	}
	stored := string(got.RequestJSON)
	if strings.Contains(stored, "alice@example.com") {
		t.Fatalf("email leaked into stored body: %s", stored)
	}
	if strings.Contains(stored, "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("sk-key leaked into stored body: %s", stored)
	}
	if !strings.Contains(stored, "***") {
		t.Fatalf("custom replacement missing from stored body: %s", stored)
	}
	if !strings.Contains(stored, "deepseek-v4-flash") {
		t.Fatalf("stored body lost model: %s", stored)
	}

	// The upstream must have received the RAW (unredacted) body.
	upstreamBody := z.lastBody("/v1/chat/completions")
	if !strings.Contains(upstreamBody, "alice@example.com") || !strings.Contains(upstreamBody, "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("upstream body was redacted: %s", upstreamBody)
	}

	// A redacted stored body is not what the client sent, so replaying it is
	// refused rather than forwarding the scrubbed text upstream (P24).
	if !got.Redacted {
		t.Fatalf("stored body not flagged as redacted")
	}
	if _, err := srv.ReplayRequest(got); !errors.Is(err, store.ErrBodyRedacted) {
		t.Fatalf("ReplayRequest error = %v, want ErrBodyRedacted", err)
	}
}

// TestIntegrationRedactError verifies an upstream error echoing a key gets
// scrubbed in the stored rec.Error when redaction is on.
func TestIntegrationRedactError(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	// The upstream error body echoes the failing key. A 400 is passed through
	// to the client (quota/rate limits are now replaced by the proxy's own
	// "all accounts exhausted" message, which carries no upstream text).
	z.chatBy["sk-a"] = zenResult{status: 400, body: `{"error":{"type":"invalid_request_error","message":"invalid key sk-abcdefghijklmnopqrstuvwxyz used by alice@example.com"}}`}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, redactSettings())
	ts := setupServer(t, srv)

	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}

	recs, err := st.Log.Recent(0)
	if err != nil {
		t.Fatalf("request log: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("log len = %d, want 1", len(recs))
	}
	errStr := recs[0].Error
	if strings.Contains(errStr, "sk-abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("key leaked into record error: %q", errStr)
	}
	if strings.Contains(errStr, "alice@example.com") {
		t.Fatalf("email leaked into record error: %q", errStr)
	}
	if !strings.Contains(errStr, "***") {
		t.Fatalf("replacement missing from error: %q", errStr)
	}
}

// TestCaptureImpliesRedaction verifies that capturing bodies implies redaction
// even when RedactEnabled is off: the stored body is scrubbed, while the
// request forwarded upstream still carries the raw body.
func TestCaptureImpliesRedaction(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	// m2Settings() has capture on and RedactEnabled off.
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"email alice@example.com key sk-test-AAAAAAAAAAAAAAAAAAAAAA"}]}`
	resp := doChat(t, ts.URL, body)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()

	recs, _ := st.Log.Recent(0)
	got, ok := st.GetBody(recs[0].ID)
	if !ok {
		t.Fatalf("body not captured")
	}
	stored := string(got.RequestJSON)
	if strings.Contains(stored, "alice@example.com") || strings.Contains(stored, "sk-test-AAAAAAAAAAAAAAAAAAAAAA") {
		t.Fatalf("stored body must be redacted when capture is on: %s", stored)
	}
	if !strings.Contains(stored, "[REDACTED]") {
		t.Fatalf("stored body missing replacement marker: %s", stored)
	}
}
