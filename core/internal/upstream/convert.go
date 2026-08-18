package upstream

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// This file ports the Command Code gateway wire conversion from
// /home/armen/commandcode-proxy/convert_reverse.py (see
// COMMANDCODE_INTERNAL_API.md for the protocol).
//
// The gateway speaks a proprietary envelope on POST /alpha/generate:
//
//	{ config, memory, taste, skills, permissionMode, threadId, mode,
//	  params: { model, messages, tools, system, max_tokens, stream, ... } }
//
// opencode (and any OpenAI-compatible client) speaks chat.completions. The
// conversions here bridge the two, exactly like the Python reverse proxy and
// the opencode plugin.

// gatewayConfig is the config envelope the gateway requires. The date is a
// stable empty string so the prompt-prefix cache can engage across turns
// (a changing date would bust the cache).
type gatewayConfig struct {
	WorkingDir    string   `json:"workingDir"`
	Date          string   `json:"date"`
	Environment   string   `json:"environment"`
	Structure     []any    `json:"structure"`
	IsGitRepo     bool     `json:"isGitRepo"`
	CurrentBranch string   `json:"currentBranch"`
	MainBranch    string   `json:"mainBranch"`
	GitStatus     string   `json:"gitStatus"`
	RecentCommits []string `json:"recentCommits"`
}

// gatewayMessage is one wire message: content is always a list of typed
// parts; tool calls and results live inside content.
type gatewayMessage struct {
	Role    string        `json:"role"`
	Content []gatewayPart `json:"content"`
}

// gatewayPart is a typed content part.
type gatewayPart struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	Image      string `json:"image,omitempty"`
	MimeType   string `json:"mimeType,omitempty"`
	ToolCallID string `json:"toolCallId,omitempty"`
	// ToolName is always serialized (even when empty): the gateway rejects
	// tool-result parts that lack the field entirely.
	ToolName string          `json:"toolName"`
	Input    json.RawMessage `json:"input,omitempty"`
	Output   json.RawMessage `json:"output,omitempty"`
}

// neutralSystemPrompt is sent as the system prompt when the caller sends none.
// An empty system field makes the gateway splice in the Command Code CLI's own
// agent preamble (measured 7.6k prompt tokens vs 92 with a system prompt).
const neutralSystemPrompt = "You are a helpful assistant."

// defaultMaxOutputTokens is applied when the caller sends no max_tokens. The
// gateway has no default of its own, so omitting it leaves the CLI's ceiling
// in force.
const defaultMaxOutputTokens = 64000

// gatewayTool is a gateway tool definition.
type gatewayTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// gatewayBody is the full /alpha/generate envelope.
type gatewayBody struct {
	Config         gatewayConfig `json:"config"`
	Memory         any           `json:"memory"`
	Taste          any           `json:"taste"`
	Skills         any           `json:"skills"`
	PermissionMode string        `json:"permissionMode"`
	ThreadID       string        `json:"threadId"`
	Mode           string        `json:"mode"`
	Params         gatewayParams `json:"params"`
}

