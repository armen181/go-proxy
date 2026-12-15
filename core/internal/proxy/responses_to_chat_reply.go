package proxy

// Responses → chat reply translation for chat-speaking clients on a
// responses-only upstream model (muse-spark: chat→responses request, see
// chatToResponses). It is the inverse of chat_responses.go, which serves
// responses clients from chat-only upstreams:
//
//   - `responsesReplyToChat` — non-streaming responses object → chat.completion.
//   - `responsesReplyToChatChunks` — the same object as chat.completion.chunk frames.
//   - `translateResponsesStreamToChat` — upstream responses SSE → chat chunk SSE.
//   - `pipeResponsesAsChat` — status/header handling shared by both.
//
// Error (≥400) replies are never translated; the caller selects translation
// only on success.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// responsesUsageToTokens maps a responses `usage` object onto store.Tokens by
// re-using the chat mapping (input_tokens = prompt side, cached as a subset).
func responsesUsageToTokens(u map[string]any) store.Tokens {
	if len(u) == 0 {
		return store.Tokens{}
	}
	chatU := map[string]any{
		"prompt_tokens":     intAny(u["input_tokens"]),
		"completion_tokens": intAny(u["output_tokens"]),
	}
	if d, ok := u["input_tokens_details"].(map[string]any); ok {
		chatU["prompt_tokens_details"] = map[string]any{"cached_tokens": intAny(d["cached_tokens"])}
	}
	return chatUsageToTokens(chatU)
}

// chatUsageMap renders store.Tokens as a chat `usage` object.
func chatUsageMap(t store.Tokens) map[string]any {
	return map[string]any{
		"prompt_tokens":         t.Input,
		"completion_tokens":     t.Output,
		"total_tokens":          t.Total,
		"prompt_tokens_details": map[string]any{"cached_tokens": t.Cached},
	}
}

// responsesFinishReason maps a responses status onto a chat finish_reason.
func responsesFinishReason(status, incompleteReason string, hasToolCalls bool) string {
	switch {
	case hasToolCalls:
		return "tool_calls"
	case status == "incomplete" && incompleteReason == "max_output_tokens":
		return "length"
	case status == "incomplete" && incompleteReason == "content_filter":
		return "content_filter"
	default:
		return "stop"
	}
}

// responsesCallID returns a responses function_call's id (call_id first).
func responsesCallID(item map[string]any) string {
	if id := strAny(item["call_id"]); id != "" {
		return id
	}
	return strAny(item["id"])
}

// responsesReplyToChat converts a non-streaming responses result object into
// a chat.completion body. ok is false when raw is not a responses object.
func responsesReplyToChat(raw []byte, model string) (chat []byte, tokens store.Tokens, ok bool) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, store.Tokens{}, false
	}
	var text, reasoning strings.Builder
	var calls []any
	for _, it := range toAnySlice(doc["output"]) {
		im, ok := it.(map[string]any)
		if !ok {
			continue
		}
		switch strAny(im["type"]) {
		case "message":
			for _, p := range toAnySlice(im["content"]) {
				if pm, ok := p.(map[string]any); ok && strAny(pm["type"]) == "output_text" {
					text.WriteString(strAny(pm["text"]))
				}
			}
		case "reasoning":
			reasoning.WriteString(extractReasoningText(im))
		case "function_call":
			calls = append(calls, map[string]any{
				"id":   responsesCallID(im),
				"type": "function",
				"function": map[string]any{
					"name":      strAny(im["name"]),
					"arguments": normalizeChatArgs(im["arguments"]),
				},
			})
		}
	}
	tokens = responsesUsageToTokens(toMapAny(doc["usage"]))
	msg := map[string]any{"role": "assistant", "content": text.String()}
	if text.Len() == 0 && len(calls) > 0 {
		msg["content"] = nil
	}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	incomplete := strAny(toMapAny(doc["incomplete_details"])["reason"])
	created := int64(intAny(doc["created_at"]))
	if created == 0 {
		created = time.Now().Unix()
	}
	out := map[string]any{
		"id":      chatIDOf(doc["id"]),
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       msg,
			"finish_reason": responsesFinishReason(strAny(doc["status"]), incomplete, len(calls) > 0),
		}},
		"usage": chatUsageMap(tokens),
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, store.Tokens{}, false
	}
	return b, tokens, true
}

