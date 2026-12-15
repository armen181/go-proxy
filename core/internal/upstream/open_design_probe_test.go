package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The two verbatim error bodies the AMR link emits (see
// /tmp/opencode/amr-final/REPORT.md). Both parsers must handle them.
const (
	amrConcurrencyErrBody = `{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded] membership concurrency limit exceeded: 11/10 resets 2026-10-13T16:16:30Z","type":"tier_limit_exceeded"}}`
	amrTierErrBody        = `{"error":{"code":"tier_request_kind_not_entitled","message":"[code=tier_request_kind_not_entitled] membership tier \"go\" is not entitled to use this model for chat_completions: go 用户默认禁用全部模型（兜底规则）","type":"tier_request_kind_not_entitled"}}`
)

// TestParseOpenDesignConcurrency covers the membership concurrency rejection
// shape (verbatim body) plus negative cases.
func TestParseOpenDesignConcurrency(t *testing.T) {
	used, limit, resets, ok := parseOpenDesignConcurrency([]byte(amrConcurrencyErrBody))
	if !ok || used != 11 || limit != 10 || resets != "2026-10-13T16:16:30Z" {
		t.Fatalf("parse = (%d,%d,%q,%v), want (11,10,2026-10-13T16:16:30Z,true)", used, limit, resets, ok)
	}

	// A second observed counter value and a raw (never-unmarshalled) body.
	body12 := strings.Replace(amrConcurrencyErrBody, "11/10", "12/10", 1)
	if used, limit, resets, ok := parseOpenDesignConcurrency([]byte(body12)); !ok || used != 12 || limit != 10 || resets != "2026-10-13T16:16:30Z" {
		t.Fatalf("12/10 parse = (%d,%d,%q,%v)", used, limit, resets, ok)
	}

	for name, body := range map[string]string{
		"empty":       "",
		"ok body":     `{"id":"chatcmpl-1","choices":[]}`,
		"other error": `{"error":{"code":"model_not_found","message":"model \"x\" has no active routes"}}`,
		"tier body":   amrTierErrBody, // entitlement error carries no counter
		"no counter":  `{"error":{"code":"tier_limit_exceeded","message":"membership concurrency limit exceeded"}}`,
	} {
		if _, _, _, ok := parseOpenDesignConcurrency([]byte(body)); ok {
			t.Fatalf("%s: expected no concurrency parse", name)
		}
	}
}

// TestParseOpenDesignTier covers the entitlement error shape (verbatim body).
func TestParseOpenDesignTier(t *testing.T) {
	tier, ok := parseOpenDesignTier([]byte(amrTierErrBody))
	if !ok || tier != "go" {
		t.Fatalf("parse = (%q,%v), want (go,true)", tier, ok)
	}

	// Raw JSON (quotes still escaped) must also parse.
	raw := `membership tier \"go\" is not entitled to use this model`
	if tier, ok := parseOpenDesignTier([]byte(raw)); !ok || tier != "go" {
		t.Fatalf("raw parse = (%q,%v), want (go,true)", tier, ok)
	}

	for name, body := range map[string]string{
		"empty":          "",
		"ok body":        `{"id":"chatcmpl-1"}`,
		"concurrency":    amrConcurrencyErrBody,
		"no tier in msg": `{"error":{"code":"tier_request_kind_not_entitled","message":"not entitled"}}`,
	} {
		if _, ok := parseOpenDesignTier([]byte(body)); ok {
			t.Fatalf("%s: expected no tier parse", name)
		}
	}
}

// TestProbeLimitsBurstAndTier drives ProbeLimits against a fake link that
// allows only 2 concurrent streaming requests (the other 10 get the verbatim
// tier_limit_exceeded body) and answers a disabled model with the verbatim
// entitlement error.
func TestProbeLimitsBurstAndTier(t *testing.T) {
	var (
		mu       sync.Mutex
		active   int
		arrived  int
		chatHits int32
		release  = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models":
			if r.URL.Query().Get("all") != "true" || r.URL.Query().Get("include_internal") != "true" {
				t.Errorf("catalog query = %q, want all=true&include_internal=true", r.URL.RawQuery)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[
				{"id":"deepseek-v4.1-flash","enabled":true},
				{"id":"glm-5.3","enabled":true},
				{"id":"claude-opus-5","enabled":false},
				{"id":"gpt-6-sol","enabled":false}
			]}`))
		case r.URL.Path == "/v1/chat/completions":
			atomic.AddInt32(&chatHits, 1)
			var body struct {
				Model     string `json:"model"`
				Stream    bool   `json:"stream"`
				MaxTokens int    `json:"max_tokens"`
				Messages  []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode probe body: %v", err)
			}
			if body.MaxTokens != 1 || len(body.Messages) != 1 ||
				body.Messages[0].Role != "user" || body.Messages[0].Content != "1" {
				t.Errorf("probe body = %+v, want max_tokens 1 + one user message \"1\"", body)
			}
			if body.Model == "claude-opus-5" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(amrTierErrBody))
				return
			}
			if !body.Stream {
				t.Errorf("burst request model %q not streaming", body.Model)
			}
			// The first two arrivals hold their slots until the whole burst has
			// arrived, making the rejection count deterministic.
			// Arrival count and slot count change under one lock, so a request
			// cannot be counted as arrived but not yet active (that race let a
			// third stream through under load).
			mu.Lock()
			arrived++
			if arrived == openDesignProbeStreams {
				close(release)
			}
			active++
			cur := active
			mu.Unlock()
			defer func() {
				mu.Lock()
				active--
				mu.Unlock()
			}()
			if cur > 2 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded] membership concurrency limit exceeded: 3/2 resets 2026-10-13T16:16:30Z","type":"tier_limit_exceeded"}}`))
				return
			}
			select {
			case <-release:
			case <-time.After(3 * time.Second):
				t.Errorf("burst did not fully arrive")
			}
			// Emit a minimal OpenAI SSE stream with a usage chunk.
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"delta\":{\"content\":\"1\"}}]}\n\n" +
				"data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n" +
				"data: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "", &http.Client{})
	res, err := c.ProbeLimits(context.Background(), "sk-amr-test")
	if err != nil {
		t.Fatalf("ProbeLimits: %v", err)
	}
	if res.Tier != "go" {
		t.Fatalf("tier = %q, want go", res.Tier)
	}
	if res.ModelsEnabled != 2 || res.ModelsTotal != 4 {
		t.Fatalf("models = %d/%d, want 2/4", res.ModelsEnabled, res.ModelsTotal)
	}
	if res.ConcurrencyUsed != 3 || res.ConcurrencyLimit != 2 {
		t.Fatalf("concurrency = %d/%d, want 3/2", res.ConcurrencyUsed, res.ConcurrencyLimit)
	}
	if res.ConcurrencyResetsAt != "2026-10-13T16:16:30Z" {
		t.Fatalf("resets = %q", res.ConcurrencyResetsAt)
	}
	if res.ProbeRequests != openDesignProbeStreams || res.OKCount != 2 || res.LimitedCount != openDesignProbeStreams-2 {
		t.Fatalf("counts = %d req / %d ok / %d limited, want 12/2/10", res.ProbeRequests, res.OKCount, res.LimitedCount)
	}
	// 12 burst streams + 1 disabled-model tier call (first one already yields
	// the tier); the fake must never see more than that.
	if hits := atomic.LoadInt32(&chatHits); hits != openDesignProbeStreams+1 {
		t.Fatalf("chat calls = %d, want %d", hits, openDesignProbeStreams+1)
	}
}

