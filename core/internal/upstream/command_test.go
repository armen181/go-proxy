package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const commandCreditsOK = `{
  "credits": {
    "belowThreshold": false, "creditThreshold": 0,
    "monthlyCredits": 67.5, "purchasedCredits": 0, "freeCredits": 0
  },
  "windowLimits": {
    "limited": true, "exceeded": null,
    "fiveHour": {"used": 2.48, "cap": 14, "exceeded": false, "resetAt": 1786965931514},
    "weekly": {"used": 2.48, "cap": 35, "exceeded": false, "resetAt": 1787552731514}
  }
}`

// commandSummaryOK: 2.5 spent → monthly percent = 2.5/(2.5+67.5) = 3.57%.
const commandSummaryOK = `{"totalCost": 2.5}`

func TestCommandUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/alpha/billing/credits":
			if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
				t.Fatalf("auth = %q", got)
			}
			_, _ = w.Write([]byte(commandCreditsOK))
		case "/alpha/usage/summary":
			_, _ = w.Write([]byte(commandSummaryOK))
		default:
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	u, err := c.Usage(context.Background(), "sk-test")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if u.Rolling.Percent < 17.7 || u.Rolling.Percent > 17.8 {
		t.Fatalf("rolling percent = %v (want ~17.71)", u.Rolling.Percent)
	}
	if u.Rolling.Status != "ok" {
		t.Fatalf("rolling status = %q", u.Rolling.Status)
	}
	if u.Weekly.Percent < 7.0 || u.Weekly.Percent > 7.1 {
		t.Fatalf("weekly percent = %v (want ~7.09)", u.Weekly.Percent)
	}
	// Monthly = spent/(spent+remaining) = 2.5/70 = 3.57%.
	if u.Monthly.Status != "ok" || u.Monthly.Percent < 3.5 || u.Monthly.Percent > 3.6 {
		t.Fatalf("monthly = %+v (want ok ~3.57)", u.Monthly)
	}
	// Allowances from the live caps.
	if u.Rolling.Allowance != 14 || u.Weekly.Allowance != 35 {
		t.Fatalf("allowances wrong: rolling=%v weekly=%v", u.Rolling.Allowance, u.Weekly.Allowance)
	}
	if u.Monthly.Allowance < 69.9 || u.Monthly.Allowance > 70.1 {
		t.Fatalf("monthly allowance = %v (want ~70)", u.Monthly.Allowance)
	}
	if u.Rolling.ResetsAt.IsZero() {
		t.Fatalf("rolling resetsAt missing")
	}
}

