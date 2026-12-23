package proxy

import (
	"bytes"
	"encoding/json"
	"log"
	"strings"
)

// sanitizeChatBody repairs a chat.completions body so every assistant
// tool_calls is immediately followed by tool messages covering each
// tool_call_id (the upstream 400 shape). It merges split parallel calls,
// drops orphan tool_calls / orphan tool outputs, and normalizes ids, args
// and tool content. Returns changed=true when the body was rewritten and
// must be forwarded in its sanitized form.
func sanitizeChatBody(body []byte, model string) ([]byte, bool) {
	// Fast path: the sanitizer only acts on tool roles, tool_calls and their
	// ids, and all of them spell "tool" in the body. A body without that
	// substring (and without \u escapes, which could spell it) has no tool
	// flow to repair, so it is returned as received without a full decode.
	if !bytes.Contains(body, []byte(`\u`)) && !bytes.Contains(body, []byte("tool")) {
		return body, false
	}
	env, err := parseEnvelope(body)
	if err != nil {
		return body, false
	}
	rawMsgs, err := chatMessagesOf(env)
	if err != nil || len(rawMsgs) == 0 {
		return body, false
	}
	raw := make([]any, len(rawMsgs))
	for i, m := range rawMsgs {
		if json.Unmarshal(m, &raw[i]) != nil {
			return body, false
		}
	}
	// sanitizeChatMessages mutates raw's maps in place, so comparing raw with
	// its output after the fact can never detect a change; it reports one.
	fixed, changed := sanitizeChatMessages(raw, model)
	if !changed {
		return body, false
	}
	// Only the messages are re-encoded; the other top-level values and the
	// key order are kept as received.
	nb, err := encodeChatHistory(env, fixed, nil)
	if err != nil {
		return body, false
	}
	return nb, true
}

// isAssistantToolCalls reports whether m is an assistant message carrying a
// non-empty tool_calls array.
func isAssistantToolCalls(m any) bool {
	mm, ok := m.(map[string]any)
	if !ok || strAny(mm["role"]) != "assistant" {
		return false
	}
	tcs, ok := mm["tool_calls"].([]any)
	return ok && len(tcs) > 0
}

// isAssistantMsg reports whether m is any assistant message (plain text or
// tool_calls).
func isAssistantMsg(m any) bool {
	mm, ok := m.(map[string]any)
	return ok && strAny(mm["role"]) == "assistant"
}

// mergeableAssistants reports whether two consecutive assistant messages
// should be fused into one turn: at least one side carries tool_calls
// (a split tool turn). Pure text+text pairs are NOT merged so non-tool
// flows pass through untouched.
func mergeableAssistants(prev, cur any) bool {
	if !isAssistantMsg(prev) || !isAssistantMsg(cur) {
		return false
	}
	return isAssistantToolCalls(prev) || isAssistantToolCalls(cur)
}

// mergeAssistants fuses two consecutive assistant messages of one split
// turn: tool_calls concatenate, text/reasoning_concat content concatenates
// with "\n" (a null/empty side yields the other side; both empty → null,
// the canonical OpenAI tool-call message shape).
func mergeAssistants(prev, cur map[string]any, model string) map[string]any {
	prevTCs, _ := prev["tool_calls"].([]any)
	curTCs, _ := cur["tool_calls"].([]any)
	if len(prevTCs)+len(curTCs) > 0 {
		prev["tool_calls"] = append(prevTCs, curTCs...)
	}
	prev["content"] = mergeAssistantText(prev["content"], cur["content"])
	if rc := mergeAssistantText(prev["reasoning_content"], cur["reasoning_content"]); rc != nil {
		prev["reasoning_content"] = rc
	} else {
		delete(prev, "reasoning_content")
	}
	// Drop a nulled-out content key mismatch: a fused turn with neither
	// text nor calls is just an empty assistant (kept; the linkage walk
	// below decides orphans).
	log.Printf("proxy: sanitized chat for model %s: merged split assistant turn (%d+%d tool_calls)", model, len(prevTCs), len(curTCs))
	return prev
}

// mergeAssistantText combines two assistant content/reasoning values:
// non-empty strings join with "\n"; a single non-empty side wins; both
// empty (null/""/missing) → nil. Text parts count as their text.
func mergeAssistantText(a, b any) any {
	sa, sb := stringifyToolOutput(a), stringifyToolOutput(b)
	switch {
	case sa != "" && sb != "":
		return sa + "\n" + sb
	case sa != "":
		return sa
	case sb != "":
		return sb
	default:
		return nil
	}
}

