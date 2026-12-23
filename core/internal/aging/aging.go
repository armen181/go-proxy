// Package aging implements tool-result aging (TOOL_RESULT_AGING_REQUIREMENTS.md):
// after the model has acted on a large tool result, replace that result in
// the forwarded body with a compact receipt (size, sha256, rerun instruction,
// head/tail preview). The original bytes are never destroyed; file retention
// is an opt-in (retentionTTLDays > 0) — the default is receipts only, zero
// disk writes (matching codex-router's shipped behavior: ageToolResults is a
// pure in-memory rewrite).
package aging

import (
	"encoding/json"
	"strings"

	"github.com/goproxy/goproxy-core/internal/jsonx"
)

// Defaults (TOOL_RESULT_AGING_REQUIREMENTS.md §2.1).
const (
	DefaultMinBytes = 32 << 10 // 32 KiB floor
	DefaultFrontier = 4        // newest tool results always protected
	PreviewUnits    = 1024     // head/tail preview chars
)

// Stats is what one aging pass did (zeroed when disabled — "off" is
// distinguishable from "on and nothing qualified").
type Stats struct {
	// Evaluated is the number of tool messages considered.
	Evaluated int
	// Aged is the number of tool results rewritten to receipts.
	Aged int
	// BytesBefore / BytesAfter are the total tool-result bytes before/after.
	BytesBefore int64
	BytesAfter  int64
	// BytesSaved is BytesBefore - BytesAfter (always >= 0).
	BytesSaved int64
	// Largest is the size of the largest aged result.
	Largest int64
	// Enabled reports whether the pass ran (vs disabled → zeroed).
	Enabled bool
}

// Options configures one pass.
type Options struct {
	// MinBytes is the size floor for aging (0 → DefaultMinBytes).
	MinBytes int
	// Frontier is the number of newest tool messages always left intact
	// (0 → DefaultFrontier).
	Frontier int
}

// Message is the chat.completions message shape the aging pass operates on
// (a minimal mirror of the wire shape — only the fields aging needs).
type Message struct {
	Role       string `json:"role"`
	Content    any    `json:"content"` // string | []part | nil
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// AgeMessages runs the aging policy over the message array: every tool message
// older than the frontier, larger than MinBytes, textual, and followed by a
// later assistant message gets its content replaced with a receipt. Only
// `content` changes — role and tool_call_id stay intact (the gateway matches
// results by toolCallId). A rewrite that would not save bytes is skipped.
func AgeMessages(msgs []Message, opts Options) ([]Message, Stats) {
	minBytes := opts.MinBytes
	if minBytes <= 0 {
		minBytes = DefaultMinBytes
	}
	frontier := opts.Frontier
	if frontier <= 0 {
		frontier = DefaultFrontier
	}
	var st Stats
	st.Enabled = true

	// 1. actedAfter[i] = true when any LATER message is assistant-authored
	// (has tool_calls or non-empty content) — the model acted on it.
	actedAfter := make([]bool, len(msgs))
	modelActed := false
	for i := len(msgs) - 1; i >= 0; i-- {
		actedAfter[i] = modelActed
		if msgs[i].Role == "assistant" && (len(msgs[i].ToolCalls) > 0 || contentLen(msgs[i].Content) > 0) {
			modelActed = true
		}
	}

	// 2. Collect tool message indices; protect the LAST `frontier` of them.
	var toolIdx []int
	for i := range msgs {
		if msgs[i].Role == "tool" {
			toolIdx = append(toolIdx, i)
		}
	}
	protect := map[int]bool{}
	// Protect the LAST `frontier` tool messages. Use min(frontier, len) so the
	// exactly-frontier case (len == frontier) protects ALL of them — the spec's
	// "the last N are always intact" (R1.3), not only when there are more than N.
	k := frontier
	if k > len(toolIdx) {
		k = len(toolIdx)
	}
	for _, i := range toolIdx[len(toolIdx)-k:] {
		protect[i] = true
	}

	// 3. Tool name map: assistant tool_calls id → name (receipt says which
	// call to repeat).
	callNames := map[string]string{}
	for i := range msgs {
		if msgs[i].Role != "assistant" {
			continue
		}
		for _, tc := range msgs[i].ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				callNames[tc.ID] = tc.Function.Name
			}
		}
	}

	// 4. Age eligible candidates.
	for _, i := range toolIdx {
		m := &msgs[i]
		st.Evaluated++
		if protect[i] {
			continue
		}
		text := toolResultText(m)
		if text == "" {
			continue // non-textual / empty
		}
		size := int64(len([]byte(text)))
		if size <= int64(minBytes) {
			continue
		}
		if !actedAfter[i] {
			continue // model never saw it
		}
		name := callNames[m.ToolCallID]
		if name == "" {
			name = m.Name
		}
		receipt := BuildReceipt(text, name)
		receiptBytes := int64(len([]byte(receipt)))
		if receiptBytes >= size {
			continue // no savings
		}
		st.BytesBefore += size
		st.BytesAfter += receiptBytes
		st.BytesSaved += size - receiptBytes
		st.Aged++
		if size > st.Largest {
			st.Largest = size
		}
		m.Content = receipt
	}
	return msgs, st
}

