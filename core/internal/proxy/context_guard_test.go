package proxy

// Unit tests for the upstream context-window guard (context_guard.go).
// Pure-function tests: no server, no network.

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestModelContextLimitDeepseek(t *testing.T) {
	// Upstream-enforced truth from the live 400 (2026-09-10): 1000000,
	// not the catalog's rounded 1000000.
	for _, m := range []string{"deepseek-flash", "deepseek-v4-flash", "deepseek-v4-pro", "deepseek-v4-flash-vision-exp"} {
		if got := modelContextLimit(m); got != 1000000 {
			t.Fatalf("modelContextLimit(%q) = %d, want 1000000", m, got)
		}
	}
	// Provider-scoped ids (routing form) resolve to the same limit.
	if got := modelContextLimit("commandcode/deepseek/deepseek-v4-flash"); got != 1000000 {
		t.Fatalf("scoped model limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("muse-spark-1.3-contributor"); got != 1000000 {
		t.Fatalf("muse limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("glm-5.1"); got != 202752 {
		t.Fatalf("glm-5.1 limit = %d, want 202752", got)
	}
	if got := modelContextLimit("glm-5"); got != 202752 {
		t.Fatalf("glm-5 limit = %d, want 202752", got)
	}
	if got := modelContextLimit("mimo-v2.5"); got != 1000000 {
		t.Fatalf("mimo-v2.5 limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("glm-5.3"); got != 1000000 {
		t.Fatalf("glm-5.3 limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("hy4-preview"); got != 1000000 {
		t.Fatalf("hy4-preview limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("kimi-k3"); got != 1000000 {
		t.Fatalf("kimi-k3 limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("gpt-5.6-luna"); got != 1000000 {
		t.Fatalf("gpt-5.6-luna limit = %d, want 1000000", got)
	}
	if got := modelContextLimit("unknown-model-xyz"); got != 0 {
		t.Fatalf("unknown model limit = %d, want 0 (pass through)", got)
	}
}

// buildBigChatHistory returns a chat body with nTurns user/assistant/tool
// turns, each carrying a ~size-char tool result, plus a system prompt.
func buildBigChatHistory(nTurns, size int) []byte {
	msgs := []any{map[string]any{"role": "system", "content": "You are helpful."}}
	big := strings.Repeat("x", size)
	for i := 0; i < nTurns; i++ {
		callID := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			map[string]any{"role": "user", "content": fmt.Sprintf("question %d", i)},
			map[string]any{
				"role": "assistant", "content": nil,
				"reasoning_content": fmt.Sprintf("thinking %d %s", i, strings.Repeat("r", size/10)),
				"tool_calls": []any{map[string]any{
					"id": callID, "type": "function",
					"function": map[string]any{"name": "exec", "arguments": "{}"},
				}},
			},
			map[string]any{"role": "tool", "tool_call_id": callID, "content": big},
		)
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "FINAL QUESTION — must survive"})
	b, _ := json.Marshal(map[string]any{"model": "deepseek-flash", "messages": msgs})
	return b
}

func TestEnforceChatSmallPassthrough(t *testing.T) {
	body := []byte(`{"model":"deepseek-flash","messages":[{"role":"system","content":"sys"},{"role":"user","content":"hi"}]}`)
	nb, trunc, over := enforceChatContextLimit(body, "deepseek-flash")
	if over != nil {
		t.Fatalf("small request must not overflow: %v", over)
	}
	if trunc != nil {
		t.Fatalf("small request must not truncate: %+v", trunc)
	}
	if string(nb) != string(body) {
		t.Fatal("small request body must pass through byte-identical")
	}
}

func TestEnforceChatUnknownModelPassthrough(t *testing.T) {
	body := buildBigChatHistory(200, 50000) // ~2.5M tokens, unknown model
	nb, trunc, over := enforceChatContextLimit(body, "some-future-model")
	if over != nil || trunc != nil {
		t.Fatalf("unknown model must pass through untouched: trunc=%+v over=%v", trunc, over)
	}
	if string(nb) != string(body) {
		t.Fatal("unknown model body must be byte-identical")
	}
}

func TestEnforceChatTruncatesOldestFirst(t *testing.T) {
	body := buildBigChatHistory(100, 50000) // ~1.3M+ tokens > ~1030k budget
	nb, trunc, over := enforceChatContextLimit(body, "deepseek-flash")
	if over != nil {
		t.Fatalf("must truncate, not reject: %v", over)
	}
	if trunc == nil || !trunc.Truncated {
		t.Fatal("expected truncation")
	}
	if trunc.EstAfter > trunc.Budget {
		t.Fatalf("truncated est %d still over budget %d", trunc.EstAfter, trunc.Budget)
	}
	if trunc.DroppedMsgs == 0 {
		t.Fatal("expected dropped messages")
	}
	// Honest accounting: the pre-truncation estimate must be in the same
	// ballpark as body-bytes/4 (guards against unit-token undercounting,
	// which would keep too much and trip the post-verify overflow).
	if bodyEst := len(body) / 4; trunc.EstBefore < bodyEst/2 || trunc.EstBefore > bodyEst*2 {
		t.Fatalf("estBefore %d far from body-bytes/4 %d — accounting leak", trunc.EstBefore, bodyEst)
	}
	var doc map[string]any
	if err := json.Unmarshal(nb, &doc); err != nil {
		t.Fatal(err)
	}
	msgs := doc["messages"].([]any)
	// System prompt preserved first.
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("system prompt must survive, got %v", msgs[0])
	}
	// Truncation note present.
	foundNote := false
	for _, m := range msgs {
		if mm := m.(map[string]any); mm["role"] == "system" {
			if strings.Contains(strAny(mm["content"]), "context guard") {
				foundNote = true
			}
		}
	}
	if !foundNote {
		t.Fatal("truncation note missing")
	}
	// Final user question preserved last.
	if last := msgs[len(msgs)-1].(map[string]any); strAny(last["content"]) != "FINAL QUESTION — must survive" {
		t.Fatalf("newest turn must survive, got %v", last)
	}
	// Oldest questions gone, newer ones kept (oldest-first eviction). The very
	// first one is the user's task and stays.
	joined, _ := json.Marshal(msgs)
	if !strings.Contains(string(joined), `"question 0"`) || strings.Contains(string(joined), `"question 1"`) {
		t.Fatal("the task must stay and the oldest turns after it be dropped first")
	}
	// Tool-flow integrity: the stitched history must already satisfy the
	// sanitizer (no re-repairs needed) — i.e. truncation never split a
	// tool turn.
	if _, changed := sanitizeChatBody(nb, "deepseek-flash"); changed {
		t.Fatal("truncated history must keep tool-call integrity (sanitizer should be a no-op)")
	}
	t.Logf("est %d->%d (budget %d), dropped %d msgs in %d turns, kept %d msgs",
		trunc.EstBefore, trunc.EstAfter, trunc.Budget, trunc.DroppedMsgs, trunc.DroppedUnits, trunc.KeptMsgs)
}

func TestEnforceChatReasoningPreservedInKeptTurns(t *testing.T) {
	body := buildBigChatHistory(100, 50000)
	nb, trunc, _ := enforceChatContextLimit(body, "deepseek-flash")
	if trunc == nil {
		t.Fatal("expected truncation")
	}
	var doc map[string]any
	_ = json.Unmarshal(nb, &doc)
	msgs := doc["messages"].([]any)
	keptReasoning := 0
	for _, m := range msgs {
		if mm := m.(map[string]any); strAny(mm["role"]) == "assistant" {
			if strAny(mm["reasoning_content"]) != "" {
				keptReasoning++
			}
		}
	}
	if keptReasoning == 0 {
		t.Fatal("kept tool turns must retain their reasoning_content (stripping 400s the next turn)")
	}
}

func TestEnforceChatSingleHugeMessageOverflows(t *testing.T) {
	huge := strings.Repeat("z", 6<<20) // ~1.5M tokens in one message
	body, _ := json.Marshal(map[string]any{
		"model": "deepseek-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": "sys"},
			map[string]any{"role": "user", "content": huge},
		},
	})
	_, trunc, over := enforceChatContextLimit(body, "deepseek-flash")
	if over == nil {
		t.Fatalf("single unsalvageable turn must overflow (trunc=%+v)", trunc)
	}
	if !over.SingleTurn {
		t.Fatal("must be flagged as a single-turn overflow")
	}
	msg := over.guidance(0)
	for _, want := range []string{"deepseek-flash", "/compact", "tool output", "reasoning"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("guidance must mention %q: %s", want, msg)
		}
	}
}