func TestCommandUsageExhausted(t *testing.T) {
	body := `{"credits":{"belowThreshold":true,"monthlyCredits":0,"purchasedCredits":0,"freeCredits":0},
	  "windowLimits":{"limited":true,"fiveHour":{"used":14,"cap":14,"exceeded":true,"resetAt":1786965931514},
	  "weekly":{"used":10,"cap":35,"exceeded":false,"resetAt":1787552731514}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	u, err := c.Usage(context.Background(), "k")
	if err != nil {
		t.Fatalf("Usage: %v", err)
	}
	if u.Rolling.Status != "rate-limited" || u.Rolling.Percent < 100 {
		t.Fatalf("rolling should be hard-limited: %+v", u.Rolling)
	}
	if u.Monthly.Status != "rate-limited" || u.Monthly.Percent < 100 {
		t.Fatalf("monthly should be hard-limited (belowThreshold): %+v", u.Monthly)
	}
}

func TestCommandUsageUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"AuthError","message":"UNAUTHORIZED"}}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	_, err := c.Usage(context.Background(), "bad")
	if err == nil {
		t.Fatal("expected error")
	}
	ue, ok := err.(*Error)
	if !ok || !ue.IsAuthError() {
		t.Fatalf("expected AuthError, got %T %v", err, err)
	}
}

func TestConvertOpenAIRequest(t *testing.T) {
	body := []byte(`{
	  "model": "deepseek/deepseek-v4-flash",
	  "messages": [
	    {"role": "system", "content": "Be helpful"},
	    {"role": "user", "content": "Add 2 and 3"},
	    {"role": "assistant", "content": null, "tool_calls": [
	      {"id": "call_1", "type": "function", "function": {"name": "calc", "arguments": "{\"a\":2,\"b\":3}"}}
	    ]},
	    {"role": "tool", "tool_call_id": "call_1", "content": "5"}
	  ],
	  "tools": [{"type": "function", "function": {"name": "calc", "description": "add", "parameters": {"type": "object", "properties": {"a": {"type": "number"}}}}}],
	  "max_tokens": 100,
	  "stream": true
	}`)

	gatewayBytes, threadID, err := ConvertOpenAIRequest(body)
	if err != nil {
		t.Fatalf("ConvertOpenAIRequest: %v", err)
	}
	if !isUUIDv4(threadID) {
		t.Fatalf("threadID not a UUID v4: %q", threadID)
	}

	var gb struct {
		Config         map[string]any `json:"config"`
		Memory         any            `json:"memory"`
		PermissionMode string         `json:"permissionMode"`
		ThreadID       string         `json:"threadId"`
		Mode           string         `json:"mode"`
		Params         struct {
			Model     string `json:"model"`
			MaxTokens int    `json:"max_tokens"`
			Stream    bool   `json:"stream"`
			Messages  []struct {
				Role    string `json:"role"`
				Content []struct {
					Type       string          `json:"type"`
					Text       string          `json:"text"`
					ToolCallID string          `json:"toolCallId"`
					ToolName   string          `json:"toolName"`
					Input      json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Name        string          `json:"name"`
				InputSchema json.RawMessage `json:"input_schema"`
			} `json:"tools"`
		} `json:"params"`
	}
	if err := json.Unmarshal(gatewayBytes, &gb); err != nil {
		t.Fatalf("unmarshal gateway body: %v", err)
	}
	if gb.Mode != "agent" || gb.PermissionMode != "default" {
		t.Fatalf("mode/permission = %q/%q", gb.Mode, gb.PermissionMode)
	}
	if gb.Params.Model != "deepseek/deepseek-v4-flash" || gb.Params.MaxTokens != 100 || !gb.Params.Stream {
		t.Fatalf("params = %+v", gb.Params)
	}
	if len(gb.Params.Messages) != 4 {
		t.Fatalf("messages = %d (want 4)", len(gb.Params.Messages))
	}
	// system becomes a standalone user message carrying the system text
	if gb.Params.Messages[0].Role != "user" ||
		gb.Params.Messages[0].Content[0].Text != "Be helpful" {
		t.Fatalf("system not converted: %+v", gb.Params.Messages[0])
	}
	// assistant tool-call parsed as object
	assistant := gb.Params.Messages[2]
	if assistant.Role != "assistant" || len(assistant.Content) != 1 ||
		assistant.Content[0].Type != "tool-call" || assistant.Content[0].ToolName != "calc" {
		t.Fatalf("assistant msg = %+v", assistant)
	}
	var input map[string]any
	if err := json.Unmarshal(assistant.Content[0].Input, &input); err != nil || input["a"] != float64(2) {
		t.Fatalf("tool input = %s", assistant.Content[0].Input)
	}
	// tool result
	if gb.Params.Messages[3].Role != "tool" {
		t.Fatalf("tool msg = %+v", gb.Params.Messages[3])
	}
	// tools converted
	if len(gb.Params.Tools) != 1 || gb.Params.Tools[0].Name != "calc" {
		t.Fatalf("tools = %+v", gb.Params.Tools)
	}
}

func TestStableThreadID(t *testing.T) {
	bodyA := []byte(`{"model":"m1","messages":[{"role":"system","content":"s"},{"role":"user","content":"hello"}]}`)
	bodyB := []byte(`{"model":"m1","messages":[{"role":"system","content":"s"},{"role":"user","content":"hello"}]}`)
	bodyC := []byte(`{"model":"m2","messages":[{"role":"system","content":"s"},{"role":"user","content":"hello"}]}`)

	idA1, err := StableThreadID(bodyA)
	if err != nil {
		t.Fatalf("StableThreadID: %v", err)
	}
	idA2, _ := StableThreadID(bodyB)
	idB, _ := StableThreadID(bodyC)
	if idA1 != idA2 {
		t.Fatalf("same conversation → different ids: %q vs %q", idA1, idA2)
	}
	if idA1 == idB {
		t.Fatalf("different conversations → same id %q", idA1)
	}
	if !isUUIDv4(idA1) {
		t.Fatalf("not a UUID v4: %q", idA1)
	}
}

func isUUIDv4(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) != 5 {
		return false
	}
	if len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
		return false
	}
	return parts[2][0] == '4' // version 4
}

func TestCommandStreamConverter(t *testing.T) {
	conv := &CommandStreamConverter{}
	ndjson := "" +
		`{"type":"start"}` + "\n" +
		`{"type":"text-delta","text":"Hello"}` + "\n" +
		`{"type":"reasoning-delta","text":"thinking"}` + "\n" +
		`{"type":"tool-call","toolCallId":"call_1","toolName":"calc","input":{"a":2}}` + "\n" +
		`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":10,"outputTokens":5,"inputTokenDetails":{"cacheReadTokens":7}}}` + "\n"
	events := conv.Feed([]byte(ndjson))
	events = append(events, conv.Finish()...)

	if len(events) == 0 {
		t.Fatal("no events")
	}
	// find the text chunk
	foundText, foundTool, foundFinish := false, false, false
	for _, ev := range events {
		choices, _ := ev["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		if c, ok := delta["content"].(string); ok && c == "Hello" {
			foundText = true
		}
		if rc, ok := delta["reasoning_content"].(string); ok && rc == "thinking" {
			foundText = true
		}
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
			fn, _ := tcs[0].(map[string]any)["function"].(map[string]any)
			if fn["name"] == "calc" {
				foundTool = true
			}
		}
		if fr, ok := choices[0].(map[string]any)["finish_reason"].(string); ok && fr != "" {
			foundFinish = true
			usage, _ := ev["usage"].(map[string]any)
			if usage["prompt_tokens"] != 10 || usage["completion_tokens"] != 5 ||
				usage["total_tokens"] != 15 {
				t.Fatalf("usage = %+v", usage)
			}
			details, _ := usage["prompt_tokens_details"].(map[string]any)
			if details["cached_tokens"] != 7 {
				t.Fatalf("cache detail = %+v", details)
			}
			if !foundText {
				t.Fatalf("usage checked but text-delta never seen")
			}
		}
	}
	if !foundText || !foundTool || !foundFinish {
		t.Fatalf("missing events (text=%v tool=%v finish=%v): %+v", foundText, foundTool, foundFinish, events)
	}
}

