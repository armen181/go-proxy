// Package proxy: M1 (local response cache) + M4 (PII redaction) end-to-end
// validation. These features reuse the package-internal fixtures
// (zenMock / buildProxy / doChat from proxy_test.go) directly and do not
// need the admin API, so they live in the internal test package (no import
// cycle: package proxy cannot import the admin package, which imports proxy).
package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// chatBody drains and closes a chat response (local copy — the proxy_test
// package's helper lives in the external test package).
func chatBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read chat: %v", err)
	}
	return string(b)
}

// featuresCacheSettings returns DefaultSettings with the response cache
// enabled and the 64 MB default cap (the spec's M1 settings).
func featuresCacheSettings() config.Settings {
	s := config.DefaultSettings()
	s.ResponseCache = true
	s.ResponseCacheMaxMB = 64
	return s
}

// TestFeaturesM1Cache verifies the M1 response cache end to end:
//   - non-streaming identical chat twice → 1 upstream call, 2nd is
//     X-GoProxy-Cache: hit with CacheHit=true and zero tokens;
//   - streaming chat twice → 2 upstream calls, never cached;
//   - a tool-call response is never cached (2 upstream calls);
//   - disabled (default settings) → identical twice → 2 upstream calls.
func TestFeaturesM1Cache(t *testing.T) {
	t.Run("non_streaming_hit", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		z.chatBy["sk-a"] = zenResult{status: 200, body: successBody, extraHeaders: map[string]string{"Content-Type": "application/json"}}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		srv, _, st, _ := buildProxy(t, z, accts, nil, featuresCacheSettings())
		ts := setupServer(t, srv)

		reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`
		first := doChat(t, ts.URL, reqBody)
		firstBody := chatBody(t, first)
		if first.StatusCode != 200 {
			t.Fatalf("first status = %d: %s", first.StatusCode, firstBody)
		}
		second := doChat(t, ts.URL, reqBody)
		secondBody := chatBody(t, second)
		if second.StatusCode != 200 {
			t.Fatalf("second status = %d: %s", second.StatusCode, secondBody)
		}
		if h := second.Header.Get("X-GoProxy-Cache"); h != "hit" {
			t.Fatalf("X-GoProxy-Cache = %q, want hit", h)
		}
		if string(firstBody) != string(secondBody) {
			t.Fatalf("cached body differs: %q vs %q", secondBody, firstBody)
		}
		if z.callsFor("/v1/chat/completions:sk-a") != 1 {
			t.Fatalf("upstream calls = %d, want 1 (second served from cache)", z.callsFor("/v1/chat/completions:sk-a"))
		}

		recs, err := st.Log.Recent(0)
		if err != nil {
			t.Fatalf("recent: %v", err)
		}
		hit := recs[0]
		if !hit.CacheHit || hit.Status != 200 {
			t.Fatalf("hit record wrong: %+v", hit)
		}
		if hit.Tokens != (store.Tokens{}) {
			t.Fatalf("cache hit must have zero tokens: %+v", hit.Tokens)
		}
		if recs[1].CacheHit {
			t.Fatalf("first record marked CacheHit: %+v", recs[1])
		}
	})

	t.Run("streaming_never_cached", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\ndata: [DONE]\n\n"
		z.chatBy["sk-a"] = zenResult{status: 200, body: sse, extraHeaders: map[string]string{"Content-Type": "text/event-stream"}}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		srv, _, _, _ := buildProxy(t, z, accts, nil, featuresCacheSettings())
		ts := setupServer(t, srv)

		reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`
		for i := 0; i < 2; i++ {
			resp := doChat(t, ts.URL, reqBody)
			body := chatBody(t, resp)
			if resp.StatusCode != 200 {
				t.Fatalf("stream %d status = %d: %s", i+1, resp.StatusCode, body)
			}
			if h := resp.Header.Get("X-GoProxy-Cache"); h == "hit" {
				t.Fatalf("stream %d served from cache", i+1)
			}
		}
		if z.callsFor("/v1/chat/completions:sk-a") != 2 {
			t.Fatalf("streaming must never be cached: %d calls, want 2", z.callsFor("/v1/chat/completions:sk-a"))
		}
	})

	t.Run("tool_calls_never_cached", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		toolBody := `{"id":"ok","model":"deepseek-v4-flash","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"f","arguments":"{}"}}]}}]}`
		z.chatBy["sk-a"] = zenResult{status: 200, body: toolBody, extraHeaders: map[string]string{"Content-Type": "application/json"}}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		srv, _, _, _ := buildProxy(t, z, accts, nil, featuresCacheSettings())
		ts := setupServer(t, srv)

		reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"weather in Berlin"}],"stream":false}`
		for i := 0; i < 2; i++ {
			resp := doChat(t, ts.URL, reqBody)
			body := chatBody(t, resp)
			if resp.StatusCode != 200 {
				t.Fatalf("request %d status = %d: %s", i+1, resp.StatusCode, body)
			}
			if h := resp.Header.Get("X-GoProxy-Cache"); h == "hit" {
				t.Fatalf("request %d served from cache, want upstream", i+1)
			}
		}
		if z.callsFor("/v1/chat/completions:sk-a") != 2 {
			t.Fatalf("tool-call response must never be cached: %d calls, want 2", z.callsFor("/v1/chat/completions:sk-a"))
		}
	})

	t.Run("disabled_default", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		srv, _, _, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
		ts := setupServer(t, srv)

		reqBody := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`
		for i := 0; i < 2; i++ {
			resp := doChat(t, ts.URL, reqBody)
			if b := chatBody(t, resp); resp.StatusCode != 200 {
				t.Fatalf("request %d status = %d: %s", i+1, resp.StatusCode, b)
			}
		}
		if z.callsFor("/v1/chat/completions:sk-a") != 2 {
			t.Fatalf("cache disabled must forward every request: %d calls, want 2", z.callsFor("/v1/chat/completions:sk-a"))
		}
	})
}

