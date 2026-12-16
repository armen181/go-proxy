package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// openDesignEffortErrBody is the verbatim 400 body an Open-Design backend
// returns for a reasoning-effort value the model does not know (captured live
// 2026-10-14 for glm-5.3-flash; the accepted set is enumerated in the message).
const openDesignEffortErrBody = `{"error":{"message":"[code=invalid_request_error] ` +
	`reasoning effort is unsupported for glm-5.3-flash; use one of low, high, max",` +
	`"type":"invalid_request_error","code":"invalid_request_error"}}`

// TestParseOpenDesignAllowedEfforts covers reading the accepted effort set out
// of the rejection message (the backend's own enumeration is authoritative).
func TestParseOpenDesignAllowedEfforts(t *testing.T) {
	allowed, ok := parseOpenDesignAllowedEfforts([]byte(openDesignEffortErrBody))
	if !ok {
		t.Fatal("verbatim rejection body did not parse")
	}
	if len(allowed) != 3 || allowed[0] != "low" || allowed[1] != "high" || allowed[2] != "max" {
		t.Fatalf("allowed = %v, want [low high max]", allowed)
	}
	if _, ok := parseOpenDesignAllowedEfforts([]byte(`{"error":{"message":"something else"}}`)); ok {
		t.Fatal("unrelated error body parsed as an effort rejection")
	}
	if _, ok := parseOpenDesignAllowedEfforts([]byte(`not json`)); ok {
		t.Fatal("garbage body parsed as an effort rejection")
	}
}

