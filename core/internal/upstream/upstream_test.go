package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return data
}

func TestParseGoUsageLimitError(t *testing.T) {
	body := fixture(t, "golimit.json")
	// Headers recorded live: 429 + retry-after + text/plain content type.
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header: http.Header{
			"Content-Type": []string{"text/plain;charset=UTF-8"},
			"Retry-After":  []string{"772461"},
		},
	}
	e := ParseError(resp, body)
	if !e.IsUsageLimit() {
		t.Fatalf("Type = %q, want GoUsageLimitError", e.Type)
	}
	if e.StatusCode != 429 {
		t.Fatalf("StatusCode = %d", e.StatusCode)
	}
	if e.RetryAfterSecs != 772461 {
		t.Fatalf("RetryAfterSecs = %d, want 772461", e.RetryAfterSecs)
	}
	if e.LimitName != "monthly" {
		t.Fatalf("LimitName = %q, want monthly", e.LimitName)
	}
	if e.Workspace == "" {
		t.Fatalf("workspace missing")
	}
	if !strings.Contains(e.Message, "usage limit") {
		t.Fatalf("message = %q", e.Message)
	}
}

func TestParseAuthError(t *testing.T) {
	resp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{},
	}
	e := ParseError(resp, []byte(`{"error":{"type":"AuthError","message":"Missing API key."}}`))
	if !e.IsAuthError() {
		t.Fatalf("not an auth error: %+v", e)
	}
	if e.Message != "Missing API key." {
		t.Fatalf("message = %q", e.Message)
	}
}

func TestParseErrorTopLevelMetadataWins(t *testing.T) {
	// Both error.metadata and top-level metadata present; top-level must win.
	body := `{"type":"error","error":{"type":"GoUsageLimitError","message":"x","metadata":{"limitName":"weekly"}},"metadata":{"workspace":"wrk_1","limitName":"monthly"}}`
	e := ParseError(&http.Response{StatusCode: 429}, []byte(body))
	if e.LimitName != "monthly" {
		t.Fatalf("LimitName = %q, want monthly (top-level metadata)", e.LimitName)
	}
	if e.Workspace != "wrk_1" {
		t.Fatalf("Workspace = %q", e.Workspace)
	}
}

func TestClientModelsAndUsage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(t, "models.json"))
	})
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture(t, "usage.json"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := NewWithClient(srv.URL, &http.Client{})
	models, err := c.Models(context.Background())
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) < 20 {
		t.Fatalf("models = %d", len(models))
	}

	u, err := c.Usage(context.Background(), "sk-good")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if u.Monthly.Percent != 100 || u.Monthly.Status != "rate-limited" {
		t.Fatalf("usage monthly = %+v", u.Monthly)
	}
	if u.Rolling.Status != "ok" {
		t.Fatalf("usage rolling = %+v", u.Rolling)
	}

	// Bad key → structured auth error.
	_, err = c.Usage(context.Background(), "sk-bad")
	if err == nil {
		t.Fatalf("expected error for bad key")
	}
	var ue *Error
	if !errorsAs(err, &ue) || !ue.IsAuthError() {
		t.Fatalf("expected auth error, got %v", err)
	}
}

func TestAuthHeaders(t *testing.T) {
	b := AuthHeaders("sk-1", AuthBearer)
	if b["Authorization"] != "Bearer sk-1" {
		t.Fatalf("bearer headers: %v", b)
	}
	x := AuthHeaders("sk-2", AuthXAPIKey)
	if x["x-api-key"] != "sk-2" || x["anthropic-version"] != "2023-06-01" {
		t.Fatalf("x-api-key headers: %v", x)
	}
}

// errorsAs is a tiny helper to keep the dependency surface stdlib-only clear.
func errorsAs(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}