// chatIDOf derives a chat completion id from a responses id.
func chatIDOf(v any) string {
	if s := strAny(v); s != "" {
		return "chatcmpl-" + strings.TrimPrefix(s, "resp_")
	}
	return newRespID("chatcmpl-")
}

// toMapAny returns v as a map, or nil.
func toMapAny(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// chatChunkFrame builds one chat.completion.chunk object.
func chatChunkFrame(id string, created int64, model string, delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
}

// responsesReplyToChatChunks renders a non-streaming responses object as chat
// chunk frames: one per output item (reasoning, content, tool call), then a
// final frame carrying finish_reason and usage. nil when raw does not parse.
func responsesReplyToChatChunks(raw []byte, model string) [][]byte {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	id := chatIDOf(doc["id"])
	created := int64(intAny(doc["created_at"]))
	var frames [][]byte
	add := func(v any) {
		if b, err := json.Marshal(v); err == nil {
			frames = append(frames, b)
		}
	}
	toolIdx := 0
	hasCalls := false
	for _, it := range toAnySlice(doc["output"]) {
		im, ok := it.(map[string]any)
		if !ok {
			continue
		}
		switch strAny(im["type"]) {
		case "reasoning":
			if t := extractReasoningText(im); t != "" {
				add(chatChunkFrame(id, created, model, map[string]any{"reasoning_content": t}, nil))
			}
		case "message":
			var sb strings.Builder
			for _, p := range toAnySlice(im["content"]) {
				if pm, ok := p.(map[string]any); ok && strAny(pm["type"]) == "output_text" {
					sb.WriteString(strAny(pm["text"]))
				}
			}
			if sb.Len() > 0 {
				add(chatChunkFrame(id, created, model, map[string]any{"content": sb.String()}, nil))
			}
		case "function_call":
			hasCalls = true
			add(chatChunkFrame(id, created, model, map[string]any{"tool_calls": []any{map[string]any{
				"index": toolIdx,
				"id":    responsesCallID(im),
				"type":  "function",
				"function": map[string]any{
					"name":      strAny(im["name"]),
					"arguments": normalizeChatArgs(im["arguments"]),
				},
			}}}, nil))
			toolIdx++
		}
	}
	final := chatChunkFrame(id, created, model, map[string]any{}, responsesFinishReason(
		strAny(doc["status"]), strAny(toMapAny(doc["incomplete_details"])["reason"]), hasCalls))
	final["usage"] = chatUsageMap(responsesUsageToTokens(toMapAny(doc["usage"])))
	add(final)
	return frames
}

// translateResponsesStreamToChat converts upstream responses SSE into chat
// chunk SSE, frame by frame. It ends with `data: [DONE]`. A stream that stops
// before response.completed is reported as an error frame, never as a clean
// finish (truncation must stay visible to the client).
func translateResponsesStreamToChat(dst io.Writer, src io.Reader, model string) store.Tokens {
	id := newRespID("chatcmpl-")
	created := time.Now().Unix()
	var tokens store.Tokens
	toolIdx := map[string]int{}
	nextTool := 0
	roleSent := false
	finished := false
	failed := ""
	write := func(v any) {
		if b, err := json.Marshal(v); err == nil {
			fmt.Fprintf(dst, "data: %s\n\n", b)
		}
	}
	sendRole := func() {
		if !roleSent {
			roleSent = true
			write(chatChunkFrame(id, created, model, map[string]any{"role": "assistant", "content": ""}, nil))
		}
	}
	// A read error or an over-long line ends the scan; the !finished check
	// below then reports the truncation to the client.
	_, _ = upstream.ScanLines(src, func(line string) bool {
		if !strings.HasPrefix(line, "data:") {
			return false // event: lines, comments
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if !strings.HasPrefix(payload, "{") {
			return false
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return false
		}
		switch strAny(ev["type"]) {
		case "response.created":
			if r := toMapAny(ev["response"]); r != nil {
				if s := strAny(r["id"]); s != "" {
					id = chatIDOf(s)
				}
				if c := intAny(r["created_at"]); c > 0 {
					created = int64(c)
				}
			}
			sendRole()
		case "response.output_text.delta":
			sendRole()
			write(chatChunkFrame(id, created, model, map[string]any{"content": strAny(ev["delta"])}, nil))
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			sendRole()
			write(chatChunkFrame(id, created, model, map[string]any{"reasoning_content": strAny(ev["delta"])}, nil))
		case "response.output_item.added":
			item := toMapAny(ev["item"])
			if strAny(item["type"]) != "function_call" {
				return false
			}
			idx := nextTool
			nextTool++
			toolIdx[strAny(item["id"])] = idx
			sendRole()
			write(chatChunkFrame(id, created, model, map[string]any{"tool_calls": []any{map[string]any{
				"index": idx,
				"id":    responsesCallID(item),
				"type":  "function",
				"function": map[string]any{
					"name":      strAny(item["name"]),
					"arguments": "",
				},
			}}}, nil))
		case "response.function_call_arguments.delta":
			idx, known := toolIdx[strAny(ev["item_id"])]
			if !known {
				return false
			}
			write(chatChunkFrame(id, created, model, map[string]any{"tool_calls": []any{map[string]any{
				"index":    idx,
				"function": map[string]any{"arguments": strAny(ev["delta"])},
			}}}, nil))
		case "response.completed", "response.incomplete":
			r := toMapAny(ev["response"])
			tokens = responsesUsageToTokens(toMapAny(r["usage"]))
			finish := responsesFinishReason(strAny(r["status"]),
				strAny(toMapAny(r["incomplete_details"])["reason"]), nextTool > 0)
			sendRole()
			final := chatChunkFrame(id, created, model, map[string]any{}, finish)
			final["usage"] = chatUsageMap(tokens)
			write(final)
			finished = true
			return true
		case "response.failed", "error":
			failed = responsesErrorMessage(ev)
			return true
		}
		return false
	})
	switch {
	case failed != "":
		write(map[string]any{"error": map[string]any{"message": failed, "type": "upstream_error"}})
	case !finished:
		write(map[string]any{"error": map[string]any{"message": "upstream stream ended before completion", "type": "upstream_error"}})
	}
	fmt.Fprint(dst, "data: [DONE]\n\n")
	return tokens
}

// responsesErrorMessage extracts a short message from a responses error event.
func responsesErrorMessage(ev map[string]any) string {
	msg := strAny(toMapAny(ev["error"])["message"])
	if msg == "" {
		msg = strAny(ev["message"])
	}
	if msg == "" {
		msg = strAny(toMapAny(toMapAny(ev["response"])["error"])["message"])
	}
	if msg == "" {
		msg = "upstream responses error"
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

// pipeResponsesAsChat serves the reply of a chat→responses auto-translated
// request: the upstream responses reply is converted back to chat. Streaming
// clients get chat chunk SSE; non-streaming clients get a chat.completion.
// Conversion failure passes the raw upstream bytes through.
func (s *Server) pipeResponsesAsChat(w http.ResponseWriter, resp *http.Response, streaming bool, model string) store.Tokens {
	defer resp.Body.Close()
	if streaming {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		copyInferenceHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		if flusher, ok := w.(http.Flusher); ok {
			return translateResponsesStreamToChat(&flushWriter{w: w, f: flusher}, resp.Body, model)
		}
		return translateResponsesStreamToChat(w, resp.Body, model)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes))
	if err != nil {
		writeBadGateway(w, err)
		return store.Tokens{}
	}
	chat, tokens, ok := responsesReplyToChat(raw, model)
	if !ok {
		copyInferenceHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
		return store.Tokens{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(chat)
	return tokens
}

// bufferedResponse collects a handler's output in memory. It lets a reply
// produced in one wire shape be re-translated into another.
type bufferedResponse struct {
	hdr    http.Header
	status int
	body   strings.Builder
}

func (b *bufferedResponse) Header() http.Header {
	if b.hdr == nil {
		b.hdr = http.Header{}
	}
	return b.hdr
}

func (b *bufferedResponse) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.WriteString(string(p))
}
