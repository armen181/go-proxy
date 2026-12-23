package proxy

// Chat ⇄ Responses translation for chat-only upstream models.
//
// Codex speaks ONLY the Responses API (`wire_api = "responses"`), but most
// Zen Go models (glm, kimi, deepseek, mimo, hy3, …) serve ONLY
// `/v1/chat/completions` upstream. `responsesToChat` (route.go) already
// converts the REQUEST; this file converts the REPLY back:
//
//   - `chatCompletionToResponses` — non-streaming chat.completion JSON →
//     responses result object.
//   - `translateChatStreamToResponses` — upstream chat SSE → downstream
//     responses SSE, frame by frame (true streaming, no full buffering).
//   - `pipeChatAsResponses` — status/header handling shared by both.
//
// Error (≥400) replies are NEVER translated: the failover machinery classifies
// pre-stream errors, so translation only runs on success (<400), selected by
// the caller.

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// newRespID mints an OpenAI-shaped id with the given prefix (resp_/msg_/fc_).
func newRespID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "0"
	}
	return fmt.Sprintf("%s%x", prefix, b)
}

// chatUsageToTokens maps a chat `usage` object onto the canonical store.Tokens
// accounting: prompt_tokens already include cached tokens (OpenAI semantics),
// so they stay the Input side and the cache detail is a subset. Total is always
// Input + Output.
func chatUsageToTokens(u map[string]any) store.Tokens {
	if len(u) == 0 {
		return store.Tokens{}
	}
	in := intAny(u["prompt_tokens"])
	out := intAny(u["completion_tokens"])
	cached := 0
	cachePresent := false
	if d, ok := u["prompt_tokens_details"].(map[string]any); ok {
		cached = intAny(d["cached_tokens"])
		cachePresent = true
	}
	provenance := store.CacheUnknown
	if cachePresent {
		if cached > 0 {
			provenance = store.CacheObserved
		} else {
			provenance = store.CacheSynthesized
		}
	}
	return store.Tokens{
		Input:           in,
		Output:          out,
		Cached:          cached,
		Total:           in + out,
		Reported:        true,
		CacheProvenance: provenance,
	}
}

// chatFinishToStatus maps a chat finish_reason onto a responses status +
// optional incomplete reason.
func chatFinishToStatus(fr string) (status, incompleteReason string) {
	switch fr {
	case "length":
		return "incomplete", "max_output_tokens"
	case "content_filter":
		return "incomplete", "content_filter"
	default:
		return "completed", ""
	}
}

// chatMessageToResponsesOutput converts one chat assistant message
// (reasoning + content + tool_calls) into responses `output` items. It
// returns the items plus the plain text (for streaming preamble decisions).
//
// reasoning (DeepSeek thinking-mode `reasoning_content`) is emitted as a
// SEPARATE `reasoning` output item — never folded into the message text —
// so the client echoes it back as a `reasoning` input item and
// responsesToChat can restore it as `reasoning_content`. Folding it into
// text loses the distinction and the upstream rejects the next turn with
// 400 "The `reasoning_content` in the thinking mode must be passed back to
// the API."
func chatMessageToResponsesOutput(content, reasoning string, toolCalls []map[string]any) ([]any, string) {
	var out []any
	if reasoning != "" {
		out = append(out, map[string]any{
			"type":   "reasoning",
			"id":     newRespID("rs_"),
			"status": "completed",
			"summary": []any{map[string]any{
				"type":        "summary_text",
				"text":        reasoning,
				"annotations": []any{},
			}},
		})
	}
	if content != "" {
		out = append(out, map[string]any{
			"type":   "message",
			"id":     newRespID("msg_"),
			"status": "completed",
			"role":   "assistant",
			"content": []any{map[string]any{
				"type":        "output_text",
				"text":        content,
				"annotations": []any{},
			}},
		})
	}
	for _, tc := range toolCalls {
		fn, _ := tc["function"].(map[string]any)
		out = append(out, map[string]any{
			"type":      "function_call",
			"id":        newRespID("fc_"),
			"call_id":   strAny(tc["id"]),
			"name":      strAny(fn["name"]),
			"arguments": strAny(fn["arguments"]),
			"status":    "completed",
		})
	}
	if out == nil {
		out = []any{}
	}
	return out, content
}