func TestWriteContextOverflowShape(t *testing.T) {
	over := &contextOverflow{Model: "deepseek-flash", Estimated: 1722542, Limit: 1000000, Budget: 1030144, SingleTurn: true}
	w := httptest.NewRecorder()
	writeContextOverflow(w, "/v1/chat/completions", "deepseek-flash", over)
	if w.Code != 400 {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	errObj := doc["error"].(map[string]any)
	if errObj["code"] != "context_length_exceeded" {
		t.Fatalf("code = %v, want context_length_exceeded", errObj["code"])
	}
	if !strings.Contains(strAny(errObj["message"]), "/compact") {
		t.Fatalf("message must carry recovery guidance: %v", errObj["message"])
	}
}

// buildBigResponsesInput returns a responses body with nTurns tool turns
// (reasoning + function_call + output each) plus user messages.
func buildBigResponsesInput(nTurns, size int) []byte {
	input := []any{map[string]any{"role": "system", "content": "sys"}}
	big := strings.Repeat("y", size)
	for i := 0; i < nTurns; i++ {
		callID := fmt.Sprintf("call_%d", i)
		input = append(input,
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("q%d", i)}}},
			map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "think " + strings.Repeat("r", size/10)}}},
			map[string]any{"type": "function_call", "call_id": callID, "name": "exec", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": callID, "output": big},
		)
	}
	input = append(input, map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "FINAL"}}})
	b, _ := json.Marshal(map[string]any{"model": "muse-spark-1.3-contributor", "input": input})
	return b
}