// MaybeAge is the body-rewrite entry point used by the proxy hook
// (TOOL_RESULT_AGING_REQUIREMENTS.md §3.2): it parses a chat.completions
// request body, runs AgeMessages over its `messages`, and — when at least one
// tool result was aged — re-marshals the messages back into the body keeping
// EVERY other top-level field intact (model, stream, tools, …) via a raw
// round-trip like the vision bridge's marshalDoc.
//
// For each aged message, retain(originalText) is called with the PRE-receipt
// text — the retention hook (receipts-only default: a no-op returning true).
//
// When nothing qualified the ORIGINAL body is returned byte-identical with
// changed=false. On any parse failure the original body is returned unchanged
// (aging must never corrupt or fail a turn).
func MaybeAge(body []byte, opts Options, retain func(text string) bool) (out []byte, st Stats, changed bool) {
	if retain == nil {
		retain = func(string) bool { return true }
	}
	var doc struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, Stats{}, false
	}
	// Snapshot the originals BEFORE aging (AgeMessages rewrites the backing
	// array in place).
	originals := make([]string, len(doc.Messages))
	for i := range doc.Messages {
		originals[i] = toolResultText(&doc.Messages[i])
	}
	msgs, st := AgeMessages(doc.Messages, opts)
	if st.Aged == 0 {
		return body, st, false // byte-identical; "on and nothing qualified"
	}
	// Retention hook: park the ORIGINALS of the aged tool messages only.
	// When retention is ENABLED but a write fails or the store is at cap,
	// retain returns false — in that case the receipt must NOT ship, because
	// the original would be destroyed with no retained copy (R3.3/R3.8: the
	// eligible result passes through uncompacted). The other results are still
	// shortened: taking all receipts back would change the prompt the provider
	// has in its cache. When retention is OFF retain is a no-op returning true.
	aged := make([]bool, len(msgs))
	for i := range msgs {
		orig := originals[i]
		if orig == "" || msgs[i].Role != "tool" {
			continue
		}
		after := msgs[i].Content
		if rcpt, ok := after.(string); ok && rcpt != orig {
			if aged[i] = retain(orig); !aged[i] {
				st.Aged--
				st.BytesBefore -= int64(len(orig))
				st.BytesAfter -= int64(len(rcpt))
				st.BytesSaved -= int64(len(orig) - len(rcpt))
			}
		}
	}
	if st.Aged == 0 {
		return body, st, false
	}
	// Only the content of the aged messages is replaced: Message knows a part of
	// the fields, and dropping the others (reasoning_content, cache_control)
	// makes providers refuse the request or miss their cache.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return body, st, false
	}
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(top["messages"], &raw); err != nil || len(raw) != len(msgs) {
		return body, st, false
	}
	for i := range msgs {
		if !aged[i] {
			continue
		}
		receipt, _ := msgs[i].Content.(string)
		content, err := jsonx.Marshal(receipt)
		if err != nil {
			return body, st, false
		}
		raw[i]["content"] = content
	}
	msgsJSON, err := jsonx.Marshal(raw)
	if err != nil {
		return body, st, false
	}
	top["messages"] = msgsJSON
	out, err = jsonx.Marshal(top)
	if err != nil {
		return body, st, false
	}
	return out, st, true
}

// contentLen returns the byte-ish length of a content value (string or parts).
func contentLen(c any) int {
	switch v := c.(type) {
	case string:
		return len(v)
	case []any:
		n := 0
		for _, p := range v {
			if m, ok := p.(map[string]any); ok {
				if t, _ := m["text"].(string); t != "" {
					n += len(t)
				}
			}
		}
		return n
	default:
		return 0
	}
}

// toolResultText extracts the textual content of a tool message: a string
// content, or the joined text of [{type:"text",text}] parts. A part list that
// contains ANY non-text (binary) part returns "" → the whole result is skipped
// (R1.5): aging replaces the content array with a single string, which would
// destroy non-text parts, so mixed text+binary results are never aged.
func toolResultText(m *Message) string {
	switch v := m.Content.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, p := range v {
			pm, ok := p.(map[string]any)
			if !ok {
				return "" // malformed part → skip the result
			}
			if t, _ := pm["type"].(string); t != "text" {
				return "" // binary/non-text part present → skip the result
			}
			s, _ := pm["text"].(string)
			sb.WriteString(s)
		}
		return sb.String()
	default:
		return ""
	}
}