// chatCompletionToResponses converts a non-streaming chat.completion body into
// a responses result object. Returns false when the body is not a chat
// completion (caller then passes upstream bytes through).
func chatCompletionToResponses(raw []byte, model string) (resp []byte, tokens store.Tokens, ok bool) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, store.Tokens{}, false
	}
	choices, ok := doc["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil, store.Tokens{}, false
	}
	c0, ok := choices[0].(map[string]any)
	if !ok {
		return nil, store.Tokens{}, false
	}
	msg, _ := c0["message"].(map[string]any)
	var content strings.Builder
	var reasoning strings.Builder
	if msg != nil {
		if s, ok := msg["content"].(string); ok {
			content.WriteString(s)
		}
		if s, ok := msg["reasoning_content"].(string); ok && s != "" {
			reasoning.WriteString(s)
		}
	}
	var toolCalls []map[string]any
	if msg != nil {
		for _, tc := range toAnySlice(msg["tool_calls"]) {
			if tm, ok := tc.(map[string]any); ok {
				fn, _ := tm["function"].(map[string]any)
				toolCalls = append(toolCalls, map[string]any{
					"id":   strAny(tm["id"]),
					"type": "function",
					"function": map[string]any{
						"name":      strAny(fn["name"]),
						"arguments": strAny(fn["arguments"]),
					},
				})
			}
		}
	}
	finishReason, _ := c0["finish_reason"].(string)
	status, incompleteReason := chatFinishToStatus(finishReason)
	if reasoning.Len() > 0 {
		log.Printf("proxy: chat->responses preserved %d reasoning bytes for model %s (non-streaming)", reasoning.Len(), model)
	}
	output, _ := chatMessageToResponsesOutput(content.String(), reasoning.String(), toolCalls)
	if u, ok := doc["usage"].(map[string]any); ok {
		tokens = chatUsageToTokens(u)
	}
	out := map[string]any{
		"id":          newRespID("resp_"),
		"object":      "response",
		"created_at":  time.Now().Unix(),
		"model":       model,
		"status":      status,
		"output":      output,
		"usage":       responsesUsage(tokens),
		"temperature": doc["temperature"],
		"top_p":       doc["top_p"],
	}
	if incompleteReason != "" {
		out["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, store.Tokens{}, false
	}
	return b, tokens, true
}

// responsesUsage renders store.Tokens as a responses `usage` object.
func responsesUsage(t store.Tokens) map[string]any {
	return map[string]any{
		"input_tokens":  t.Input,
		"output_tokens": t.Output,
		"total_tokens":  t.Total,
		"input_tokens_details": map[string]any{
			"cached_tokens": t.Cached,
		},
		"output_tokens_details": map[string]any{
			"reasoning_tokens": 0,
		},
	}
}

// respStreamWriter emits responses SSE events with sequence numbers.
type respStreamWriter struct {
	w   io.Writer
	seq int
}

func (e *respStreamWriter) emit(event, payload string) {
	fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, payload)
	e.seq++
}

func (e *respStreamWriter) emitJSON(event string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	e.emit(event, string(b))
}

// streamToolCall accumulates one chat tool call across SSE deltas.
type streamToolCall struct {
	id    string
	name  string
	args  strings.Builder
	added bool
	fcID  string
	index int
	// outIndex is the responses output_index assigned at first sight. It is
	// stored (not recomputed) so added/delta/done events for parallel tool
	// calls always agree — recomputing from a moving counter produced
	// duplicate/mismatched indices and broke multi-tool turns downstream.
	outIndex int
}

