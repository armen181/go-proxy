package proxy

// Unit tests for the responses ⇄ chat translation used by Codex-facing
// chat-only models (e.g. glm-5.3-flash). Pure-function tests: no server.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestResponsesToChatCodexShape(t *testing.T) {
	body := []byte(`{
		"model": "glm-5.3-flash",
		"instructions": "You are helpful.",
		"input": [
			{"role": "user", "content": [{"type": "input_text", "text": "hi"}]},
			{"type": "function_call", "call_id": "c1", "name": "sh", "arguments": "{\"cmd\":\"ls\"}"},
			{"type": "function_call_output", "call_id": "c1", "output": "ok"}
		],
		"tools": [{"type": "function", "name": "sh", "description": "run", "parameters": {"type": "object"}}],
		"tool_choice": {"type": "function", "name": "sh"},
		"reasoning": {"effort": "high"},
		"store": false,
		"client_metadata": {"root_turn_id": "abc"},
		"max_output_tokens": 100,
		"stream": true
	}`)
	out, ok := responsesToChat(body)
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	msgs, ok := doc["messages"].([]any)
	if !ok || len(msgs) != 4 {
		t.Fatalf("messages = %v", doc["messages"])
	}
	if m0 := msgs[0].(map[string]any); m0["role"] != "system" {
		t.Fatalf("first message should be system, got %v", m0)
	}
	tools := doc["tools"].([]any)
	t0 := tools[0].(map[string]any)
	if _, hasFn := t0["function"]; !hasFn {
		t.Fatalf("tool not converted to chat shape: %v", t0)
	}
	tc := doc["tool_choice"].(map[string]any)
	if _, hasFn := tc["function"]; !hasFn {
		t.Fatalf("tool_choice not converted: %v", tc)
	}
	if _, dropped := doc["reasoning"]; dropped {
		t.Fatal("reasoning key should be dropped")
	}
	if _, dropped := doc["store"]; dropped {
		t.Fatal("store key should be dropped")
	}
	if _, dropped := doc["client_metadata"]; dropped {
		t.Fatal("client_metadata key should be dropped")
	}
	if doc["max_tokens"] != float64(100) {
		t.Fatalf("max_tokens not mapped: %v", doc["max_tokens"])
	}
}

func TestResponsesToChatStringInput(t *testing.T) {
	out, ok := responsesToChat([]byte(`{"model":"m","input":"hello"}`))
	if !ok {
		t.Fatal("responsesToChat failed on string input")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	msgs := doc["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
		t.Fatalf("unexpected messages: %v", doc["messages"])
	}
}

func TestChatCompletionToResponses(t *testing.T) {
	raw := []byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"glm-5.3-flash",
		"choices":[{"index":0,"message":{"role":"assistant","content":"Hello","tool_calls":[{"id":"c1","type":"function","function":{"name":"sh","arguments":"{}"}}]},"finish_reason":"tool_calls"}],
		"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
	b, tokens, ok := chatCompletionToResponses(raw, "glm-5.3-flash")
	if !ok {
		t.Fatal("conversion failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	if doc["object"] != "response" || doc["status"] != "completed" {
		t.Fatalf("bad envelope: %v", doc)
	}
	out := doc["output"].([]any)
	if len(out) != 2 {
		t.Fatalf("expected message+function_call, got %d items", len(out))
	}
	if tokens.Input != 10 || tokens.Output != 5 || tokens.Total != 15 {
		t.Fatalf("bad tokens: %+v", tokens)
	}
	u := doc["usage"].(map[string]any)
	if u["input_tokens"] != float64(10) || u["output_tokens"] != float64(5) {
		t.Fatalf("bad usage mapping: %v", u)
	}
}

func TestChatCompletionToResponsesLength(t *testing.T) {
	raw := []byte(`{"choices":[{"message":{"role":"assistant","content":"x"},"finish_reason":"length"}]}`)
	b, _, ok := chatCompletionToResponses(raw, "m")
	if !ok {
		t.Fatal("conversion failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	if doc["status"] != "incomplete" {
		t.Fatalf("expected incomplete, got %v", doc["status"])
	}
}

func TestTranslateChatStreamToResponses(t *testing.T) {
	upstream := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\" world\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4,\"total_tokens\":16}}\n\n" +
		"data: [DONE]\n\n"
	var dst bytes.Buffer
	tokens := translateChatStreamToResponses(&dst, strings.NewReader(upstream), "glm-5.3-flash")
	s := dst.String()
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		`"delta":"Hello"`,
		`"delta":" world"`,
		"event: response.output_text.done",
		`"text":"Hello world"`,
		"event: response.completed",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("stream missing %q\nfull:\n%s", want, s)
		}
	}
	if tokens.Input != 12 || tokens.Output != 4 || tokens.Total != 16 {
		t.Fatalf("bad stream tokens: %+v", tokens)
	}
}

func TestTranslateChatStreamToolCall(t *testing.T) {
	upstream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"sh\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"cmd\\\":1}\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	var dst bytes.Buffer
	translateChatStreamToResponses(&dst, strings.NewReader(upstream), "glm-5.3-flash")
	s := dst.String()
	for _, want := range []string{
		"event: response.output_item.added",
		"event: response.function_call_arguments.delta",
		"event: response.output_item.done",
		`"name":"sh"`,
		"event: response.completed",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("stream missing %q\nfull:\n%s", want, s)
		}
	}
}

