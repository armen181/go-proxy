package proxy

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/goproxy/goproxy-core/internal/jsonx"
)

// chatToResponses converts a chat.completions body for a responses-only model
// (e.g. muse-spark-1.2-contributor) into the responses wire shape. It returns
// false when the body is not a chat shape or conversion fails — the caller
// then forwards unchanged and lets upstream error honestly.
func chatToResponses(body []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	msgsRaw, ok := doc["messages"]
	if !ok {
		return nil, false
	}
	msgs, ok := msgsRaw.([]any)
	if !ok {
		return nil, false
	}
	// A picture in a tool result moves to a user message: a function_call_output
	// takes only the text.
	msgs, _ = sanitizeChatMessages(msgs, strAny(doc["model"]))
	input := make([]any, 0, len(msgs))
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := mm["role"].(string)
		// tool role → function_call_output
		if role == "tool" {
			toolCallID, _ := mm["tool_call_id"].(string)
			if toolCallID == "" {
				toolCallID, _ = mm["toolCallId"].(string)
			}
			content := mm["content"]
			text := ""
			switch v := content.(type) {
			case string:
				text = v
			case []any:
				var sb strings.Builder
				for _, p := range v {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							sb.WriteString(t)
						}
					}
				}
				text = sb.String()
			}
			input = append(input, map[string]any{
				"type":    "function_call_output",
				"call_id": toolCallID,
				"output":  text,
			})
			continue
		}
		// assistant with tool_calls → function_call items (a reasoning
		// item first when the turn carries thinking-mode reasoning_content,
		// so the responses side keeps it restorable).
		if tcs, ok := mm["tool_calls"].([]any); ok && len(tcs) > 0 {
			if rc, ok := mm["reasoning_content"].(string); ok && rc != "" {
				input = append(input, map[string]any{
					"type":    "reasoning",
					"summary": []any{map[string]any{"type": "summary_text", "text": rc}},
				})
			}
			// The text of the turn comes before its calls, as the model wrote
			// it: a call and its result stay next to each other.
			if s := stringifyToolOutput(mm["content"]); s != "" {
				input = append(input, map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": s}},
				})
			}
			for _, tc := range tcs {
				tm, ok := tc.(map[string]any)
				if !ok {
					continue
				}
				id, _ := tm["id"].(string)
				fn, _ := tm["function"].(map[string]any)
				name := ""
				args := "{}"
				if fn != nil {
					name, _ = fn["name"].(string)
					if a, ok := fn["arguments"].(string); ok && a != "" {
						args = a
					}
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   id,
					"name":      name,
					"arguments": args,
				})
			}
			continue
		}
		// regular roles: system/user/assistant
		content := mm["content"]
		var parts []any
		switch v := content.(type) {
		case string:
			if v != "" {
				t := "input_text"
				if role == "assistant" {
					t = "output_text"
				}
				parts = []any{map[string]any{"type": t, "text": v}}
			}
		case []any:
			for _, p := range v {
				if pm, ok := p.(map[string]any); ok {
					pt, _ := pm["type"].(string)
					switch pt {
					case "text":
						t := "input_text"
						if role == "assistant" {
							t = "output_text"
						}
						parts = append(parts, map[string]any{"type": t, "text": pm["text"]})
					case "image_url":
						// preserve image as input_image for vision bridge later
						if iu, ok := pm["image_url"].(map[string]any); ok {
							if u, ok := iu["url"].(string); ok {
								parts = append(parts, map[string]any{"type": "input_image", "image_url": u})
							}
						}
					}
				}
			}
		default:
			continue
		}
		if len(parts) == 0 {
			// An assistant turn carrying only reasoning still needs its
			// reasoning preserved for the responses side.
			if role == "assistant" {
				if rc, ok := mm["reasoning_content"].(string); ok && rc != "" {
					input = append(input, map[string]any{
						"type":    "reasoning",
						"summary": []any{map[string]any{"type": "summary_text", "text": rc}},
					})
					continue
				}
			}
			continue
		}
		if role == "assistant" {
			if rc, ok := mm["reasoning_content"].(string); ok && rc != "" {
				input = append(input, map[string]any{
					"type":    "reasoning",
					"summary": []any{map[string]any{"type": "summary_text", "text": rc}},
				})
			}
		}
		// system/user/assistant keep role
		input = append(input, map[string]any{
			"role":    role,
			"content": parts,
		})
	}
	// Build responses body, preserving model/tools/stream and mapping max_tokens
	out := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		switch k {
		case "messages", "max_tokens", "max_completion_tokens",
			// chat-only keys: reasoning_effort becomes reasoning.effort below;
			// stream_options is chat-only (responses streams usage natively).
			"reasoning_effort", "stream_options":
			continue
		default:
			out[k] = v
		}
	}
	out["input"] = input
	if v, ok := doc["max_tokens"]; ok {
		out["max_output_tokens"] = v
	} else if v, ok := doc["max_completion_tokens"]; ok {
		out["max_output_tokens"] = v
	}
	// reasoning_effort → reasoning.effort (responses shape).
	if eff := strAny(doc["reasoning_effort"]); eff != "" {
		out["reasoning"] = map[string]any{"effort": eff}
	}
	// tool_choice: "auto"|"none"|"required" pass through; the chat named form
	// {type:function,function:{name}} becomes {type:function,name}.
	if tc, ok := doc["tool_choice"].(map[string]any); ok {
		if fn, ok := tc["function"].(map[string]any); ok {
			out["tool_choice"] = map[string]any{"type": "function", "name": fn["name"]}
		}
	}
	// tools: chat wraps as {type:function,function:{name,description,parameters}}
	// responses expects {type:function,name,description,parameters}
	if t, ok := doc["tools"]; ok {
		if arr, ok := t.([]any); ok {
			converted := make([]any, 0, len(arr))
			for _, tt := range arr {
				if tm, ok := tt.(map[string]any); ok {
					if fn, ok := tm["function"].(map[string]any); ok {
						// chat shape
						tool := map[string]any{
							"type":        "function",
							"name":        fn["name"],
							"description": fn["description"],
							"parameters":  fn["parameters"],
						}
						if strict, ok := tm["strict"]; ok {
							tool["strict"] = strict
						}
						converted = append(converted, tool)
					} else {
						converted = append(converted, tt)
					}
				}
			}
			out["tools"] = converted
		}
	}
	b, err := jsonx.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// responsesImageURLOf returns the URL of a Responses input_image part, which