// translateChatStreamToResponses converts an upstream chat-completions SSE
// stream into a downstream responses SSE stream, frame by frame. Text,
// reasoning and tool-call deltas are forwarded incrementally; usage (when
// the upstream sends `stream_options.include_usage`) lands in
// response.completed. It returns the parsed token usage for accounting.
//
// Reasoning (`reasoning_content` deltas, DeepSeek thinking mode) travels as
// `reasoning_summary_*` events into a separate `reasoning` output item —
// never folded into the message text — so the client echoes it back and the
// next turn can restore `reasoning_content` (upstream 400s otherwise).
func translateChatStreamToResponses(dst io.Writer, src io.Reader, model string) store.Tokens {
	ev := &respStreamWriter{w: dst}
	respID := newRespID("resp_")
	createdAt := time.Now().Unix()
	ev.emitJSON("response.created", map[string]any{
		"type":            "response.created",
		"sequence_number": ev.seq,
		"response": map[string]any{
			"id":         respID,
			"object":     "response",
			"created_at": createdAt,
			"model":      model,
			"status":     "in_progress",
			"output":     []any{},
		},
	})

	var text strings.Builder
	var reasoning strings.Builder
	msgID := ""
	msgAdded := false
	partAdded := false
	msgIndex := 0
	rsID := ""
	rsAdded := false
	rsPartAdded := false
	rsIndex := 0
	// nextIndex hands out responses output_index values in first-sight order
	// (message preamble, reasoning, then each tool call). Stored on the item,
	// never recomputed, so parallel tool calls keep distinct stable indices.
	nextIndex := 0
	// finals accumulates the completed output items with their output_index;
	// response.completed emits them sorted by index, mirroring what a native
	// responses endpoint sends (an empty output array there breaks turn
	// processing downstream).
	type finalItem struct {
		idx  int
		item any
	}
	var finals []finalItem
	// finalOutput renders completed items sorted by output_index, mirroring
	// what a native responses endpoint sends.
	finalOutput := func() []any {
		cp := append([]finalItem(nil), finals...)
		sort.Slice(cp, func(i, j int) bool { return cp[i].idx < cp[j].idx })
		out := make([]any, 0, len(cp))
		for _, fi := range cp {
			out = append(out, fi.item)
		}
		if out == nil {
			out = []any{}
		}
		return out
	}
	// ensureReasoningItem emits the reasoning preamble (item.added +
	// reasoning_summary_part.added) before the first reasoning delta.
	ensureReasoningItem := func() {
		if rsAdded {
			return
		}
		rsID = newRespID("rs_")
		rsIndex = nextIndex
		nextIndex++
		ev.emitJSON("response.output_item.added", map[string]any{
			"type":            "response.output_item.added",
			"sequence_number": ev.seq,
			"output_index":    rsIndex,
			"item": map[string]any{
				"type":    "reasoning",
				"id":      rsID,
				"status":  "in_progress",
				"summary": []any{},
			},
		})
		ev.emitJSON("response.reasoning_summary_part.added", map[string]any{
			"type":            "response.reasoning_summary_part.added",
			"sequence_number": ev.seq,
			"item_id":         rsID,
			"output_index":    rsIndex,
			"summary_index":   0,
			"part": map[string]any{
				"type": "summary_text",
				"text": "",
			},
		})
		rsAdded = true
		rsPartAdded = true
	}
	// ensureMsgItem emits the message preamble (item.added + content_part.added)
	// before the first text delta.
	ensureMsgItem := func() {
		if msgAdded {
			return
		}
		msgID = newRespID("msg_")
		msgIndex = nextIndex
		nextIndex++
		ev.emitJSON("response.output_item.added", map[string]any{
			"type":            "response.output_item.added",
			"sequence_number": ev.seq,
			"output_index":    msgIndex,
			"item": map[string]any{
				"type":    "message",
				"id":      msgID,
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		})
		ev.emitJSON("response.content_part.added", map[string]any{
			"type":            "response.content_part.added",
			"sequence_number": ev.seq,
			"item_id":         msgID,
			"output_index":    msgIndex,
			"content_index":   0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			},
		})
		msgAdded = true
		partAdded = true
	}
	tools := map[string]*streamToolCall{}
	var toolOrder []string
	byIdx := map[int]string{}
	var tokens store.Tokens
	finishReason := ""
	// sawUpstreamError latches when the upstream sends an error frame inside
	// an otherwise-200 stream, with its message for response.failed.
	sawUpstreamError := false
	upstreamErrMsg := ""

	// flushToolDones closes every started function call with the given item
	// status ("completed", or "incomplete" when the stream was truncated).
	flushToolDones := func(status string) {
		for _, tkey := range toolOrder {
			tc := tools[tkey]
			if !tc.added {
				continue
			}
			item := map[string]any{
				"type":      "function_call",
				"id":        tc.fcID,
				"call_id":   tc.id,
				"name":      tc.name,
				"arguments": tc.args.String(),
				"status":    status,
			}
			ev.emitJSON("response.output_item.done", map[string]any{
				"type":            "response.output_item.done",
				"sequence_number": ev.seq,
				"output_index":    tc.outIndex,
				"item":            item,
			})
			finals = append(finals, finalItem{idx: tc.outIndex, item: item})
		}
	}

	// sawDone records the upstream's [DONE] sentinel; together with
	// finish_reason and the read error it tells a complete stream from a
	// truncated one.
	sawDone := false
	_, readErr := upstream.ScanLines(src, func(line string) bool {
		if line == "[DONE]" || strings.HasPrefix(line, "[DONE]") {
			sawDone = true
			return true // the answer is whole; what comes after it does not count
		}
		payload := line
		if strings.HasPrefix(line, "data:") {
			payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "[DONE]" {
				sawDone = true
				return true
			}
			if payload == "" {
				return false
			}
		}
		// Upstream may send ": ping" comments or event: lines — skip those.
		if !strings.HasPrefix(payload, "{") {
			return false
		}
		var evDoc map[string]any
		if err := json.Unmarshal([]byte(payload), &evDoc); err != nil {
			return false
		}
		if errObj, isErr := evDoc["error"]; isErr {
			msg := ""
			if em, ok := errObj.(map[string]any); ok {
				msg = strAny(em["message"])
			} else {
				msg = strAny(errObj)
			}
			if len(msg) > 300 {
				msg = msg[:300]
			}
			log.Printf("proxy: chat->responses upstream error frame for model %s: %s", model, msg)
			upstreamErrMsg = msg
			sawUpstreamError = true
			return true // stop translating; failed (not completed) below
		}
		choices := toAnySlice(evDoc["choices"])
		if len(choices) == 0 {
			if u, ok := evDoc["usage"].(map[string]any); ok {
				tokens = chatUsageToTokens(u)
			}
			return false
		}
		c0, ok := choices[0].(map[string]any)
		if !ok {
			return false
		}
		delta, _ := c0["delta"].(map[string]any)
		if delta != nil {
			if s, ok := delta["content"].(string); ok && s != "" {
				ensureMsgItem()
				text.WriteString(s)
				ev.emitJSON("response.output_text.delta", map[string]any{
					"type":            "response.output_text.delta",
					"sequence_number": ev.seq,
					"item_id":         msgID,
					"output_index":    msgIndex,
					"content_index":   0,
					"delta":           s,
				})
			}
			if s, ok := delta["reasoning_content"].(string); ok && s != "" {
				ensureReasoningItem()
				reasoning.WriteString(s)
				ev.emitJSON("response.reasoning_summary_text.delta", map[string]any{
					"type":            "response.reasoning_summary_text.delta",
					"sequence_number": ev.seq,
					"item_id":         rsID,
					"output_index":    rsIndex,
					"summary_index":   0,
					"delta":           s,
				})
			}
			for _, tc := range toAnySlice(delta["tool_calls"]) {
				tm, ok := tc.(map[string]any)
				if !ok {
					continue
				}
				idx := intAny(tm["index"])
				// Key by call id (stable across frames); some upstreams
				// (notably the Command Code gateway converter) emit every
				// parallel tool call with index 0, so index alone collides.
				// Frames without an id resolve via the last key seen for
				// their index (chat upstreams resend the id sporadically).
				tkey, fromID := strAny(tm["id"]), true
				if tkey == "" {
					fromID = false
					tkey = byIdx[idx]
				}
				if tkey == "" {
					tkey = fmt.Sprintf("idx:%d", idx)
				}
				stc := tools[tkey]
				if stc == nil {
					stc = &streamToolCall{index: idx, fcID: newRespID("fc_"), outIndex: nextIndex}
					nextIndex++
					tools[tkey] = stc
					toolOrder = append(toolOrder, tkey)
				}
				if fromID {
					byIdx[idx] = tkey
				}
				if id, ok := tm["id"].(string); ok && id != "" {
					stc.id = id
				}
				if fn, ok := tm["function"].(map[string]any); ok {
					if n, ok := fn["name"].(string); ok && n != "" {
						stc.name = n
					}
					if a, ok := fn["arguments"].(string); ok && a != "" {
						stc.args.WriteString(a)
						if !stc.added {
							stc.added = true
							ev.emitJSON("response.output_item.added", map[string]any{
								"type":            "response.output_item.added",
								"sequence_number": ev.seq,
								"output_index":    stc.outIndex,
								"item": map[string]any{
									"type":      "function_call",
									"id":        stc.fcID,
									"call_id":   stc.id,
									"name":      stc.name,
									"arguments": "",
									"status":    "in_progress",
								},
							})
						}
						ev.emitJSON("response.function_call_arguments.delta", map[string]any{
							"type":            "response.function_call_arguments.delta",
							"sequence_number": ev.seq,
							"item_id":         stc.fcID,
							"output_index":    stc.outIndex,
							"delta":           a,
						})
					}
					// A tool call whose name arrives without arguments yet
					// still needs its added event.
					if !stc.added && stc.name != "" {
						stc.added = true
						ev.emitJSON("response.output_item.added", map[string]any{
							"type":            "response.output_item.added",
							"sequence_number": ev.seq,
							"output_index":    stc.outIndex,
							"item": map[string]any{
								"type":      "function_call",
								"id":        stc.fcID,
								"call_id":   stc.id,
								"name":      stc.name,
								"arguments": "",
								"status":    "in_progress",
							},
						})
					}
				}
			}
		}
		if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
			finishReason = fr
		}
		if u, ok := evDoc["usage"].(map[string]any); ok {
			tokens = chatUsageToTokens(u)
		}
		return false
	})

	// Close the reasoning item when reasoning was streamed (before the
	// message close, so output_index order stays stable).
	if rsAdded {
		fullReasoning := reasoning.String()
		ev.emitJSON("response.reasoning_summary_text.done", map[string]any{
			"type":            "response.reasoning_summary_text.done",
			"sequence_number": ev.seq,
			"item_id":         rsID,
			"output_index":    rsIndex,
			"summary_index":   0,
			"text":            fullReasoning,
		})
		if rsPartAdded {
			ev.emitJSON("response.reasoning_summary_part.done", map[string]any{
				"type":            "response.reasoning_summary_part.done",
				"sequence_number": ev.seq,
				"item_id":         rsID,
				"output_index":    rsIndex,
				"summary_index":   0,
				"part": map[string]any{
					"type": "summary_text",
					"text": fullReasoning,
				},
			})
		}
		rsItem := map[string]any{
			"type":   "reasoning",
			"id":     rsID,
			"status": "completed",
			"summary": []any{map[string]any{
				"type":        "summary_text",
				"text":        fullReasoning,
				"annotations": []any{},
			}},
		}
		ev.emitJSON("response.output_item.done", map[string]any{
			"type":            "response.output_item.done",
			"sequence_number": ev.seq,
			"output_index":    rsIndex,
			"item":            rsItem,
		})
		finals = append(finals, finalItem{idx: rsIndex, item: rsItem})
	}

	// Close the text part/item when text was streamed.
	if msgAdded {
		full := text.String()
		ev.emitJSON("response.output_text.done", map[string]any{
			"type":            "response.output_text.done",
			"sequence_number": ev.seq,
			"item_id":         msgID,
			"output_index":    msgIndex,
			"content_index":   0,
			"text":            full,
		})
		if partAdded {
			ev.emitJSON("response.content_part.done", map[string]any{
				"type":            "response.content_part.done",
				"sequence_number": ev.seq,
				"item_id":         msgID,
				"output_index":    msgIndex,
				"content_index":   0,
				"part": map[string]any{
					"type":        "output_text",
					"text":        full,
					"annotations": []any{},
				},
			})
		}
		msgItem := map[string]any{
			"type":   "message",
			"id":     msgID,
			"status": "completed",
			"role":   "assistant",
			"content": []any{map[string]any{
				"type":        "output_text",
				"text":        full,
				"annotations": []any{},
			}},
		}
		ev.emitJSON("response.output_item.done", map[string]any{
			"type":            "response.output_item.done",
			"sequence_number": ev.seq,
			"output_index":    msgIndex,
			"item":            msgItem,
		})
		finals = append(finals, finalItem{idx: msgIndex, item: msgItem})
	}
	// A stream that ends (or fails) before its finish_reason or [DONE] is a
	// truncation. It must never be reported as response.completed: the client
	// would treat a half-written tool call or answer as final.
	truncated := !sawUpstreamError && !sawDone && (readErr != nil || finishReason == "")
	if truncated {
		log.Printf("proxy: chat->responses upstream stream truncated for model %s (read error: %v)", model, readErr)
		flushToolDones("incomplete")
		ev.emitJSON("response.failed", map[string]any{
			"type":            "response.failed",
			"sequence_number": ev.seq,
			"response": map[string]any{
				"id":         respID,
				"object":     "response",
				"created_at": createdAt,
				"model":      model,
				"status":     "failed",
				"output":     finalOutput(),
				"usage":      responsesUsage(tokens),
				"error": map[string]any{
					"code":    "upstream_stream_truncated",
					"message": "upstream stream ended before the response completed",
				},
			},
		})
		return tokens
	}
	flushToolDones("completed")

	if sawUpstreamError {
		// Surface the failure honestly: a response.failed event carries the
		// upstream message downstream instead of an abrupt EOF (which the
		// client reports as "stream closed before response.completed").
		errText := upstreamErrMsg
		if errText == "" {
			errText = "upstream error"
		}
		ev.emitJSON("response.failed", map[string]any{
			"type":            "response.failed",
			"sequence_number": ev.seq,
			"response": map[string]any{
				"id":         respID,
				"object":     "response",
				"created_at": createdAt,
				"model":      model,
				"status":     "failed",
				"output":     finalOutput(),
				"usage":      responsesUsage(tokens),
				"error":      map[string]any{"message": errText},
			},
		})
		return tokens
	}
	status, incompleteReason := chatFinishToStatus(finishReason)
	if reasoning.Len() > 0 {
		log.Printf("proxy: chat->responses preserved %d reasoning bytes for model %s (streaming)", reasoning.Len(), model)
	}
	final := map[string]any{
		"id":         respID,
		"object":     "response",
		"created_at": createdAt,
		"model":      model,
		"status":     status,
		"output":     finalOutput(),
		"usage":      responsesUsage(tokens),
	}
	if incompleteReason != "" {
		final["incomplete_details"] = map[string]any{"reason": incompleteReason}
	}
	ev.emitJSON("response.completed", map[string]any{
		"type":            "response.completed",
		"sequence_number": ev.seq,
		"response":        final,
	})
	return tokens
}

// pipeChatAsResponses serves the reply of a responses→chat auto-translated
// request: the upstream chat reply is converted back to the responses shape.
// Streaming clients get a converted SSE event stream (flushed per frame); a
// non-streaming client gets the JSON result object. Conversion failure passes
// the raw upstream bytes through (debuggable, same as untranslated behavior).
func (s *Server) pipeChatAsResponses(w http.ResponseWriter, resp *http.Response, streaming bool, model string) store.Tokens {
	if streaming {
		defer func() { _ = resp.Body.Close() }()
		// Upstream headers first: this pipe writes its own SSE, so its
		// stream headers win over whatever the upstream declared.
		copyInferenceHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		if flusher, ok := w.(http.Flusher); ok {
			return translateChatStreamToResponses(&flushWriter{w: w, f: flusher}, resp.Body, model)
		}
		return translateChatStreamToResponses(w, resp.Body, model)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes))
	if err != nil {
		writeBadGateway(w, err)
		return store.Tokens{}
	}
	chat, tokens, ok := chatCompletionToResponses(raw, model)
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

// toAnySlice normalizes v to []any (nil when not a list).
func toAnySlice(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return nil
}