func TestChatCompletionToResponsesRejectsGarbage(t *testing.T) {
	if _, _, ok := chatCompletionToResponses([]byte(`{"error":1}`), "m"); ok {
		t.Fatal("should reject non-chat body")
	}
	if _, _, ok := chatCompletionToResponses([]byte(`not json`), "m"); ok {
		t.Fatal("should reject invalid json")
	}
}

func TestTranslateChatStreamLeadingReasoning(t *testing.T) {
	// A reasoning_content delta arriving before any content delta must open
	// a reasoning item (never fold into the message text): thinking-mode
	// history round-trips via the reasoning item, otherwise the next turn
	// 400s with "reasoning_content must be passed back".
	upstream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"think\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	var dst bytes.Buffer
	translateChatStreamToResponses(&dst, strings.NewReader(upstream), "m")
	s := dst.String()
	addedAt := strings.Index(s, "response.output_item.added")
	firstReasoningDelta := strings.Index(s, "response.reasoning_summary_text.delta")
	if addedAt < 0 || firstReasoningDelta < 0 || addedAt > firstReasoningDelta {
		t.Fatalf("reasoning preamble must precede first reasoning delta:\n%s", s)
	}
	if !strings.Contains(s, `"delta":"think"`) {
		t.Fatalf("expected reasoning delta, got:\n%s", s)
	}
	if !strings.Contains(s, `"delta":"hi"`) {
		t.Fatalf("expected text delta, got:\n%s", s)
	}
	if strings.Contains(s, `"text":"thinkhi"`) {
		t.Fatalf("reasoning must not be folded into message text:\n%s", s)
	}
	// completed must carry a reasoning item (with the thinking) plus a
	// message item holding only the visible text.
	compIdx := strings.Index(s, "response.completed")
	if compIdx < 0 {
		t.Fatalf("no response.completed:\n%s", s)
	}
	comp := s[compIdx:]
	if !strings.Contains(comp, `"type":"reasoning"`) || !strings.Contains(comp, `"text":"think"`) {
		t.Fatalf("completed missing reasoning item:\n%s", s)
	}
	if !strings.Contains(comp, `"text":"hi"`) {
		t.Fatalf("completed missing message text:\n%s", s)
	}
}

