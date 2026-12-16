package config

import (
	"errors"
	"testing"
)

// fakeFacts is a FactsSource backed by a literal map keyed by the model id as
// the test spells it (matching is by bare, normalized id).
type fakeFacts map[string]Facts

func (f fakeFacts) Facts(model string) (Facts, bool) {
	v, ok := f[modelKey(model)]
	return v, ok
}

func boolp(b bool) *bool { return &b }

func setLive(t *testing.T, p ProviderKind, src FactsSource) {
	t.Helper()
	SetLiveFacts(p, src)
	t.Cleanup(func() { SetLiveFacts(p, nil) })
}

func setBuiltin(t *testing.T, p ProviderKind, src FactsSource) {
	t.Helper()
	SetBuiltinFacts(p, src)
	t.Cleanup(func() { SetBuiltinFacts(p, nil) })
}

func TestProtocolFromCatalog(t *testing.T) {
	setLive(t, ProviderOpenCode, fakeFacts{
		"grok-4.7":         {Protocols: []ModelProtocol{ProtocolResponses}},
		"claude-haiku-5-5": {Protocols: []ModelProtocol{ProtocolMessages}},
		"gemini-4-argon":   {Unsupported: true},
		"minimax-m4":       {Protocols: []ModelProtocol{ProtocolChat, ProtocolMessages}},
	})
	cases := []struct {
		model, path string
		want        ModelProtocol
	}{
		{"grok-4.7", "/v1/chat/completions", ProtocolResponses},
		{"grok-4.7", "/v1/responses", ProtocolResponses},
		{"claude-haiku-5-5", "/v1/messages", ProtocolMessages},
		{"minimax-m4", "/v1/messages", ProtocolMessages},
		{"minimax-m4", "/v1/chat/completions", ProtocolChat},
	}
	for _, c := range cases {
		got, err := ProtocolFor(ProviderOpenCode, c.model, c.path)
		if err != nil || got != c.want {
			t.Errorf("ProtocolFor(%s, %s) = %q, %v; want %q", c.model, c.path, got, err, c.want)
		}
	}
	_, err := ProtocolFor(ProviderOpenCode, "gemini-4-argon", "/v1/chat/completions")
	if !errors.Is(err, ErrUnsupportedProtocol) {
		t.Errorf("gemini-4-argon: err = %v, want ErrUnsupportedProtocol", err)
	}
}

func TestProtocolProviderScoped(t *testing.T) {
	setLive(t, ProviderOpenCode, fakeFacts{"gpt-6-luna": {Protocols: []ModelProtocol{ProtocolResponses}}})
	setLive(t, ProviderOpenDesign, fakeFacts{"gpt-6-luna": {Protocols: []ModelProtocol{ProtocolChat}}})
	if got, _ := ProtocolFor(ProviderOpenDesign, "gpt-6-luna", "/v1/responses"); got != ProtocolChat {
		t.Errorf("open-design gpt-6-luna = %q, want chat", got)
	}
	if got, _ := ProtocolFor(ProviderOpenCode, "gpt-6-luna", "/v1/responses"); got != ProtocolResponses {
		t.Errorf("opencode gpt-6-luna = %q, want responses", got)
	}
}

func TestVisionCapableProviderScoped(t *testing.T) {
	setLive(t, ProviderOpenCode, fakeFacts{"kimi-k3": {Vision: boolp(true)}})
	setBuiltin(t, ProviderCommandCode, fakeFacts{"glm-5.3": {Vision: boolp(true)}})
	if !VisionCapable(ProviderOpenCode, "kimi-k3") {
		t.Error("opencode kimi-k3 should be vision-capable (live)")
	}
	if VisionCapable(ProviderOpenCode, "glm-5.3") {
		t.Error("opencode glm-5.3 is text-only, must not be vision-capable")
	}
	if !VisionCapable(ProviderCommandCode, "zai/glm-5.3") {
		t.Error("commandcode zai/glm-5.3 should be vision-capable (builtin)")
	}
}

func TestFactsFallbackWhenNoCatalog(t *testing.T) {
	SetLiveFacts(ProviderOpenCode, nil)
	if got, _ := ProtocolFor(ProviderOpenCode, "minimax-m3", "/v1/messages"); got != ProtocolMessages {
		t.Errorf("builtin minimax-m3 = %q, want messages", got)
	}
	if got, _ := ProtocolFor(ProviderOpenCode, "unknown-model-xyz", "/v1/chat/completions"); got != ProtocolChat {
		t.Errorf("unknown model = %q, want chat (legacy default)", got)
	}
	if f := FactsFor(ProviderOpenCode, "glm-5.3"); f.ContextWindow != 1000000 || f.Source != "builtin" {
		t.Errorf("builtin facts glm-5.3 = %+v", f)
	}
}

func TestFactsLiveFieldsWinOverBuiltin(t *testing.T) {
	setLive(t, ProviderOpenCode, fakeFacts{"glm-5.3": {ContextWindow: 500, InputLimit: 400}})
	f := FactsFor(ProviderOpenCode, "glm-5.3")
	if f.InputLimit != 400 || f.ContextWindow != 500 {
		t.Errorf("live limits not used: %+v", f)
	}
	if f.Source != "live" {
		t.Errorf("Source = %q, want live", f.Source)
	}
}
