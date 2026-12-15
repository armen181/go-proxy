package proxy

import (
	"encoding/json"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// literalFacts is a config.FactsSource backed by a map of bare ids.
type literalFacts map[string]config.Facts

func (l literalFacts) Facts(model string) (config.Facts, bool) {
	f, ok := l[model]
	return f, ok
}

func installLiveFacts(t *testing.T, p config.ProviderKind, src config.FactsSource) {
	t.Helper()
	config.SetLiveFacts(p, src)
	t.Cleanup(func() { config.SetLiveFacts(p, nil) })
}

func TestContextBudgetUsesInputLimit(t *testing.T) {
	installLiveFacts(t, config.ProviderOpenCode, literalFacts{
		"gpt-5.6-luna": {ContextWindow: 1050000, InputLimit: 922000},
	})
	if got := modelContextLimit("gpt-5.6-luna"); got != 922000 {
		t.Fatalf("guard budget source = %d, want input limit 922000", got)
	}
	if got := modelContextLimit("glm-5.3"); got != 1000000 {
		t.Fatalf("builtin fallback = %d, want 1000000", got)
	}
}

func TestMaxOutputClampedToCatalog(t *testing.T) {
	body := []byte(`{"model":"muse-spark-1.3-contributor","max_output_tokens":256000}`)
	out := clampMaxOutput(body, 131072)
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["max_output_tokens"] != float64(131072) {
		t.Fatalf("max_output_tokens = %v, want 131072", doc["max_output_tokens"])
	}
	// An explicit value under the cap is forwarded unchanged.
	small := []byte(`{"max_tokens":1000}`)
	if string(clampMaxOutput(small, 131072)) != string(small) {
		t.Fatal("value under the cap must be untouched")
	}
	// Absent limit stays absent; no cap (0) means no change.
	none := []byte(`{"model":"m"}`)
	if string(clampMaxOutput(none, 131072)) != string(none) {
		t.Fatal("absent limit must not be filled in")
	}
	if string(clampMaxOutput(body, 0)) != string(body) {
		t.Fatal("cap 0 means unknown: body must be unchanged")
	}
}

func TestUnsupportedModelRefusedBeforeForwarding(t *testing.T) {
	installLiveFacts(t, config.ProviderOpenCode, literalFacts{
		"gemini-4-argon": {Unsupported: true},
	})
	_, err := config.ProtocolFor(config.ProviderOpenCode, "gemini-4-argon", "/v1/chat/completions")
	if err == nil {
		t.Fatal("unsupported model must return an error from ProtocolFor")
	}
}

// A responses-only model keeps its native endpoint: the upstream receives
// /v1/responses unchanged (no translation in either direction).
func TestResponsesClientNotTranslatedForResponsesOnlyModel(t *testing.T) {
	up := &responsesOnlyUpstream{}
	h := museHarness(t, up, museReply, museSSE)
	body := `{"model":"muse-spark-1.2-contributor","input":"hi"}`
	if status, out, _ := h.post(t, "/v1/responses", body); status != 200 {
		t.Fatalf("status %d: %s", status, out)
	}
	if up.path != "/v1/responses" {
		t.Fatalf("upstream path = %q, want /v1/responses", up.path)
	}
}

// A chat client on a responses-only model is translated to responses by the
// facts decision (the upstream sees /v1/responses).
func TestChatClientTranslatedForResponsesOnlyModel(t *testing.T) {
	up := &responsesOnlyUpstream{}
	h := museHarness(t, up, museReply, museSSE)
	body := `{"model":"muse-spark-1.2-contributor","messages":[{"role":"user","content":"hi"}]}`
	if status, out, _ := h.post(t, "/v1/chat/completions", body); status != 200 {
		t.Fatalf("status %d: %s", status, out)
	}
	if up.path != "/v1/responses" {
		t.Fatalf("upstream path = %q, want /v1/responses", up.path)
	}
}