// normalizeAssistantToolCall fills the fields the upstream requires on a
// tool_call entry: a non-empty id, a function object, and string arguments.
// It returns the call's id and name.
func normalizeAssistantToolCall(tm map[string]any, model string) (id, name string, changed bool) {
	id = strAny(tm["id"])
	if id == "" {
		// An empty id can never match a tool output.
		id = newRespID("call_")
		tm["id"] = id
		changed = true
		log.Printf("proxy: sanitized chat for model %s: synthesized empty tool_call id", model)
	}
	fn, _ := tm["function"].(map[string]any)
	if fn == nil {
		fn = map[string]any{}
		tm["function"] = fn
		changed = true
	}
	if _, ok := fn["arguments"].(string); !ok {
		fn["arguments"] = normalizeChatArgs(fn["arguments"])
		changed = true
	} else if fn["arguments"] == "" {
		fn["arguments"] = "{}"
		changed = true
	}
	return id, strAny(fn["name"]), changed
}

// synthesizedToolResult builds the explicit "no result recorded" tool message
// that keeps every declared assistant call paired. Dropping the call instead
// would erase the tool turn from history; leaving it unpaired makes the
// upstream reject the request (Command Code: 502 `Tool result is missing for
// tool call …`; OpenAI-shaped gateways: 400).
func synthesizedToolResult(id, name string) map[string]any {
	tm := map[string]any{
		"role":         "tool",
		"tool_call_id": id,
		"content":      "Error: [goproxy] no tool result was recorded for this tool call; execution status unknown.",
	}
	if name != "" {
		tm["name"] = name
	}
	return tm
}

// mediaCarrierHeader opens the user message that carries the pictures of a
// tool turn (opencode does the same: the tool message keeps the text, the
// pictures go to a user message right after the turn).
const mediaCarrierHeader = "Attached media from tool result:"

// mediaPlaceholder is the tool message text of a picture-only result.
const mediaPlaceholder = "Media attached in the following user message."

// isImagePart reports whether a content part is a chat image part.
func isImagePart(p any) bool {
	pm, ok := p.(map[string]any)
	return ok && strAny(pm["type"]) == "image_url"
}

// hasImagePart reports whether a tool content array carries any picture.
func hasImagePart(parts []any) bool {
	for _, p := range parts {
		if isImagePart(p) {
			return true
		}
	}
	return false
}

// splitToolMedia turns a tool content array that holds pictures into the
// tool message text and the picture parts (kept unchanged, in order). Text
// parts join with newlines; a part that is neither text nor picture keeps
// its JSON as one line, as the whole array was rendered before.
func splitToolMedia(parts []any) (text string, media []any) {
	var lines []string
	for _, p := range parts {
		pm, ok := p.(map[string]any)
		switch {
		case ok && isImagePart(p):
			media = append(media, p)
		case ok && strAny(pm["type"]) == "text":
			if t, isStr := pm["text"].(string); isStr {
				lines = append(lines, t)
				continue
			}
			lines = append(lines, stringifyToolOutput(p))
		default:
			lines = append(lines, stringifyToolOutput(p))
		}
	}
	text = strings.Join(lines, "\n")
	if strings.TrimSpace(text) == "" {
		text = mediaPlaceholder
	}
	return text, media
}

// mediaCarrier builds the user message that holds a tool turn's pictures.
func mediaCarrier(media []any) map[string]any {
	content := make([]any, 0, len(media)+1)
	content = append(content, map[string]any{"type": "text", "text": mediaCarrierHeader})
	content = append(content, media...)
	return map[string]any{"role": "user", "content": content}
}