func TestEnforceResponsesTruncatesWithIntegrity(t *testing.T) {
	body := buildBigResponsesInput(100, 50000)
	nb, trunc, over := enforceResponsesContextLimit(body, "muse-spark-1.3-contributor")
	if over != nil {
		t.Fatalf("must truncate, not reject: %v", over)
	}
	if trunc == nil || !trunc.Truncated {
		t.Fatal("expected truncation")
	}
	if trunc.EstAfter > trunc.Budget {
		t.Fatalf("truncated est %d still over budget %d", trunc.EstAfter, trunc.Budget)
	}
	// Honest accounting (see chat test): estimate must track body size.
	if bodyEst := len(body) / 4; trunc.EstBefore < bodyEst/2 || trunc.EstBefore > bodyEst*2 {
		t.Fatalf("estBefore %d far from body-bytes/4 %d — accounting leak", trunc.EstBefore, bodyEst)
	}
	var doc map[string]any
	_ = json.Unmarshal(nb, &doc)
	items := doc["input"].([]any)
	// Every kept output must still have its call (never split a tool turn).
	calls := map[string]bool{}
	for _, it := range items {
		if mm := it.(map[string]any); strAny(mm["type"]) == "function_call" {
			calls[strAny(mm["call_id"])] = true
		}
	}
	for _, it := range items {
		if mm := it.(map[string]any); strAny(mm["type"]) == "function_call_output" {
			if !calls[strAny(mm["call_id"])] {
				t.Fatalf("output %q kept without its call — tool turn was split", strAny(mm["call_id"]))
			}
		}
	}
	// Newest user message survives.
	last := items[len(items)-1].(map[string]any)
	raw, _ := json.Marshal(last)
	if !strings.Contains(string(raw), "FINAL") {
		t.Fatalf("newest turn must survive: %s", string(raw))
	}
}

func TestEnforceResponsesSmallPassthrough(t *testing.T) {
	body := []byte(`{"model":"muse-spark-1.3-contributor","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)
	nb, trunc, over := enforceResponsesContextLimit(body, "muse-spark-1.3-contributor")
	if over != nil || trunc != nil || string(nb) != string(body) {
		t.Fatalf("small responses request must pass through: trunc=%+v over=%v", trunc, over)
	}
}

func TestEstimateRoughlyCharsDiv4(t *testing.T) {
	s := strings.Repeat("a", 4000)
	if got := estimateJSONTokens(s); got < 900 || got > 1200 {
		t.Fatalf("estimate(%d chars) = %d, want ~1000", len(s), got)
	}
}