func TestCommandStreamConverterMissingFinish(t *testing.T) {
	conv := &CommandStreamConverter{}
	events := conv.Feed([]byte(`{"type":"text-delta","text":"x"}` + "\n"))
	events = append(events, conv.Finish()...)
	last := events[len(events)-1]
	choices, _ := last["choices"].([]any)
	if len(choices) == 0 {
		t.Fatalf("no finish chunk: %+v", last)
	}
	if fr, _ := choices[0].(map[string]any)["finish_reason"].(string); fr != "stop" {
		t.Fatalf("finish_reason = %q", fr)
	}
}

func TestParseCommandError(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}}
	e := ParseCommandError(resp, []byte(`{"error":{"message":"You have insufficient credits..."}}`))
	if !e.IsUsageLimit() {
		t.Fatalf("insufficient credits should be usage limit: %+v", e)
	}
	resp2 := &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}}
	e2 := ParseCommandError(resp2, []byte(`{"error":{"message":"UNAUTHORIZED"}}`))
	if !e2.IsAuthError() {
		t.Fatalf("401 should be auth error: %+v", e2)
	}
	resp3 := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
	e3 := ParseCommandError(resp3, []byte(`{"error":{"message":"rate limited"}}`))
	if !e3.IsUsageLimit() {
		t.Fatalf("429 should be usage limit: %+v", e3)
	}

	// Explicit-precedence guards: a stray "credits" mention must not force a
	// usage-limit classification on statuses that are not quota reports.
	resp500 := &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}}
	if got := ParseCommandError(resp500, []byte(`{"error":{"message":"internal error, credits service down"}}`)); got.IsUsageLimit() {
		t.Fatalf("500 mentioning credits must not classify as usage limit: %+v", got)
	}
	resp500b := &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}}
	if got := ParseCommandError(resp500b, []byte(`{"error":{"message":"You have insufficient credits..."}}`)); got.IsUsageLimit() {
		t.Fatalf("insufficient credits on 500 must not trigger failover: %+v", got)
	}
	// 402 + insufficient credits → usage limit.
	resp402 := &http.Response{StatusCode: http.StatusPaymentRequired, Header: http.Header{}}
	if got := ParseCommandError(resp402, []byte(`{"error":{"message":"insufficient credits"}}`)); !got.IsUsageLimit() {
		t.Fatalf("402 insufficient credits should be usage limit: %+v", got)
	}

	// Raw is capped to a display snippet.
	big := make([]byte, rawCap+1024)
	for i := range big {
		big[i] = 'x'
	}
	eRaw := ParseCommandError(resp, big)
	if len(eRaw.Raw) != rawCap {
		t.Fatalf("Raw length = %d, want capped %d", len(eRaw.Raw), rawCap)
	}
}

