//go:build freewip

// WIP: exercises the opencode-free provider, whose implementation currently
// lives in stash@{0} ("wip-muse-spark") and conflicts with this branch. Run
// these tests with: go test -tags freewip ./...
package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsFreeModel(t *testing.T) {
	free := []string{
		"mimo-v2.5-free",
		"deepseek-v4-flash-free",
		"muse-spark-1.2-contributor-free",
		"big-pickle",
		"opencode-free/mimo-v2.5-free",
		"commandcode/big-pickle",
	}
	for _, id := range free {
		if !IsFreeModel(id) {
			t.Errorf("IsFreeModel(%q) = false, want true", id)
		}
	}
	paid := []string{
		"kimi-k3",
		"glm-5.2",
		"opencode-go/kimi-k3",
		"mimo-v2.5",
		"big-pickle-jar",
		"",
	}
	for _, id := range paid {
		if IsFreeModel(id) {
			t.Errorf("IsFreeModel(%q) = true, want false", id)
		}
	}
}

func TestFreeModelsFiltersCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data": []Model{
				{ID: "kimi-k3"},
				{ID: "mimo-v2.5-free"},
				{ID: "big-pickle"},
			},
		})
	}))
	defer srv.Close()
	c := NewWithClient(srv.URL, srv.Client())
	models, err := c.FreeModels(context.Background())
	if err != nil {
		t.Fatalf("FreeModels: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("FreeModels = %d models, want 2", len(models))
	}
}

func TestNewFreeInferenceRequestHasNoAuth(t *testing.T) {
	c := New(DefaultFreeBaseURL)
	req, err := c.NewFreeInferenceRequest(context.Background(), http.MethodPost, "/v1/chat/completions", nil, "", "sess-1")
	if err != nil {
		t.Fatalf("NewFreeInferenceRequest: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want empty (keyless tier)", got)
	}
	if got := req.Header.Get("x-api-key"); got != "" {
		t.Errorf("x-api-key = %q, want empty (keyless tier)", got)
	}
	if got := req.Header.Get("User-Agent"); got != FreeUserAgent {
		t.Errorf("User-Agent = %q, want FreeUserAgent", got)
	}
	for _, h := range []string{"x-opencode-project", "x-opencode-session", "x-opencode-request", "x-opencode-client"} {
		if got := req.Header.Get(h); got == "" {
			t.Errorf("header %s missing (CLI identity bucket)", h)
		}
	}
	if got, want := req.Header.Get("x-opencode-session"), "sess-1"; got != want {
		t.Errorf("x-opencode-session = %q, want %q", got, want)
	}
}

func TestNewFreeInferenceRequestWithKey(t *testing.T) {
	c := New(DefaultFreeBaseURL)
	req, err := c.NewFreeInferenceRequest(context.Background(), http.MethodPost, "/v1/chat/completions", nil, "sk-test", "sess-1")
	if err != nil {
		t.Fatalf("NewFreeInferenceRequest: %v", err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer sk-test" {
		t.Errorf("Authorization = %q, want keyed bearer", got)
	}
}