func TestChatCompletionToResponsesKeepsReasoningSeparate(t *testing.T) {
	raw := []byte(`{"choices":[{"message":{"role":"assistant","content":"Hello","reasoning_content":"thinking"},"finish_reason":"stop"}]}`)
	b, _, ok := chatCompletionToResponses(raw, "deepseek-flash")
	if !ok {
		t.Fatal("conversion failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(b, &doc)
	out := doc["output"].([]any)
	if len(out) != 2 {
		t.Fatalf("expected reasoning+message, got %d items: %v", len(out), out)
	}
	r0 := out[0].(map[string]any)
	if r0["type"] != "reasoning" {
		t.Fatalf("first item must be reasoning, got %v", r0["type"])
	}
	m1 := out[1].(map[string]any)
	c1 := m1["content"].([]any)[0].(map[string]any)
	if c1["text"] != "Hello" {
		t.Fatalf("message text must be pure content, got %v", c1["text"])
	}
}

func TestResponsesToChatRestoresReasoning(t *testing.T) {
	// Two genuine turns separated by a user message must NOT fuse: each
	// assistant keeps its own reasoning.
	body := []byte(`{"model":"deepseek-flash","input":[
		{"role":"user","content":[{"type":"input_text","text":"hi"}]},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"let me think"}]},
		{"role":"assistant","content":[{"type":"output_text","text":"hello"}]},
		{"role":"user","content":[{"type":"input_text","text":"go on"}]},
		{"type":"reasoning","summary":[{"type":"summary_text","text":"plan tools"}]},
		{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"},
		{"role":"user","content":[{"type":"input_text","text":"next"}]}
	]}`)
	out, ok := responsesToChat(body)
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	msgs := doc["messages"].([]any)
	// [user, A(reason+text), user, A(reason+calls), tool, user]
	if len(msgs) != 6 {
		t.Fatalf("want 6 messages, got %d: %v", len(msgs), string(out))
	}
	a0 := msgs[1].(map[string]any)
	if a0["reasoning_content"] != "let me think" || a0["content"] != "hello" {
		t.Fatalf("text assistant must carry reasoning_content: %v", a0)
	}
	a1 := msgs[3].(map[string]any)
	if a1["reasoning_content"] != "plan tools" {
		t.Fatalf("tool assistant must carry reasoning_content: %v", a1)
	}
	if tcs := a1["tool_calls"].([]any); len(tcs) != 1 {
		t.Fatalf("tool assistant must keep its call: %v", a1)
	}
}

func TestResponsesToChatMergesPreambleIntoToolTurn(t *testing.T) {
	// The Codex turn shape: a preamble message directly followed by its
	// function_call(s) and outputs. The preamble must fuse into the
	// tool_calls assistant — the split pair alone 400s upstream in
	// thinking mode (verified live against deepseek-flash), merged it 200s.
	body := []byte(`{"model":"deepseek-flash","input":[
		{"role":"user","content":[{"type":"input_text","text":"do thing"}]},
		{"role":"assistant","content":[{"type":"output_text","text":"I'll run that now."}]},
		{"type":"function_call","call_id":"call_00","name":"exec_command","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_00","output":"done"}
	]}`)
	out, ok := responsesToChat(body)
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	msgs := doc["messages"].([]any)
	// [user, assistant(preamble+calls), tool]
	if len(msgs) != 3 {
		t.Fatalf("want 3 fused messages, got %d: %v", len(msgs), string(out))
	}
	am := msgs[1].(map[string]any)
	if am["content"] != "I'll run that now." {
		t.Fatalf("preamble text must survive the fuse: %v", am)
	}
	if tcs := am["tool_calls"].([]any); len(tcs) != 1 {
		t.Fatalf("fused assistant must keep its call: %v", am)
	}
	if tm := msgs[2].(map[string]any); tm["role"] != "tool" {
		t.Fatalf("tool message must follow the fused assistant: %v", tm)
	}
}

func TestSanitizeMergesTextPlusCallsPair(t *testing.T) {
	// Native chat shape from the live 400 (request f14b6116): consecutive
	// [assistant(text), assistant(tool_calls)] with content:null and no
	// reasoning anywhere. Merged (even content:null) it 200s.
	chat := []byte(`{"model":"deepseek-flash","messages":[
		{"role":"user","content":"do thing"},
		{"role":"assistant","content":"I'll run that now."},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"done"}
	]}`)
	nb, changed := sanitizeChatBody(chat, "deepseek-flash")
	if !changed {
		t.Fatal("split text+calls pair must be sanitized")
	}
	var doc map[string]any
	_ = json.Unmarshal(nb, &doc)
	msgs := doc["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("want 3 fused messages, got %d: %s", len(msgs), string(nb))
	}
	am := msgs[1].(map[string]any)
	if am["content"] != "I'll run that now." {
		t.Fatalf("preamble text must survive: %v", am)
	}
	if tcs := am["tool_calls"].([]any); len(tcs) != 1 {
		t.Fatalf("fused assistant must keep its call: %v", am)
	}
}

func TestSanitizeLeavesPlainTextPairsAlone(t *testing.T) {
	// Non-tool flows pass through untouched: consecutive plain assistants
	// are never merged.
	chat := []byte(`{"model":"m","messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"one"},
		{"role":"assistant","content":"two"}
	]}`)
	if nb, changed := sanitizeChatBody(chat, "m"); changed {
		t.Fatalf("plain text pairs must not be rewritten: %s", string(nb))
	}
}

func TestResponsesToChatDeveloperRole(t *testing.T) {
	out, ok := responsesToChat([]byte(`{"model":"m","input":[{"role":"developer","content":"sys"}]}`))
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	msgs := doc["messages"].([]any)
	if msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("developer role not mapped to system: %v", msgs)
	}
}

func TestTranslateChatStreamParallelToolCalls(t *testing.T) {
	// Two parallel tool calls: added/delta/done indices must be distinct and
	// stable per tool, and response.completed must carry both function_calls.
	upstream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"go\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"sh\",\"arguments\":\"\"}},{\"index\":1,\"id\":\"c2\",\"function\":{\"name\":\"ls\",\"arguments\":\"\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\":1}\"}},{\"index\":1,\"function\":{\"arguments\":\"{\\\"b\\\":2}\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	var dst bytes.Buffer
	translateChatStreamToResponses(&dst, strings.NewReader(upstream), "m")
	s := dst.String()

	// Collect output_index per event type in stream order.
	type evt struct {
		kind string
		idx  float64
		id   string
	}
	var events []evt
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &doc); err != nil {
			continue
		}
		typ, _ := doc["type"].(string)
		switch typ {
		case "response.output_item.added", "response.output_item.done":
			var item map[string]any
			if it, ok := doc["item"].(map[string]any); ok {
				item = it
			}
			events = append(events, evt{typ, doc["output_index"].(float64), item["id"].(string)})
		}
	}
	// Expect: message added(0), tool0 added(1), tool1 added(2), message done(0),
	// tool0 done(1), tool1 done(2).
	want := []evt{
		{"response.output_item.added", 0, ""},
		{"response.output_item.added", 1, ""},
		{"response.output_item.added", 2, ""},
		{"response.output_item.done", 0, ""},
		{"response.output_item.done", 1, ""},
		{"response.output_item.done", 2, ""},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d item events, want %d: %v\n%s", len(events), len(want), events, s)
	}
	ids := map[float64]string{}
	for i, e := range events {
		if e.kind != want[i].kind || e.idx != want[i].idx {
			t.Fatalf("event %d = (%s,%v), want (%s,%v)\n%s", i, e.kind, e.idx, want[i].kind, want[i].idx, s)
		}
		if e.kind == "response.output_item.added" {
			ids[e.idx] = e.id
		} else if ids[e.idx] != e.id {
			t.Fatalf("done id mismatch at index %v\n%s", e.idx, s)
		}
	}
	// completed must carry message + both function calls.
	compDoc := map[string]any{}
	compFound := false
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &doc); err != nil {
			continue
		}
		if doc["type"] == "response.completed" {
			compDoc = doc
			compFound = true
		}
	}
	if !compFound {
		t.Fatalf("no response.completed\n%s", s)
	}
	respObj, _ := compDoc["response"].(map[string]any)
	out, _ := respObj["output"].([]any)
	if len(out) != 3 {
		t.Fatalf("completed.output has %d items, want 3: %v", len(out), out)
	}
	names := map[string]bool{}
	for _, it := range out {
		if mm, ok := it.(map[string]any); ok && mm["type"] == "function_call" {
			names[mm["name"].(string)] = true
		}
	}
	if !names["sh"] || !names["ls"] {
		t.Fatalf("completed.output missing function calls: %v", out)
	}
}

func TestTranslateChatStreamUpstreamErrorAborts(t *testing.T) {
	// A mid-stream upstream error must surface as response.failed (never
	// response.completed), carrying the upstream message downstream.
	upstream := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"part\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"error\":{\"type\":\"server_error\",\"message\":\"boom\"}}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	var dst bytes.Buffer
	translateChatStreamToResponses(&dst, strings.NewReader(upstream), "m")
	s := dst.String()
	if strings.Contains(s, "response.completed") {
		t.Fatalf("completed must not be emitted after upstream error:\n%s", s)
	}
	if !strings.Contains(s, "response.failed") || !strings.Contains(s, "boom") {
		t.Fatalf("failed event with upstream message missing:\n%s", s)
	}
	if !strings.Contains(s, "response.output_text.delta") {
		t.Fatalf("pre-error deltas should still stream:\n%s", s)
	}
}
