package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestOpenDesignClientModelsUsageInference covers the OpenAI-compatible
// Open-Design client: /v1 base-URL path joining (no duplicated /v1), Bearer
// auth with account-key/default-key resolution, the catalog-shaped Usage
// probe, and the structured auth error for a rejected key.
func TestOpenDesignClientModelsUsageInference(t *testing.T) {
	var lastAuth, lastPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		lastPath = r.URL.Path
		switch r.URL.Path {
		case "/v1/models":
			if lastAuth != "Bearer sk-good" && lastAuth != "Bearer sk-default" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"unauthorized"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4.1-flash","object":"model","owned_by":"vela"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-od","object":"chat.completion"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "sk-default", &http.Client{})

	models, err := c.Models(context.Background(), "sk-good")
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 1 || models[0].ID != "deepseek-v4.1-flash" {
		t.Fatalf("models = %+v", models)
	}
	if lastPath != "/v1/models" {
		t.Fatalf("models path = %q, want /v1/models (no duplicated /v1)", lastPath)
	}
	if lastAuth != "Bearer sk-good" {
		t.Fatalf("models auth = %q", lastAuth)
	}

	// No account key → the operator default token is used.
	if _, err := c.ModelsForce(context.Background(), ""); err != nil {
		t.Fatalf("ModelsForce default key: %v", err)
	}
	if lastAuth != "Bearer sk-default" {
		t.Fatalf("default-key auth = %q", lastAuth)
	}

	// Usage validates the key against the catalog and reports no windows
	// (the link API has no usage endpoint).
	u, err := c.Usage(context.Background(), "sk-good")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if !u.IsZero() {
		t.Fatalf("usage = %+v, want zero (no server-side windows)", u)
	}
	// Validate forces a live catalog fetch: a rejected key yields a
	// structured auth error even when the catalog cache is fresh.
	if err := c.Validate(context.Background(), "sk-bad"); err == nil {
		t.Fatalf("expected auth error for a rejected key")
	} else if ue, ok := err.(*Error); !ok || !ue.IsAuthError() {
		t.Fatalf("error = %v, want structured auth error", err)
	}

	// Inference request: OpenAI path over the /v1 base, Bearer token.
	req, err := c.NewInferenceRequest(context.Background(), http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-v4.1-flash"}`), "sk-good", AuthBearer)
	if err != nil {
		t.Fatalf("NewInferenceRequest: %v", err)
	}
	if got := req.URL.String(); got != srv.URL+"/v1/chat/completions" {
		t.Fatalf("inference URL = %q", got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer sk-good" {
		t.Fatalf("inference auth = %q", got)
	}
}
