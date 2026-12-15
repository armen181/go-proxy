package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Review C1: once the pinned account is benched, Pick leads with a
// fallback-tier account; the guards must still use the PINNED provider.
// Anthropic /v1/messages pinned to OpenCode must never go to Command Code.
func TestMessagesNotSentToCommandCodeWhenPinnedBenched(t *testing.T) {
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 200, body: commandStreamOK}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	od, odHits, _ := keyedFake(t, map[string]fakeReply{"sk-test-od1": {Status: 200, Body: okChat}})
	oc, _, _ := keyedFake(t, map[string]fakeReply{"sk-test-oc1": {Status: 200, Body: okChat}})
	h := newFailoverHarness(t, []config.Account{ocAccount("oc1"), ccAccount("cc1"), odAccount("od1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})
	h.reg.MarkBenched("oc1", time.Now().Add(96*time.Hour), "", "quota exhausted")
	status, body, _ := h.post(t, "/opencode-go/v1/messages",
		`{"model":"deepseek-v4.1-flash","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if n := cm.callsFor("generate:sk-test-cc1"); n != 0 {
		t.Fatalf("Command Code generate calls = %d, want 0", n)
	}
	if odHits("sk-test-od1") != 1 {
		t.Fatalf("od1 hits = %d, want 1", odHits("sk-test-od1"))
	}
}

// Review C1/P3: the SECOND request (pinned account already benched) must also
// skip a fallback provider's "model not found" and end with the clear 429 —
// never the raw upstream 404.
func TestSecondRequestFallbackModelNotFoundGivesClearMessage(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	oc, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 404, Body: `{"error":{"message":"model not found"}}`},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	for i := 1; i <= 2; i++ {
		status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
		if status != 429 || !strings.Contains(body, "Next available: od1 at ") {
			t.Fatalf("request %d: status=%d body=%s", i, status, body)
		}
	}
}

// Review I5: an Anthropic /v1/messages request falling back to OpenCode must
// use OpenCode's Messages auth (x-api-key + anthropic-version), not Bearer.
func TestMessagesFallbackToOpenCodeUsesAPIKeyAuth(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	var mu sync.Mutex
	var gotAuth, gotKey, gotVersion string
	oc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth, gotKey, gotVersion = r.Header.Get("Authorization"), r.Header.Get("x-api-key"), r.Header.Get("anthropic-version")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	t.Cleanup(oc.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/messages",
		`{"model":"deepseek-v4.1-flash","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotKey != "sk-test-oc1" || gotVersion == "" || gotAuth != "" {
		t.Fatalf("auth=%q x-api-key=%q anthropic-version=%q", gotAuth, gotKey, gotVersion)
	}
}

// Review M3: a stated reset months away (e.g. echoed or bogus) is capped.
func TestBenchUntilCapsFarFuture(t *testing.T) {
	now := time.Now()
	e := &upstream.Error{StatusCode: 402, Message: "quota resets at 2027-06-01T00:00:00Z"}
	got := benchUntil(e, accountsAccountForTest(), upstream.LimitQuota, now)
	if got.After(now.Add(maxBench + time.Second)) {
		t.Fatalf("bench until %v exceeds the %v cap", got, maxBench)
	}
}