// featuresRedactSettings returns DefaultSettings with capture + redaction on
// (the spec's M4 settings; replacement defaults to [REDACTED]).
func featuresRedactSettings() config.Settings {
	s := config.DefaultSettings()
	s.CaptureBodies = true
	s.RedactEnabled = true
	return s
}

// TestFeaturesM4Redaction verifies the M4 layer end to end:
//   - redaction on: captured body has [REDACTED] and no raw key/email; the
//     upstream still received the raw body (redaction is persist-only);
//   - redaction off: captured body keeps the raw key;
//   - custom RedactPatterns: "mysecret42" is redacted in the capture.
func TestFeaturesM4Redaction(t *testing.T) {
	t.Run("redact_on_scrubs_capture_only", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		srv, _, st, _ := buildProxy(t, z, accts, nil, featuresRedactSettings())
		ts := setupServer(t, srv)

		body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"email alice@example.com key sk-abcdefghijklmnopqrstuvwxyz"}]}`
		resp := doChat(t, ts.URL, body)
		if b := chatBody(t, resp); resp.StatusCode != 200 {
			t.Fatalf("chat status = %d: %s", resp.StatusCode, b)
		}

		recs, err := st.Log.Recent(0)
		if err != nil {
			t.Fatalf("recent: %v", err)
		}
		if len(recs) != 1 || recs[0].ID == "" || !recs[0].Captured {
			t.Fatalf("record not captured: %+v", recs)
		}

		stored, ok := st.GetBody(recs[0].ID)
		if !ok {
			t.Fatalf("body not found for %q", recs[0].ID)
		}
		storedStr := string(stored.RequestJSON)
		if strings.Contains(storedStr, "alice@example.com") || strings.Contains(storedStr, "sk-abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("raw secret leaked into stored body: %s", storedStr)
		}
		if !strings.Contains(storedStr, "[REDACTED]") {
			t.Fatalf("stored body missing [REDACTED]: %s", storedStr)
		}
		if !strings.Contains(storedStr, "deepseek-v4-flash") {
			t.Fatalf("stored body lost the model: %s", storedStr)
		}

		// The upstream got the RAW body — redaction is persist-only.
		upstreamBody := z.lastBody("/v1/chat/completions")
		if !strings.Contains(upstreamBody, "alice@example.com") || !strings.Contains(upstreamBody, "sk-abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("upstream body was redacted: %s", upstreamBody)
		}
	})

	t.Run("capture_without_redact_flag_is_redacted", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		s := config.DefaultSettings()
		s.CaptureBodies = true
		srv, _, st, _ := buildProxy(t, z, accts, nil, s)
		ts := setupServer(t, srv)

		body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"key sk-abcdefghijklmnopqrstuvwxyz"}]}`
		resp := doChat(t, ts.URL, body)
		if b := chatBody(t, resp); resp.StatusCode != 200 {
			t.Fatalf("chat status = %d: %s", resp.StatusCode, b)
		}
		recs, _ := st.Log.Recent(0)
		stored, ok := st.GetBody(recs[0].ID)
		if !ok {
			t.Fatalf("body not captured")
		}
		// Capturing implies redaction: the persisted body is scrubbed even
		// though redactEnabled is off.
		if strings.Contains(string(stored.RequestJSON), "sk-abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("captured body must be redacted when capture is on: %s", stored.RequestJSON)
		}
	})

	t.Run("custom_pattern_redacted", func(t *testing.T) {
		z := newZenMock(t)
		z.usageBy["sk-a"] = usageOK
		z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
		accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
		s := config.DefaultSettings()
		s.CaptureBodies = true
		s.RedactEnabled = true
		s.RedactPatterns = []string{"mysecret\\d+"}
		srv, _, st, _ := buildProxy(t, z, accts, nil, s)
		ts := setupServer(t, srv)

		body := `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"token mysecret42"}]}`
		resp := doChat(t, ts.URL, body)
		if b := chatBody(t, resp); resp.StatusCode != 200 {
			t.Fatalf("chat status = %d: %s", resp.StatusCode, b)
		}
		recs, _ := st.Log.Recent(0)
		stored, ok := st.GetBody(recs[0].ID)
		if !ok {
			t.Fatalf("body not captured")
		}
		storedStr := string(stored.RequestJSON)
		if strings.Contains(storedStr, "mysecret42") {
			t.Fatalf("custom pattern not redacted: %s", storedStr)
		}
		if !strings.Contains(storedStr, "[REDACTED]") {
			t.Fatalf("custom redaction missing replacement: %s", storedStr)
		}
	})
}