// TestRepairOpenDesignReasoningEffort covers the reactive rewrite: alias the
// client's top tier (xhigh) onto the backend's name for it (max) when the
// accepted set allows it, otherwise drop the field entirely (medium has no
// backend equivalent; the default still produces reasoning — verified live).
func TestRepairOpenDesignReasoningEffort(t *testing.T) {
	errBody := []byte(openDesignEffortErrBody)

	// xhigh -> max (alias), all other fields preserved.
	body := []byte(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"xhigh","stream":true}`)
	nb, action, ok := repairOpenDesignReasoningEffort(body, errBody)
	if !ok {
		t.Fatal("xhigh repair failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(nb, &doc); err != nil {
		t.Fatalf("repaired decode: %v", err)
	}
	if doc["reasoning_effort"] != "max" {
		t.Fatalf("reasoning_effort = %v, want max", doc["reasoning_effort"])
	}
	if doc["stream"] != true || doc["model"] != "glm-5.3-flash" {
		t.Fatalf("repair dropped fields: %v", doc)
	}
	if !strings.Contains(action, "xhigh") || !strings.Contains(action, "max") {
		t.Fatalf("action = %q, want xhigh->max detail", action)
	}

	// medium (no backend equivalent) -> field dropped.
	body = []byte(`{"model":"glm-5.3-flash","reasoning_effort":"medium","messages":[]}`)
	nb, action, ok = repairOpenDesignReasoningEffort(body, errBody)
	if !ok {
		t.Fatal("medium repair failed")
	}
	doc = nil
	if err := json.Unmarshal(nb, &doc); err != nil {
		t.Fatalf("repaired decode: %v", err)
	}
	if _, has := doc["reasoning_effort"]; has {
		t.Fatalf("reasoning_effort survived: %v", doc)
	}
	if !strings.Contains(action, "medium") {
		t.Fatalf("action = %q, want medium detail", action)
	}

	// Already-accepted value: nothing to repair.
	if _, _, ok := repairOpenDesignReasoningEffort([]byte(`{"reasoning_effort":"high"}`), errBody); ok {
		t.Fatal("accepted effort was repaired")
	}
	// No effort at all: nothing to repair.
	if _, _, ok := repairOpenDesignReasoningEffort([]byte(`{"model":"m"}`), errBody); ok {
		t.Fatal("effortless body was repaired")
	}
	// Unparseable rejection: no repair.
	if _, _, ok := repairOpenDesignReasoningEffort([]byte(`{"reasoning_effort":"xhigh"}`), []byte(`garbage`)); ok {
		t.Fatal("garbage rejection accepted")
	}
}

// TestNormalizeOpenDesignReasoningEffort covers the proactive table for models
// whose accepted set is already known (avoids the failed round-trip).
func TestNormalizeOpenDesignReasoningEffort(t *testing.T) {
	// glm-5.3-flash is known: xhigh aliases to max before forwarding.
	nb, action := normalizeOpenDesignReasoningEffort("glm-5.3-flash", []byte(`{"reasoning_effort":"xhigh"}`))
	if action == "" {
		t.Fatal("xhigh for glm-5.3-flash was not normalized")
	}
	var doc map[string]any
	if err := json.Unmarshal(nb, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if doc["reasoning_effort"] != "max" {
		t.Fatalf("reasoning_effort = %v, want max", doc["reasoning_effort"])
	}

	// medium is unsupported upstream: dropped proactively too.
	nb, action = normalizeOpenDesignReasoningEffort("glm-5.3-flash", []byte(`{"reasoning_effort":"medium"}`))
	if action == "" {
		t.Fatal("medium for glm-5.3-flash was not normalized")
	}
	doc = nil
	_ = json.Unmarshal(nb, &doc)
	if _, has := doc["reasoning_effort"]; has {
		t.Fatalf("medium survived: %v", doc)
	}

	// Accepted values and unknown models pass through untouched.
	if _, action := normalizeOpenDesignReasoningEffort("glm-5.3-flash", []byte(`{"reasoning_effort":"high"}`)); action != "" {
		t.Fatalf("high was rewritten (%s)", action)
	}
	if _, action := normalizeOpenDesignReasoningEffort("mimo-v2.6-pro", []byte(`{"reasoning_effort":"xhigh"}`)); action != "" {
		t.Fatalf("unknown model was rewritten (%s)", action)
	}
}

// odEffortMock is a fake Open-Design upstream that rejects unsupported
// reasoning efforts with the verbatim backend error and otherwise answers with
// a tiny chat completion. It records every request body it saw.
type odEffortMock struct {
	mu    sync.Mutex
	bodys []map[string]any
}

func (m *odEffortMock) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		m.mu.Lock()
		m.bodys = append(m.bodys, doc)
		m.mu.Unlock()
		eff, _ := doc["reasoning_effort"].(string)
		switch eff {
		case "", "low", "high", "max": // accepted (or absent)
		default:
			model, _ := doc["model"].(string)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"[code=invalid_request_error] reasoning effort is unsupported for ` +
				model + `; use one of low, high, max","type":"invalid_request_error","code":"invalid_request_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-od","object":"chat.completion","model":"glm-5.3-flash",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"od-ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	})
	return mux
}

func (m *odEffortMock) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.bodys)
}

func (m *odEffortMock) lastBody() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.bodys) == 0 {
		return nil
	}
	return m.bodys[len(m.bodys)-1]
}

// TestOpenDesignReasoningEffortEndToEnd drives the provider-scoped inference
// path against a mock backend that enforces low|high|max:
//
//   - known model + xhigh → aliased proactively (1 upstream call, sends max);
//   - known model + medium → dropped proactively (1 upstream call, no effort);
//   - unknown model + xhigh → repaired reactively (400 then 1 retry, sends max);
//   - unknown model + medium → repaired reactively (400 then 1 retry, no effort).
func TestOpenDesignReasoningEffortEndToEnd(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		effort     string
		wantCalls  int
		wantEffort string // "" means the field must be absent from the last call
	}{
		{"known alias proactive", "glm-5.3-flash", "xhigh", 1, "max"},
		{"known drop proactive", "glm-5.3-flash", "medium", 1, ""},
		{"unknown alias reactive", "mimo-v2.6-pro", "xhigh", 2, "max"},
		{"unknown drop reactive", "mimo-v2.6-pro", "medium", 2, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			od := &odEffortMock{}
			odSrv := httptest.NewServer(od.handler())
			defer odSrv.Close()

			reg := accounts.NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
			reg.AddKnown("od1", "sk-amr-account", true, config.ProviderOpenDesign)
			rtr := router.New()
			rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
			live := config.NewLiveConfig(config.New())
			s := New(Options{
				Accounts:   reg,
				Router:     rtr,
				OpenDesign: upstream.NewOpenDesignClientWithClient(odSrv.URL+"/v1", "", &http.Client{}),
				Live:       live.Get,
			})
			ts := httptest.NewServer(s.Handler())
			defer ts.Close()

			reqBody := `{"model":"` + tc.model + `","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"` + tc.effort + `"}`
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/open-design/v1/chat/completions", strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d body = %s", resp.StatusCode, body)
			}
			if !strings.Contains(string(body), "od-ok") {
				t.Fatalf("body = %s", body)
			}
			if got := od.calls(); got != tc.wantCalls {
				t.Fatalf("upstream calls = %d, want %d", got, tc.wantCalls)
			}
			last := od.lastBody()
			if tc.wantEffort == "" {
				if _, has := last["reasoning_effort"]; has {
					t.Fatalf("last upstream body still carries reasoning_effort: %v", last)
				}
			} else if last["reasoning_effort"] != tc.wantEffort {
				t.Fatalf("last upstream reasoning_effort = %v, want %q", last["reasoning_effort"], tc.wantEffort)
			}
		})
	}
}
