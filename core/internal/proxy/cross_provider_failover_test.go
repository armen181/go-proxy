package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

func ocAccount(id string) config.Account {
	return config.Account{ID: id, Name: id, Key: "sk-test-" + id, Enabled: true, Provider: config.ProviderOpenCode}
}

func ccAccount(id string) config.Account {
	return config.Account{ID: id, Name: id, Key: "sk-test-" + id, Enabled: true, Provider: config.ProviderCommandCode}
}

// Open-Design account out of balance → the same request is served by the
// OpenCode account, under OpenCode's name for the same model.
func TestPinnedOpenDesignFailsOverToOpenCode(t *testing.T) {
	od, odHits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	oc, ocHits, ocBody := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || strings.Contains(body, "insufficient") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if odHits("sk-test-od1") != 1 || ocHits("sk-test-oc1") != 1 {
		t.Fatalf("hits od=%d oc=%d", odHits("sk-test-od1"), ocHits("sk-test-oc1"))
	}
	if !strings.Contains(ocBody("sk-test-oc1"), `"model":"deepseek-v4.1-flash"`) {
		t.Fatalf("OpenCode received %s", ocBody("sk-test-oc1"))
	}
}

// Command Code receives its own slug for the same model.
func TestFallbackToCommandCodeUsesSlug(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 200, body: commandStreamOK}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ccAccount("cc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 || !strings.Contains(body, "hello from commandcode") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := cm.generateModel(); got != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("gateway model = %q, want deepseek/deepseek-v4.1-flash", got)
	}
}

// A Command Code-pinned request falling back to Open-Design sends the bare
// model name (no "deepseek/" vendor prefix).
func TestCommandCodePinnedFallsBackWithBareName(t *testing.T) {
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 403, body: `{"error":{"message":"Insufficient credits"}}`}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	od, _, odBody := keyedFake(t, map[string]fakeReply{"sk-test-od1": {Status: 200, Body: okChat}})
	h := newFailoverHarness(t, []config.Account{ccAccount("cc1"), odAccount("od1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})
	status, body, _ := h.post(t, "/commandcode/v1/chat/completions",
		`{"model":"deepseek/deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	got := odBody("sk-test-od1")
	if strings.Contains(got, `deepseek/`) || !strings.Contains(got, `"model":"deepseek-v4.1-flash`) {
		t.Fatalf("Open-Design received %s", got)
	}
}

// A fallback provider that does not have the model is skipped, not benched.
func TestFallbackModelNotFoundSkipsWithoutBench(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	oc, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-oc1": {Status: 404, Body: `{"error":{"message":"model not found"}}`},
	})
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 200, body: commandStreamOK}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1"), ccAccount("cc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if a, _ := h.reg.Get("oc1"); !a.CooldownUntil.IsZero() {
		t.Fatalf("oc1 benched until %v for a missing model", a.CooldownUntil)
	}
}

// Anthropic /v1/messages cannot be carried by the Command Code gateway
// converter: it is never a fallback target for that path.
func TestMessagesNotSentToCommandCodeFallback(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 200, body: commandStreamOK}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ccAccount("cc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})
	status, body, _ := h.post(t, "/open-design/v1/messages",
		`{"model":"deepseek-v4.1-flash","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 429 || !strings.Contains(body, "Next available: od1 at ") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if n := cm.callsFor("generate:sk-test-cc1"); n != 0 {
		t.Fatalf("Command Code generate calls = %d, want 0", n)
	}
}

// crossProviderFailover:false keeps a pinned request on its provider.
func TestCrossProviderDisabledSetting(t *testing.T) {
	od, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
	})
	oc, ocHits, _ := keyedFake(t, map[string]fakeReply{"sk-test-oc1": {Status: 200, Body: okChat}})
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), ocAccount("oc1")}, func(o *Options) {
		odWire(od.URL)(o)
		o.Client = upstream.New(oc.URL)
	})
	h.rtr.SetCrossProviderFailover(false)
	status, _, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 429 || ocHits("sk-test-oc1") != 0 {
		t.Fatalf("status=%d oc hits=%d", status, ocHits("sk-test-oc1"))
	}
}

func TestSettingsCrossProviderFailoverDefaultOn(t *testing.T) {
	var s config.Settings
	if !s.CrossProviderFailoverOn() {
		t.Fatal("nil must mean on")
	}
	off := false
	s.CrossProviderFailover = &off
	if s.CrossProviderFailoverOn() {
		t.Fatal("explicit false must mean off")
	}
}