type gatewayParams struct {
	Model           string           `json:"model"`
	Messages        []gatewayMessage `json:"messages"`
	Tools           []gatewayTool    `json:"tools,omitempty"`
	System          string           `json:"system,omitempty"`
	MaxTokens       int              `json:"max_tokens,omitempty"`
	Temperature     *float64         `json:"temperature,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
	Stream          bool             `json:"stream"`
}

// openAIMessage mirrors the chat.completions message shape we parse.
type openAIMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"` // string | []part | nil
	ToolCallID string `json:"tool_call_id"`
	// Name is the tool name some callers carry on a tool (result) message.
	Name      string `json:"name"`
	ToolCalls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// StableThreadID derives a deterministic UUID v4 from the conversation seed
// (model + system prompt + first user turn), constant for the lifetime of an
// opencode conversation but distinct across conversations. The gateway ties
// server-side session/cache state to the threadId, so a stable id lets the
// prompt-prefix cache engage across turns.
func StableThreadID(body []byte) (string, error) {
	var doc struct {
		Model    string          `json:"model"`
		Messages []openAIMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", err
	}
	var seed []string
	seed = append(seed, doc.Model)
	for _, m := range doc.Messages {
		if m.Role != "system" && m.Role != "user" {
			continue
		}
		seed = append(seed, contentText(m.Content))
		if m.Role == "user" {
			break // seed = system prompt + first user turn only
		}
	}
	digest := sha256.Sum256([]byte(strings.Join(seed, "\x00")))
	// Force RFC 4122 version 4 + variant bits.
	digest[6] = (digest[6] & 0x0F) | 0x40
	digest[8] = (digest[8] & 0x3F) | 0x80
	return fmt.Sprintf(
		"%08x-%04x-%04x-%04x-%012x",
		digest[0:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16],
	), nil
}

// contentText flattens a message content (string or parts) into text.
func contentText(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, p := range v {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := pm["text"].(string); ok {
				b.WriteString(t)
				continue
			}
			if img, ok := pm["image_url"].(map[string]any); ok {
				if u, ok := img["url"].(string); ok {
					b.WriteString(u)
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

// ConvertOpenAIRequest converts a chat.completions request body into the
// gateway envelope (marshaled JSON). It returns the gateway body bytes and
// the stable thread id (for the x-session-id header).
func ConvertOpenAIRequest(body []byte) ([]byte, string, error) {
	var doc struct {
		Model           string          `json:"model"`
		Messages        []openAIMessage `json:"messages"`
		Tools           []any           `json:"tools"`
		MaxTokens       int             `json:"max_tokens"`
		Temperature     *float64        `json:"temperature"`
		ReasoningEffort string          `json:"reasoning_effort"`
		Stream          bool            `json:"stream"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, "", err
	}

	threadID, err := StableThreadID(body)
	if err != nil {
		return nil, "", err
	}

	msg, hasSystem := convertMessages(doc.Messages)
	gb := gatewayBody{
		Config: gatewayConfig{
			WorkingDir:    "/",
			Date:          "",
			Environment:   "linux",
			Structure:     []any{},
			IsGitRepo:     false,
			CurrentBranch: "",
			MainBranch:    "main",
			GitStatus:     "",
			RecentCommits: []string{},
		},
		Memory:         nil,
		Taste:          nil,
		Skills:         nil,
		PermissionMode: "default",
		ThreadID:       threadID,
		Mode:           "agent",
		Params: gatewayParams{
			Model:    doc.Model,
			Messages: msg,
			Stream:   true,
		},
	}
	// No caller system prompt → send the neutral one, never an empty system
	// (an empty system makes the gateway splice in its own CLI preamble).
	if !hasSystem {
		gb.Params.System = neutralSystemPrompt
	}
	if doc.MaxTokens > 0 {
		gb.Params.MaxTokens = doc.MaxTokens
	} else {
		// The gateway has no max_tokens default of its own; send the CLI's
		// 64k ceiling so the caller's turn is not capped by whatever the
		// gateway's default happens to be (codex-router parity).
		gb.Params.MaxTokens = defaultMaxOutputTokens
	}
	if doc.Temperature != nil {
		gb.Params.Temperature = doc.Temperature
	}
	if doc.ReasoningEffort != "" {
		gb.Params.ReasoningEffort = doc.ReasoningEffort
	}
	if tools := convertTools(doc.Tools); len(tools) > 0 {
		gb.Params.Tools = tools
	}

	out, err := json.Marshal(gb)
	if err != nil {
		return nil, "", err
	}
	return out, threadID, nil
}

// convertMessages maps OpenAI messages to gateway wire messages. System
// messages are folded into the first user turn (the gateway assembles its own
// system prompt server-side). The returned hasSystem reports whether any
// system message was present, so the caller can send the neutral prompt when
// there is none (the gateway splices its own CLI preamble otherwise).
func convertMessages(msgs []openAIMessage) ([]gatewayMessage, bool) {
	out := make([]gatewayMessage, 0, len(msgs))
	hasSystem := false
	// toolNames remembers assistant tool_call ids → names so tool results can
	// carry the name (the gateway schema wants it on the result too, and a
	// tool message often only names the call id).
	toolNames := make(map[string]string)
	for _, m := range msgs {
		switch m.Role {
		case "system":
			hasSystem = true
			text := contentText(m.Content)
			if len(out) > 0 && out[len(out)-1].Role == "user" {
				prependSystem(&out[len(out)-1], text)
			} else {
				out = append(out, gatewayMessage{
					Role:    "user",
					Content: []gatewayPart{{Type: "text", Text: text}},
				})
			}
		case "user":
			out = append(out, gatewayMessage{Role: "user", Content: convertUserParts(m.Content)})
		case "assistant":
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					toolNames[tc.ID] = tc.Function.Name
				}
			}
			out = append(out, gatewayMessage{Role: "assistant", Content: convertAssistantParts(m)})
		case "tool":
			parts := convertToolResultParts(m, toolNames)
			if len(out) > 0 && out[len(out)-1].Role == "tool" {
				// Consecutive tool results belong to one gateway tool message
				// (codex-router parity): separate messages would read to the
				// model as a series of distinct turns.
				out[len(out)-1].Content = append(out[len(out)-1].Content, parts...)
			} else {
				out = append(out, gatewayMessage{Role: "tool", Content: parts})
			}
		}
	}
	return out, hasSystem
}

func convertUserParts(c any) []gatewayPart {
	parts := []gatewayPart{}
	content, ok := c.([]any)
	if !ok {
		if s, ok := c.(string); ok {
			parts = append(parts, gatewayPart{Type: "text", Text: s})
		}
		return parts
	}
	for _, p := range content {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		switch pm["type"] {
		case "text":
			parts = append(parts, gatewayPart{Type: "text", Text: strAny(pm["text"])})
		case "image_url":
			var url string
			if img, ok := pm["image_url"].(map[string]any); ok {
				url = strAny(img["url"])
			}
			parts = append(parts, gatewayPart{Type: "image", Image: url, MimeType: mediaTypeForImage(url)})
		}
	}
	return parts
}

// mediaTypeForImage derives an image media type from a data: URL prefix or the
// file extension, so the gateway does not receive a hardcoded (and often
// wrong) image/png. Falls back to "image/png" only when nothing is derivable.
func mediaTypeForImage(url string) string {
	if url == "" {
		return "image/png"
	}
	// data:image/png;base64,... → image/png
	if i := strings.Index(url, ":"); i >= 0 {
		rest := url[i+1:]
		if j := strings.IndexAny(rest, ";,"); j >= 0 {
			mt := rest[:j]
			if strings.HasPrefix(mt, "image/") {
				return mt
			}
		}
	}
	// .png / .jpg / .jpeg / .gif / .webp → image/*
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".gif", ".webp"} {
		if idx := strings.Index(url, ext); idx >= 0 {
			// The extension counts when it ends the URL or is followed by a
			// query/fragment (e.g. https://x.com/a.png?size=1).
			if idx+len(ext) >= len(url) || url[idx+len(ext)] == '?' || url[idx+len(ext)] == '#' {
				kind := ext[1:]
				if kind == "jpg" {
					kind = "jpeg"
				}
				return "image/" + kind
			}
		}
	}
	return "image/png"
}

func convertAssistantParts(m openAIMessage) []gatewayPart {
	parts := []gatewayPart{}
	if s, ok := m.Content.(string); ok && s != "" {
		parts = append(parts, gatewayPart{Type: "text", Text: s})
	} else if content, ok := m.Content.([]any); ok {
		for _, p := range content {
			pm, ok := p.(map[string]any)
			if !ok || pm["type"] != "text" {
				continue
			}
			parts = append(parts, gatewayPart{Type: "text", Text: strAny(pm["text"])})
		}
	}
	for _, tc := range m.ToolCalls {
		args := json.RawMessage("{}")
		if tc.Function.Arguments != "" {
			args = json.RawMessage(tc.Function.Arguments)
		}
		parts = append(parts, gatewayPart{
			Type:       "tool-call",
			ToolCallID: tc.ID,
			ToolName:   tc.Function.Name,
			Input:      args,
		})
	}
	return parts
}

// toolResultOutput renders one tool result as the gateway's tagged output
// object. A failed tool is reported with type "error-text" so the turn does
// not read as if the tool had succeeded with that text. The failure signal:
// opencode prefixes failed tool results with "Error:" (also used for tool
// lookup failures, parse failures and exceptions); the Anthropic-shaped
// {"is_error": true} marker is honored too.
func toolResultOutput(text string) json.RawMessage {
	kind := "text"
	lower := strings.ToLower(strings.TrimSpace(text))
	if strings.HasPrefix(lower, "error:") || strings.Contains(lower, `"is_error":true`) {
		kind = "error-text"
	}
	return json.RawMessage(mustJSON(map[string]any{"type": kind, "value": text}))
}

func convertToolResultParts(m openAIMessage, toolNames map[string]string) []gatewayPart {
	name := m.Name
	if name == "" {
		name = toolNames[m.ToolCallID]
	}
	parts := []gatewayPart{}
	content, ok := m.Content.([]any)
	if !ok {
		text := contentText(m.Content)
		parts = append(parts, gatewayPart{
			Type:       "tool-result",
			ToolCallID: m.ToolCallID,
			ToolName:   name,
			Output:     toolResultOutput(text),
		})
		return parts
	}
	for _, p := range content {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		text := strAny(pm["text"])
		parts = append(parts, gatewayPart{
			Type:       "tool-result",
			ToolCallID: m.ToolCallID,
			ToolName:   name,
			Output:     toolResultOutput(text),
		})
	}
	return parts
}

func convertTools(tools []any) []gatewayTool {
	out := make([]gatewayTool, 0, len(tools))
	for _, t := range tools {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := tm["function"].(map[string]any)
		if !ok {
			continue
		}
		name := strAny(fn["name"])
		if name == "" {
			continue
		}
		schema := json.RawMessage(mustJSON(map[string]any{"type": "object", "properties": map[string]any{}}))
		if p, ok := fn["parameters"]; ok {
			schema = json.RawMessage(mustJSON(p))
		}
		out = append(out, gatewayTool{
			Name:        name,
			Description: strAny(fn["description"]),
			InputSchema: schema,
		})
	}
	return out
}

// prependSystem folds a system prompt into the first user turn's first text
// part (matching convert_reverse.py's _prepend_system).
func prependSystem(msg *gatewayMessage, system string) {
	for i := range msg.Content {
		if msg.Content[i].Type == "text" {
			msg.Content[i].Text = "[System instructions] " + system + "\n\n" + msg.Content[i].Text
			return
		}
	}
	msg.Content = append(msg.Content, gatewayPart{Type: "text", Text: "[System instructions] " + system})
}

func strAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// ---- Gateway NDJSON → OpenAI SSE ----

// commandFinishReason maps gateway finishReason values to OpenAI
// finish_reason values.
var commandFinishMap = map[string]string{
	"tool-calls": "tool_calls",
	"max_tokens": "length",
	"end_turn":   "stop",
}

// CommandStreamConverter buffers gateway NDJSON lines and emits OpenAI
// chat.completions chunk maps. The gateway stream is NDJSON (one JSON object
// per line, no data: prefix); the converter tolerates both.
type CommandStreamConverter struct {
	buf      []byte
	started  bool
	finished bool
}

// Feed processes a chunk of raw bytes and returns any complete OpenAI chunk
// dicts.
func (c *CommandStreamConverter) Feed(data []byte) []map[string]any {
	c.buf = append(c.buf, data...)
	events := make([]map[string]any, 0, 8)
	for {
		idx := indexByte(c.buf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(string(c.buf[:idx]))
		c.buf = c.buf[idx+1:]
		if line == "" {
			continue
		}
		payload := line
		if strings.HasPrefix(payload, "data:") {
			payload = strings.TrimSpace(payload[len("data:"):])
		}
		if payload == "[DONE]" {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			continue
		}
		events = append(events, c.emitEvent(ev)...)
	}
	return events
}

// Finish flushes buffered data and guarantees a terminal finish chunk (the
// AI SDK errors if the stream ends without one).
func (c *CommandStreamConverter) Finish() []map[string]any {
	events := c.Feed(nil)
	if !c.finished {
		events = append(events, c.finishChunk("stop"))
		c.finished = true
	}
	c.buf = nil
	return events
}

// FeedLine processes one NDJSON line (used by the model probe and the
// proxy's stream converter).
func (c *CommandStreamConverter) FeedLine(line string) []map[string]any {
	payload := line
	if strings.HasPrefix(payload, "data:") {
		payload = strings.TrimSpace(payload[len("data:"):])
	}
	if payload == "[DONE]" || payload == "" {
		return nil
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		return nil
	}
	return c.emitEvent(ev)
}

func (c *CommandStreamConverter) emitEvent(ev map[string]any) []map[string]any {
	events := make([]map[string]any, 0, 2)
	if !c.started {
		c.started = true
	}
	switch ev["type"] {
	case "error":
		msg := strAny(ev["message"])
		if msg == "" {
			msg = "upstream error"
		}
		events = append(events, map[string]any{"error": map[string]any{"message": msg}})
		c.finished = true
	case "text-delta":
		events = append(events, map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"content": strAny(ev["text"])}}},
		})
	case "reasoning-delta":
		events = append(events, map[string]any{
			"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": strAny(ev["text"])}}},
		})
	case "tool-call":
		args := "{}"
		if in, ok := ev["input"]; ok {
			if b, err := json.Marshal(in); err == nil {
				args = string(b)
			}
		}
		id := strAny(ev["toolCallId"])
		if id == "" {
			id = fmt.Sprintf("call_%d", time.Now().UnixNano())
		}
		events = append(events, map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0,
						"id":    id,
						"type":  "function",
						"function": map[string]any{
							"name":      strAny(ev["toolName"]),
							"arguments": args,
						},
					}},
				},
			}},
		})
	case "finish":
		reason := commandFinishMap[strAny(ev["finishReason"])]
		if reason == "" {
			reason = "stop"
		}
		chunk := c.finishChunk(reason)
		if totalUsage, ok := ev["totalUsage"].(map[string]any); ok {
			chunk = usageChunk(chunk, totalUsage)
		}
		events = append(events, chunk)
		c.finished = true
	}
	return events
}

func (c *CommandStreamConverter) finishChunk(reason string) map[string]any {
	chunk := map[string]any{
		"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": reason}},
	}
	return chunk
}

// Finished reports whether the stream has already emitted a finish event
// (used by the model probe to detect availability).
func (c *CommandStreamConverter) Finished() bool { return c.finished }

// usageChunk extracts the usage from a finish event's totalUsage and appends
// it to a chunk (OpenAI shape with cached_tokens detail).
func usageChunk(chunk map[string]any, totalUsage map[string]any) map[string]any {
	prompt := intAny(totalUsage["inputTokens"])
	completion := intAny(totalUsage["outputTokens"])
	details, _ := totalUsage["inputTokenDetails"].(map[string]any)
	cacheRead := intAny(details["cacheReadTokens"])
	usage := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      prompt + completion,
	}
	if cacheRead > 0 {
		usage["prompt_tokens_details"] = map[string]any{"cached_tokens": cacheRead}
	}
	chunk["usage"] = usage
	return chunk
}

func intAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	default:
		return 0
	}
}

// ConvertGatewayStream reads the gateway NDJSON stream from r and writes
// OpenAI SSE frames to w (data: {...}\n\n, ending with data: [DONE]).
func ConvertGatewayStream(r io.Reader, w io.Writer) error {
	conv := &CommandStreamConverter{}
	sc := &commandLineScanner{r: r}
	sc.scan(func(line string) bool {
		for _, ev := range conv.FeedLine(line) {
			if err := writeSSE(w, ev); err != nil {
				return true // abort
			}
		}
		return false
	})
	for _, ev := range conv.Finish() {
		if err := writeSSE(w, ev); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "data: [DONE]\n\n")
	return err
}

// writeSSE writes one data: frame.
func writeSSE(w io.Writer, chunk map[string]any) error {
	b, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, "data: "+string(b)+"\n\n")
	return err
}