// TestProbeLimitsNoLimit: when every burst stream succeeds the probe reports
// the ">=N concurrent OK" note and leaves the counter empty; with no disabled
// model it skips the tier call.
func TestProbeLimitsNoLimit(t *testing.T) {
	var chatHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4.1-flash","enabled":true}]}`))
		case "/v1/chat/completions":
			atomic.AddInt32(&chatHits, 1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\"}\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewOpenDesignClientWithClient(srv.URL+"/v1", "", &http.Client{})
	res, err := c.ProbeLimits(context.Background(), "sk-amr-test")
	if err != nil {
		t.Fatalf("ProbeLimits: %v", err)
	}
	if res.OKCount != openDesignProbeStreams || res.LimitedCount != 0 || res.ConcurrencyLimit != 0 {
		t.Fatalf("result = %+v, want all %d OK with no limit", res, openDesignProbeStreams)
	}
	if !strings.Contains(res.Note, "concurrent") || !strings.Contains(res.Note, "OK") {
		t.Fatalf("note = %q, want a >=N concurrent OK note", res.Note)
	}
	if res.Tier != "" || res.ModelsEnabled != 1 || res.ModelsTotal != 1 {
		t.Fatalf("tier/models = %q %d/%d, want empty 1/1", res.Tier, res.ModelsEnabled, res.ModelsTotal)
	}
	if hits := atomic.LoadInt32(&chatHits); hits != openDesignProbeStreams {
		t.Fatalf("chat calls = %d, want %d (no tier attempt without a disabled model)", hits, openDesignProbeStreams)
	}
}