// sanitizeChatMessages enforces the upstream tool-flow invariant over a chat
// message list:
//
//  1. consecutive assistant tool_calls messages are merged into one (fixes
//     the split-parallel shape [assistant(A), assistant(B), tool(A),
//     tool(B)] → [assistant(A,B), tool(A), tool(B)]);
//  2. every assistant tool_calls message is closed by tool messages for each
//     of its ids: a result the history lacks is SYNTHESIZED as an explicit
//     error result, so the outcome stays visible to the model instead of the
//     call silently disappearing from history;
//  3. tool messages with no matching preceding call (orphan outputs) are
//     preserved as a user carrier instead of being dropped;
//  4. ids/args/content are normalized (empty args → "{}", non-string tool
//     content stringified, empty tool_call_id synthesized).
//
// Non-tool flows pass through untouched: pure text assistants are never
// merged with each other, only into an adjacent tool_calls turn.
//
// changed reports whether ANY mutation, merge, drop or synthesis happened,
// including in-place normalizations of the input maps.
func sanitizeChatMessages(msgs []any, model string) (out []any, changed bool) {
	// Pass 1: merge consecutive assistant messages when at least one side
	// carries tool_calls. This covers BOTH split shapes the upstream
	// rejects in thinking mode (verified live against deepseek-flash):
	//   [assistant(A), assistant(B), tool(A), tool(B)] (parallel calls
	//   emitted as separate messages), and
	//   [assistant(text), assistant(calls), tool] (a turn's preamble text
	//   split from its tool_calls — even with content:null and no
	//   reasoning involved the split alone 400s; merged, it 200s).
	// In Responses terms a message directly preceding call(s) with no
	// output/user between is that turn's preamble, so fusing preserves
	// meaning. Pure [text, text] pairs are left alone (no tool flow).
	merged := make([]any, 0, len(msgs))
	for _, m := range msgs {
		if n := len(merged); n > 0 && mergeableAssistants(merged[n-1], m) {
			merged[n-1] = mergeAssistants(merged[n-1].(map[string]any), m.(map[string]any), model)
			changed = true
			continue
		}
		merged = append(merged, m)
	}
	// Pass 2: linkage walk. pendingNames holds the unanswered ids of the
	// open assistant turn (declaration order preserved by pendingOrder);
	// openIdx is its index in out (-1 when none open).
	out = make([]any, 0, len(merged))
	var pendingOrder []string
	pendingNames := map[string]string{}
	openIdx := -1
	synthesized := 0
	orphanTools := 0
	// turnMedia collects the pictures of the open turn's tool messages; they
	// go to one carrier after the turn's last tool message.
	var turnMedia []any
	emitCarrier := func() {
		if len(turnMedia) > 0 {
			out = append(out, mediaCarrier(turnMedia))
			turnMedia = nil
			changed = true
		}
	}
	flushOpen := func() {
		if openIdx < 0 {
			emitCarrier()
			return
		}
		// Matched results already sit directly after the assistant message;
		// synthesized ones append at the end of the open turn, so every
		// declared call is paired before the next message lands.
		for _, id := range pendingOrder {
			if name, ok := pendingNames[id]; ok {
				out = append(out, synthesizedToolResult(id, name))
				synthesized++
				changed = true
			}
		}
		openIdx = -1
		pendingOrder = pendingOrder[:0]
		pendingNames = map[string]string{}
		emitCarrier()
	}
	for _, m := range merged {
		mm, ok := m.(map[string]any)
		if !ok {
			flushOpen()
			out = append(out, m)
			continue
		}
		role := strAny(mm["role"])
		switch {
		case role == "assistant" && isAssistantToolCalls(m):
			// A new tool turn implicitly closes the previous one: any still
			// pending calls from it get their synthesized results.
			flushOpen()
			for _, tc := range mm["tool_calls"].([]any) {
				if tm, ok := tc.(map[string]any); ok {
					id, name, mutated := normalizeAssistantToolCall(tm, model)
					if mutated {
						changed = true
					}
					pendingOrder = append(pendingOrder, id)
					pendingNames[id] = name
				}
			}
			out = append(out, m)
			openIdx = len(out) - 1
		case role == "tool":
			id := strAny(mm["tool_call_id"])
			if id == "" {
				id, _ = mm["toolCallId"].(string)
				if id != "" {
					mm["tool_call_id"] = id
					changed = true
				}
			}
			if openIdx >= 0 && id != "" {
				if _, ok := pendingNames[id]; ok {
					delete(pendingNames, id)
					// Normalize tool content to a string (never null). A
					// picture-carrying array keeps its text here and its
					// pictures move to the turn's carrier.
					if parts, isArr := mm["content"].([]any); isArr && hasImagePart(parts) {
						text, media := splitToolMedia(parts)
						mm["content"] = text
						turnMedia = append(turnMedia, media...)
						changed = true
						out = append(out, mm)
						continue
					}
					switch mm["content"].(type) {
					case string:
					case nil:
						mm["content"] = ""
						changed = true
					default:
						mm["content"] = stringifyToolOutput(mm["content"])
						changed = true
					}
					out = append(out, mm)
					// The turn stays open: more tool messages for the same
					// assistant may follow (parallel calls).
					continue
				}
			}
			orphanTools++
			changed = true
			// A standalone tool message with no matching open call would
			// make the upstream reject the whole request; carry the outcome
			// in a user message so the model still sees it.
			label := id
			if label == "" {
				label = "unknown"
			}
			if name := strAny(mm["name"]); name != "" {
				label = name + " (" + label + ")"
			}
			body := stringifyToolOutput(mm["content"])
			var orphanMedia []any
			if parts, isArr := mm["content"].([]any); isArr && hasImagePart(parts) {
				body, orphanMedia = splitToolMedia(parts)
			}
			out = append(out, map[string]any{
				"role":    "user",
				"content": "[tool result without adjacent tool call: " + label + "]\n" + body,
			})
			if len(orphanMedia) > 0 {
				out = append(out, mediaCarrier(orphanMedia))
			}
		default:
			// Any other message (user/system/plain assistant) closes an
			// open tool turn; uncovered calls get synthesized results.
			flushOpen()
			out = append(out, m)
		}
	}
	flushOpen()
	if synthesized > 0 {
		log.Printf("proxy: sanitized chat for model %s: synthesized %d missing tool result(s)", model, synthesized)
	}
	if orphanTools > 0 {
		log.Printf("proxy: sanitized chat for model %s: carried %d orphan tool outcome(s) as user messages", model, orphanTools)
	}
	return out, changed
}