// carries either a plain string or an {url} object.
func responsesImageURLOf(part map[string]any) string {
	switch v := part["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		return strAny(v["url"])
	}
	return ""
}

// responsesToChat converts a responses body for a chat-only model into the
// chat.completions wire shape. It is the inverse of chatToResponses.
func responsesToChat(body []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, false
	}
	messages := make([]any, 0, 8)
	// instructions → leading system message.
	if instr, ok := doc["instructions"].(string); ok && instr != "" {
		messages = append(messages, map[string]any{
			"role":    "system",
			"content": instr,
		})
	}
	inRaw, hasInput := doc["input"]
	// `input` may be a plain string (single user turn).
	if s, ok := inRaw.(string); ok && s != "" {
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": s,
		})
		hasInput = true
		inRaw = nil
	}
	inArr, _ := inRaw.([]any)
	if !hasInput && inArr == nil {
		return nil, false
	}
	if len(inArr) > 0 {
		log.Printf("proxy: responses->chat input for model %s: %s", strAny(doc["model"]), summarizeResponsesInput(inArr))
	}
	// Consecutive function_call items belong to ONE parallel tool turn and
	// MUST be emitted as a single assistant message carrying all tool_calls.
	// The old code emitted one assistant message per function_call, so a
	// parallel turn [call A, call B, output A, output B] became
	// [assistant(A), assistant(B), tool(A), tool(B)] — assistant(A) is then
	// followed by another assistant instead of its tool message and the
	// upstream rejects it with 400 "assistant message with 'tool_calls'
	// must be followed by tool messages responding to each 'tool_call_id'".
	// Buffer consecutive calls and flush as one assistant message.
	// pendingReasoning accumulates `reasoning` input items (the client's
	// echo of our `reasoning` output items carrying DeepSeek thinking-mode
	// `reasoning_content`). It attaches to the NEXT emitted assistant
	// message — text or tool_calls — so thinking-mode history round-trips
	// instead of 400ing with "The `reasoning_content` in the thinking mode
	// must be passed back to the API."
	var pendingCalls []any
	var pendingReasoning strings.Builder
	flushPendingCalls := func() {
		if len(pendingCalls) == 0 {
			return
		}
		am := map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": pendingCalls,
		}
		if pendingReasoning.Len() > 0 {
			am["reasoning_content"] = pendingReasoning.String()
			pendingReasoning.Reset()
		}
		messages = append(messages, am)
		pendingCalls = nil
	}
	// dropOrphanReasoning discards buffered reasoning that never found its
	// assistant message (no following assistant turn in the input).
	dropOrphanReasoning := func(model string) {
		if pendingReasoning.Len() > 0 {
			log.Printf("proxy: responses->chat dropped orphan reasoning (%d bytes) for model %s (no following assistant turn)", pendingReasoning.Len(), model)
			pendingReasoning.Reset()
		}
	}
	for _, it := range inArr {
		mm, ok := it.(map[string]any)
		if !ok {
			continue
		}
		// reasoning → buffer for the next assistant message
		if t, _ := mm["type"].(string); t == "reasoning" {
			if rt := extractReasoningText(mm); rt != "" {
				if pendingReasoning.Len() > 0 {
					pendingReasoning.WriteString("\n")
				}
				pendingReasoning.WriteString(rt)
			}
			continue
		}
		// function_call → buffer for grouped assistant tool_calls
		if t, _ := mm["type"].(string); t == "function_call" {
			callID, _ := mm["call_id"].(string)
			if callID == "" {
				callID, _ = mm["id"].(string)
			}
			if callID == "" {
				callID = newRespID("call_")
				log.Printf("proxy: responses->chat synthesized missing call_id for function %q", strAny(mm["name"]))
			}
			name, _ := mm["name"].(string)
			args := normalizeChatArgs(mm["arguments"])
			pendingCalls = append(pendingCalls, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": args,
				},
			})
			continue
		}
		if t, _ := mm["type"].(string); t == "function_call_output" {
			// The assistant turn ends where its tool outputs begin: flush
			// the grouped assistant message first so the order is always
			// assistant(tool_calls) → tool* as the upstream requires.
			flushPendingCalls()
			callID, _ := mm["call_id"].(string)
			if callID == "" {
				callID, _ = mm["id"].(string)
			}
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": callID,
				"content":      functionOutputContent(mm["output"]),
			})
			continue
		}
		// regular role+content (developer → system: chat has no developer role)
		if role, ok := mm["role"].(string); ok {
			// A buffered tool turn ends before any following message.
			flushPendingCalls()
			if role == "developer" {
				role = "system"
			}
			// Buffered reasoning belongs to an assistant turn: attach it
			// when this message IS the assistant turn, drop it (orphan)
			// when a non-assistant message intervenes first.
			var reasoning string
			if role == "assistant" {
				reasoning = pendingReasoning.String()
				pendingReasoning.Reset()
			} else {
				dropOrphanReasoning(strAny(doc["model"]))
			}
			emitAssistant := func(content any) {
				am := map[string]any{"role": role, "content": content}
				if role == "assistant" && reasoning != "" {
					am["reasoning_content"] = reasoning
				}
				messages = append(messages, am)
			}
			content := mm["content"]
			// content may be []{type:input_text/output_text} → map to chat text
			switch v := content.(type) {
			case string:
				emitAssistant(v)
			case []any:
				var textParts []string
				var chatParts []any
				hasImage := false
				for _, p := range v {
					if pm, ok := p.(map[string]any); ok {
						if t, ok := pm["text"].(string); ok {
							textParts = append(textParts, t)
							chatParts = append(chatParts, map[string]any{"type": "text", "text": t})
						} else if t, ok := pm["input_text"].(string); ok {
							textParts = append(textParts, t)
							chatParts = append(chatParts, map[string]any{"type": "text", "text": t})
						} else if t, ok := pm["output_text"].(string); ok {
							textParts = append(textParts, t)
							chatParts = append(chatParts, map[string]any{"type": "text", "text": t})
						} else if strAny(pm["type"]) == "input_image" {
							if u := responsesImageURLOf(pm); u != "" {
								hasImage = true
								chatParts = append(chatParts, map[string]any{
									"type":      "image_url",
									"image_url": map[string]any{"url": u},
								})
							}
						}
					}
				}
				if hasImage {
					// Images need the chat content-parts array; text parts
					// keep their order.
					emitAssistant(chatParts)
				} else {
					emitAssistant(strings.Join(textParts, "\n"))
				}
			default:
				// Unknown content shape (e.g. null): preserve role with empty
				// text so history length stays stable for debugging.
				if content == nil {
					emitAssistant("")
				}
			}
		}
	}
	// Trailing calls with no outputs (truncated history, in-flight turn)
	// still need flushing — the sanitizer below drops the resulting orphan
	// assistant message instead of forwarding an upstream-400 shape.
	flushPendingCalls()
	dropOrphanReasoning(strAny(doc["model"]))
	messages, _ = sanitizeChatMessages(messages, strAny(doc["model"]))
	out := make(map[string]any, len(doc)+2)
	for k, v := range doc {
		switch k {
		case "input", "instructions", "max_output_tokens",
			// responses-only keys a chat endpoint would reject or misread.
			"reasoning", "text", "truncation", "background", "service_tier",
			"metadata", "safety_identifier", "prompt_cache_key",
			"previous_response_id", "store", "include",
			// Codex extensions with no chat equivalent (kimi 500s on these).
			"client_metadata":
			continue
		default:
			out[k] = v
		}
	}
	out["messages"] = messages
	if v, ok := doc["max_output_tokens"]; ok {
		out["max_tokens"] = v
	}
	// reasoning.effort → reasoning_effort (chat shape).
	if eff := strAny(toMapAny(doc["reasoning"])["effort"]); eff != "" {
		out["reasoning_effort"] = eff
	}
	// Streaming clients need the final usage frame (budgets, TPM and Codex
	// auto-compaction all read it).
	if stream, _ := doc["stream"].(bool); stream {
		so := toMapAny(out["stream_options"])
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		out["stream_options"] = so
	}
	// tools: responses {type:function,name,description,parameters} →
	// chat {type:function,function:{name,description,parameters}}.
	// Non-function tools (Codex "namespace" tool groups, "web_search",
	// …) have no chat-completions equivalent and the upstream rejects
	// them ("tools[i].type: type is illegal"), so they are dropped.
	if t, ok := doc["tools"]; ok {
		if arr, ok := t.([]any); ok {
			converted := make([]any, 0, len(arr))
			dropped := 0
			for _, tt := range arr {
				if tm, ok := tt.(map[string]any); ok {
					if _, hasFn := tm["function"]; hasFn {
						converted = append(converted, tt) // already chat shape
						continue
					}
					if typ, _ := tm["type"].(string); typ == "function" {
						tool := map[string]any{
							"type": "function",
							"function": map[string]any{
								"name":        tm["name"],
								"description": tm["description"],
								"parameters":  tm["parameters"],
							},
						}
						if strict, ok := tm["strict"]; ok {
							tool["strict"] = strict
						}
						converted = append(converted, tool)
						continue
					}
					dropped++
					continue
				}
				converted = append(converted, tt)
			}
			if dropped > 0 {
				log.Printf("proxy: responses->chat dropped %d non-function tool(s) for model %s (no chat equivalent)", dropped, strAny(doc["model"]))
			}
			out["tools"] = converted
		}
	}
	// tool_choice: responses {"type":"function","name":x} →
	// chat {"type":"function","function":{"name":x}}.
	if tc, ok := doc["tool_choice"]; ok {
		if tm, ok := tc.(map[string]any); ok {
			if typ, _ := tm["type"].(string); typ == "function" {
				if _, hasFn := tm["function"]; !hasFn {
					out["tool_choice"] = map[string]any{
						"type":     "function",
						"function": map[string]any{"name": tm["name"]},
					}
				}
			}
		}
	}
	b, err := jsonx.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// normalizeChatArgs coerces responses function_call arguments into the JSON
