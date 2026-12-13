package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

func TestApplyAuthBearer(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "http://x/v1/chat/completions", strings.NewReader(`{}`))
	req.Header.Set("x-api-key", "leak")
	req.Header.Set("Authorization", "Bearer old")
	applyAuth(req, "sk-abc123", upstream.AuthBearer)
	if got := req.Header.Get("Authorization"); got != "Bearer sk-abc123" {
		t.Fatalf("Authorization = %q", got)
	}
	if req.Header.Get("x-api-key") != "" {
		t.Fatalf("x-api-key leaked into bearer request")
	}
}

func TestApplyAuthXAPIKey(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "http://x/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer old")
	applyAuth(req, "sk-abc123", upstream.AuthXAPIKey)
	if got := req.Header.Get("x-api-key"); got != "sk-abc123" {
		t.Fatalf("x-api-key = %q", got)
	}
	if got := req.Header.Get("anthropic-version"); got != "2023-06-01" {
		t.Fatalf("anthropic-version = %q", got)
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatalf("Authorization should be removed for messages")
	}
}

func TestApplyAuthXAPIKeyKeepsVersion(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "http://x/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("anthropic-version", "2024-10-22")
	applyAuth(req, "sk-abc123", upstream.AuthXAPIKey)
	if got := req.Header.Get("anthropic-version"); got != "2024-10-22" {
		t.Fatalf("existing anthropic-version overwritten: %q", got)
	}
}

func TestExtractModel(t *testing.T) {
	body := []byte(`{"model":"opencode-go/kimi-k3","messages":[]}`)
	orig, model, out := extractModel(body)
	if orig != "opencode-go/kimi-k3" {
		t.Fatalf("original = %q", orig)
	}
	if model != "kimi-k3" {
		t.Fatalf("model = %q", model)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("out not json: %v", err)
	}
	if m["model"] != "kimi-k3" {
		t.Fatalf("forwarded model = %v", m["model"])
	}
	// Original body when no prefix.
	body2 := []byte(`{"model":"deepseek-v4-flash"}`)
	_, model2, out2 := extractModel(body2)
	if model2 != "deepseek-v4-flash" || string(out2) != string(body2) {
		t.Fatalf("no-prefix case broken: %q %q", model2, out2)
	}
	// Non-JSON body passes through untouched.
	body3 := []byte(`not json`)
	_, model3, out3 := extractModel(body3)
	if model3 != "" || string(out3) != "not json" {
		t.Fatalf("non-json case broken")
	}
}

func TestBearerToken(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "http://x/", nil)
	req.Header.Set("Authorization", "Bearer abc")
	if got := bearerToken(req); got != "abc" {
		t.Fatalf("bearerToken = %q", got)
	}
	req.Header.Set("Authorization", "bearer  xyz ")
	if got := bearerToken(req); got != "xyz" {
		t.Fatalf("bearerToken lowercase = %q", got)
	}
	req.Header.Set("Authorization", "Basic abc")
	if got := bearerToken(req); got != "" {
		t.Fatalf("bearerToken basic = %q", got)
	}
}

func TestCopyForwardHeadersSkipsAuthAndFraming(t *testing.T) {
	src := http.Header{}
	src.Set("Authorization", "Bearer secret")
	src.Set("x-api-key", "secret2")
	src.Set("Content-Type", "application/json")
	src.Set("Connection", "keep-alive")
	src.Set("X-Custom", "kept")
	dst := http.Header{}
	copyForwardHeaders(dst, src)
	if dst.Get("Authorization") != "" || dst.Get("x-api-key") != "" {
		t.Fatalf("auth leaked: %v", dst)
	}
	if dst.Get("Connection") != "" {
		t.Fatalf("connection leaked")
	}
	if dst.Get("Content-Type") != "application/json" || dst.Get("X-Custom") != "kept" {
		t.Fatalf("legit headers lost: %v", dst)
	}
}

func TestParseUsageTokensJSON(t *testing.T) {
	body := `{"id":"x","usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`
	tok := parseUsageTokens([]byte(body))
	if tok.Input != 10 || tok.Output != 20 || tok.Total != 30 {
		t.Fatalf("tokens = %+v", tok)
	}
}

func TestParseUsageTokensSSE(t *testing.T) {
	// Anthropic semantics: input_tokens EXCLUDES cache reads, so the canonical
	// Input folds cache_read in (5 + 2) and Cached stays a decomposition.
	body := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"usage\":{\"input_tokens\":5,\"output_tokens\":7,\"cache_read_input_tokens\":2}}\n\ndata: [DONE]\n\n"
	tok := parseUsageTokens([]byte(body))
	if tok.Input != 7 || tok.Output != 7 || tok.Cached != 2 || tok.Total != 14 {
		t.Fatalf("tokens = %+v", tok)
	}
}