// TestRetryAfterHTTPDate: the HTTP-date form of Retry-After is parsed into
// seconds (some gateways send a date instead of an integer).
func TestRetryAfterHTTPDate(t *testing.T) {
	future := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{future}}}
	e := ParseCommandError(resp, []byte(`{"error":{"message":"rate limited"}}`))
	if e.RetryAfterSecs < 80 || e.RetryAfterSecs > 95 {
		t.Fatalf("RetryAfterSecs = %d, want ~90 (from HTTP-date)", e.RetryAfterSecs)
	}
	// A date in the past yields 0 (never negative).
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	resp2 := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{past}}}
	if got := ParseCommandError(resp2, []byte(`{}`)); got.RetryAfterSecs != 0 {
		t.Fatalf("past date RetryAfterSecs = %d, want 0", got.RetryAfterSecs)
	}
	// Garbage yields 0.
	resp3 := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": []string{"not-a-date"}}}
	if got := ParseCommandError(resp3, []byte(`{}`)); got.RetryAfterSecs != 0 {
		t.Fatalf("garbage RetryAfterSecs = %d, want 0", got.RetryAfterSecs)
	}
}

func TestCommandModelsProbe(t *testing.T) {
	var mu struct {
		sync bool
	}
	_ = mu
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/alpha/generate" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		var gb struct {
			Params struct {
				Model string `json:"model"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&gb)
		switch gb.Params.Model {
		case "deepseek/deepseek-v4-flash":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"start"}` + "\n" + `{"type":"finish","finishReason":"end_turn"}` + "\n"))
		case "gpt-5.6-terra":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"MODEL_NOT_IN_PLAN"}}`))
		default:
			// All other catalog slugs: plan-gated → 403.
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"Model/provider not recognized"}}`))
		}
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	models, err := c.ModelsForce(context.Background(), "k")
	if err != nil {
		t.Fatalf("ModelsForce: %v", err)
	}
	if len(models) != 1 || models[0].ID != "deepseek/deepseek-v4-flash" {
		t.Fatalf("models = %+v (want only the flash model)", models)
	}
}

func TestMapModelToSlug(t *testing.T) {
	c := NewCommandClient("")
	cases := map[string]string{
		"deepseek-v4-flash": "deepseek/deepseek-v4-flash",
		"mimo-v2.5":         "xiaomi/mimo-v2.5",
		"gpt-5.6-luna":      "gpt-5.6-luna", // already a bare slug — no rewrite
		"glm-5.2":           "zai/glm-5.2",
		"hy3":               "tencent/hy3",
		"unknown-model":     "unknown-model",
	}
	for in, want := range cases {
		if got := c.MapModelToSlug(in); got != want {
			t.Errorf("MapModelToSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestConvertToolResultIncludesToolName guards the live-gateway requirement
// that tool-result parts always carry a toolName field (even empty): the
// gateway rejects tool-result parts where the field is absent entirely.
func TestConvertToolResultIncludesToolName(t *testing.T) {
	body := []byte(`{"model":"deepseek-v4-flash","messages":[
	  {"role":"user","content":"use calc"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"calc","arguments":"{\"a\":2}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"5"}
	],"stream":true}`)
	out, _, err := ConvertOpenAIRequest(body)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	s := string(out)
	// The tool-result part must include the toolName key even when empty.
	if !strings.Contains(s, `"toolName":`) {
		t.Fatalf("tool-result part missing toolName key: %s", s)
	}
	// And the role tool + tool-result part must be present.
	if !strings.Contains(s, `"role":"tool"`) || !strings.Contains(s, `"type":"tool-result"`) {
		t.Fatalf("tool result not emitted: %s", s)
	}
}