// string the chat endpoint expects. Missing/empty → "{}" (chat requires a
// string; empty breaks some upstreams). Maps/slices are JSON-encoded.
func normalizeChatArgs(v any) string {
	switch t := v.(type) {
	case string:
		if t != "" {
			return t
		}
		return "{}"
	case nil:
		return "{}"
	default:
		if b, err := jsonx.Marshal(v); err == nil && len(b) > 0 {
			return string(b)
		}
		return "{}"
	}
}

// functionOutputContent is the chat content of a function_call_output. An
// output list that holds an input_image becomes a chat parts array, so the
// sanitizer can move the picture out of the tool message; any other output
// stays the string it always was.
func functionOutputContent(v any) any {
	parts, ok := v.([]any)
	if !ok {
		return stringifyToolOutput(v)
	}
	hasImage := false
	for _, p := range parts {
		if pm, ok := p.(map[string]any); ok && strAny(pm["type"]) == "input_image" {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return stringifyToolOutput(v)
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		pm, ok := p.(map[string]any)
		if !ok {
			out = append(out, map[string]any{"type": "text", "text": stringifyToolOutput(p)})
			continue
		}
		switch {
		case strAny(pm["type"]) == "input_image":
			if u := responsesImageURLOf(pm); u != "" {
				out = append(out, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
			}
		case pm["text"] != nil || pm["input_text"] != nil || pm["output_text"] != nil:
			t := strAny(pm["text"])
			if t == "" {
				t = strAny(pm["input_text"])
			}
			if t == "" {
				t = strAny(pm["output_text"])
			}
			out = append(out, map[string]any{"type": "text", "text": t})
		default:
			out = append(out, pm)
		}
	}
	return out
}

// joinTextParts is the text of a list that holds only text parts, one per line.
func joinTextParts(v any) (string, bool) {
	parts, ok := v.([]any)
	if !ok || len(parts) == 0 {
		return "", false
	}
	lines := make([]string, len(parts))
	for i, p := range parts {
		pm, _ := p.(map[string]any)
		switch strAny(pm["type"]) {
		case "text", "input_text", "output_text":
		default:
			return "", false
		}
		if lines[i], ok = pm["text"].(string); !ok {
			return "", false
		}
	}
	return strings.Join(lines, "\n"), true
}

// stringifyToolOutput coerces a function_call_output output into the string
// the chat tool message requires. The old code only kept plain strings and
// silently dropped objects/arrays into "" — an effective missing tool result.
// A list of text parts is their text; other values are JSON-encoded; nil → "".
func stringifyToolOutput(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		if s, ok := joinTextParts(v); ok {
			return s
		}
		if b, err := jsonx.Marshal(v); err == nil {
			return string(b)
		}
		return ""
	}
}

// summarizeResponsesInput renders a compact histogram of responses input
// item types/roles for the translation log (e.g. "userx2 reasoning
// function_callx2 function_call_outputx2"), so tool-flow and reasoning
// round-trip issues are diagnosable without dumping bodies.
func summarizeResponsesInput(inArr []any) string {
	counts := map[string]int{}
	order := []string{}
	for _, it := range inArr {
		mm, ok := it.(map[string]any)
		if !ok {
			continue
		}
		key := strAny(mm["type"])
		if key == "" {
			key = strAny(mm["role"])
		}
		if key == "" {
			key = "?"
		}
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		if counts[k] > 1 {
			parts = append(parts, fmt.Sprintf("%sx%d", k, counts[k]))
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, " ")
}

// extractReasoningText pulls the thinking text out of a responses
// `reasoning` input item, covering the shapes clients echo back: our own
// `summary:[{type:summary_text,text}]` items, `content:[{type:
// reasoning_text/text}]` variants, and bare `text` fields. Returns "" when
// nothing usable is present.
func extractReasoningText(mm map[string]any) string {
	var parts []string
	for _, p := range toAnySlice(mm["summary"]) {
		if pm, ok := p.(map[string]any); ok {
			if t := strAny(pm["text"]); t != "" {
				parts = append(parts, t)
			}
		}
	}
	for _, p := range toAnySlice(mm["content"]) {
		if pm, ok := p.(map[string]any); ok {
			if t := strAny(pm["text"]); t != "" {
				parts = append(parts, t)
			}
		} else if s, ok := p.(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	if t := strAny(mm["text"]); t != "" {
		parts = append(parts, t)
	}
	return strings.Join(parts, "\n")
}
