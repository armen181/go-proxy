package upstream

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"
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
	ToolChoice      json.RawMessage  `json:"tool_choice,omitempty"`
	TopP            *float64         `json:"top_p,omitempty"`
	Stop            json.RawMessage  `json:"stop,omitempty"`
	ResponseFormat  json.RawMessage  `json:"response_format,omitempty"`
	Stream          bool             `json:"stream"`
}

// openAIMessage mirrors the chat.completions message shape we parse.
type openAIMessage struct {
	Role       string `json:"role"`
	Content    any    `json:"content"` // string | []part | nil
	ToolCallID string `json:"tool_call_id"`
	// Name is the tool name some callers carry on a tool (result) message.
	Name string `json:"name"`
	// ID is the upstream message id an assistant turn carries when the client
	// replays one (used to salt the stable thread id per conversation).
	ID string `json:"id"`
	// ReasoningContent is the thinking-mode replay field; the gateway wants it
	// as a reasoning part so DeepSeek-style histories survive the conversion.
	ReasoningContent string `json:"reasoning_content"`
	ToolCalls        []struct {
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
	users := 0
	for _, m := range doc.Messages {
		if m.Role == "assistant" && m.ID != "" {
			// The first assistant message id identifies the conversation
			// exactly; it is the salt when the client replays it.
			seed = append(seed, "assistant-id:"+m.ID)
			break
		}
		if m.Role != "system" && m.Role != "user" {
			continue
		}
		seed = append(seed, contentText(m.Content))
		if m.Role == "user" {
			// Without an assistant id, the first two user turns salt the id:
			// two conversations that open with the same prompt still diverge.
			users++
			if users == 2 {
				break
			}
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
	out, threadID, _, err := ConvertOpenAIRequestMapped(body)
	return out, threadID, err
}

// ConvertOpenAIRequestMapped is ConvertOpenAIRequest plus the wire-name
// restore map (wire tool name → client tool name) needed when one or more
// tool names were bounded to the gateway's 64-char function-name limit.
func ConvertOpenAIRequestMapped(body []byte) ([]byte, string, map[string]string, error) {
	var doc struct {
		Model               string          `json:"model"`
		Messages            []openAIMessage `json:"messages"`
		Tools               []any           `json:"tools"`
		MaxTokens           int             `json:"max_tokens"`
		MaxCompletionTokens int             `json:"max_completion_tokens"`
		Temperature         *float64        `json:"temperature"`
		TopP                *float64        `json:"top_p"`
		ToolChoice          json.RawMessage `json:"tool_choice"`
		Stop                json.RawMessage `json:"stop"`
		ResponseFormat      json.RawMessage `json:"response_format"`
		ReasoningEffort     string          `json:"reasoning_effort"`
		Stream              bool            `json:"stream"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, "", nil, fmt.Errorf("%w: %v", ErrMalformedBody, err)
	}
	if err := checkConvertFields(body); err != nil {
		return nil, "", nil, err
	}

	threadID, err := StableThreadID(body)
	if err != nil {
		return nil, "", nil, err
	}

	nameMap := buildWireToolNameMap(doc.Messages, doc.Tools)
	msg, hasSystem := convertMessages(doc.Messages, nameMap)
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
	if doc.MaxTokens > 0 || doc.MaxCompletionTokens > 0 {
		gb.Params.MaxTokens = doc.MaxTokens
		if gb.Params.MaxTokens == 0 {
			gb.Params.MaxTokens = doc.MaxCompletionTokens
		}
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
	// tool_choice "none" means no tool may be called: the tools are dropped
	// rather than sent with a choice the gateway may not honour.
	if string(doc.ToolChoice) != `"none"` {
		if tools := convertTools(doc.Tools, nameMap); len(tools) > 0 {
			gb.Params.Tools = tools
		}
		if len(doc.ToolChoice) > 0 && string(doc.ToolChoice) != "null" {
			gb.Params.ToolChoice = doc.ToolChoice
		}
	}
	gb.Params.TopP = doc.TopP
	if len(doc.Stop) > 0 && string(doc.Stop) != "null" {
		gb.Params.Stop = doc.Stop
	}
	if len(doc.ResponseFormat) > 0 && string(doc.ResponseFormat) != "null" {
		gb.Params.ResponseFormat = doc.ResponseFormat
	}

	out, err := json.Marshal(gb)
	if err != nil {
		return nil, "", nil, err
	}
	return out, threadID, toolNameRestore(nameMap), nil
}

// convertIgnoredFields are chat.completions request fields with no effect on
// the gateway that clients send routinely (bookkeeping, telemetry, service
// hints). They are accepted and dropped. Any other top-level field the
// converter does not map is rejected with a 400 that names it.
var convertIgnoredFields = map[string]bool{
	"user": true, "metadata": true, "store": true, "stream_options": true,
	"parallel_tool_calls": true, "service_tier": true, "prompt_cache_key": true,
	"safety_identifier": true,
}

// convertMappedFields are the top-level fields the converter maps.
var convertMappedFields = map[string]bool{
	"model": true, "messages": true, "tools": true, "tool_choice": true,
	"max_tokens": true, "max_completion_tokens": true, "temperature": true,
	"top_p": true, "stop": true, "response_format": true,
	"reasoning_effort": true, "stream": true,
}

// loggedUnknownFields remembers which unsupported fields were already logged.
var loggedUnknownFields sync.Map

// checkConvertFields rejects only a malformed body. A top-level field that is
// neither mapped nor a known ignorable one is not forwarded (the gateway
// envelope is built from mapped fields only) and is logged once per field
// name: an extra client field must never take a Command Code account out of
// service.
func checkConvertFields(body []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return fmt.Errorf("%w: %v", ErrMalformedBody, err)
	}
	var unknown []string
	for k := range top {
		if !convertMappedFields[k] && !convertIgnoredFields[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	for _, k := range unknown {
		if _, seen := loggedUnknownFields.LoadOrStore(k, true); !seen {
			log.Printf("upstream: command code: dropping unsupported request field %q", k)
		}
	}
	return nil
}

// convertMessages maps OpenAI messages to gateway wire messages. System
// messages are folded into the first user turn (the gateway assembles its own
// system prompt server-side). The returned hasSystem reports whether any
// system message was present, so the caller can send the neutral prompt when
// there is none (the gateway splices its own CLI preamble otherwise).
//
// Image parts returned by a tool cannot live inside the text-only tool-result
// output; they ride a follow-up user message. That carrier must not split the
// declaring turn's tool results, so carriers are buffered until a non-tool
// message closes the turn.
func convertMessages(msgs []openAIMessage, nameMap map[string]string) ([]gatewayMessage, bool) {
	out := make([]gatewayMessage, 0, len(msgs))
	hasSystem := false
	// toolNames remembers assistant tool_call ids → wire names so tool results
	// can carry the name (the gateway schema wants it on the result too, and a
	// tool message often only names the call id).
	toolNames := make(map[string]string)
	var pendingImages []gatewayPart
	flushImages := func() {
		if len(pendingImages) > 0 {
			out = append(out, gatewayMessage{Role: "user", Content: pendingImages})
			pendingImages = nil
		}
	}
	for _, m := range msgs {
		switch m.Role {
		case "system":
			flushImages()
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
			flushImages()
			out = append(out, gatewayMessage{Role: "user", Content: convertUserParts(m.Content)})
		case "assistant":
			flushImages()
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					toolNames[tc.ID] = wireToolName(tc.Function.Name, nameMap)
				}
			}
			out = append(out, gatewayMessage{Role: "assistant", Content: convertAssistantParts(m, nameMap)})
		case "tool":
			parts, images := convertToolResultParts(m, toolNames, nameMap)
			if len(out) > 0 && out[len(out)-1].Role == "tool" {
				// Consecutive tool results belong to one gateway tool message
				// (codex-router parity): separate messages would read to the
				// model as a series of distinct turns.
				out[len(out)-1].Content = append(out[len(out)-1].Content, parts...)
			} else {
				out = append(out, gatewayMessage{Role: "tool", Content: parts})
			}
			pendingImages = append(pendingImages, images...)
		}
	}
	flushImages()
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

func convertAssistantParts(m openAIMessage, nameMap map[string]string) []gatewayPart {
	parts := []gatewayPart{}
	if m.ReasoningContent != "" {
		parts = append(parts, gatewayPart{Type: "reasoning", Text: m.ReasoningContent})
	}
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
			ToolName:   wireToolName(tc.Function.Name, nameMap),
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

// toolResultText flattens tool-result content for the text-only wire output,
// keeping an `[image]` marker per image part in content order (the images
// themselves ride a follow-up user carrier).
func toolResultText(c any) string {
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
			switch strAny(pm["type"]) {
			case "text", "document":
				b.WriteString(strAny(pm["text"]))
			case "image", "image_url":
				b.WriteString("[image]")
			case "video":
				b.WriteString("[video]")
			}
		}
		return b.String()
	default:
		return ""
	}
}

// toolResultImageParts extracts image parts from tool-result content. It
// accepts both the chat shape ({"type":"image_url","image_url":{"url":…}})
// and the parts shape ({"type":"image","image":…}) so any client translation
// reaches the gateway.
func toolResultImageParts(c any) []gatewayPart {
	arr, ok := c.([]any)
	if !ok {
		return nil
	}
	var out []gatewayPart
	for _, p := range arr {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if t := strAny(pm["type"]); t != "image" && t != "image_url" {
			continue
		}
		url := strAny(pm["image_url"])
		if url == "" {
			if u, ok := pm["image_url"].(map[string]any); ok {
				url = strAny(u["url"])
			}
		}
		if url == "" {
			url = strAny(pm["image"])
		}
		if url != "" {
			out = append(out, gatewayPart{Type: "image", Image: url, MimeType: mediaTypeForImage(url)})
		}
	}
	return out
}

func convertToolResultParts(m openAIMessage, toolNames map[string]string, nameMap map[string]string) ([]gatewayPart, []gatewayPart) {
	name := m.Name
	if name == "" {
		name = toolNames[m.ToolCallID]
	}
	name = wireToolName(name, nameMap)
	parts := []gatewayPart{{
		Type:       "tool-result",
		ToolCallID: m.ToolCallID,
		ToolName:   name,
		Output:     toolResultOutput(toolResultText(m.Content)),
	}}
	return parts, toolResultImageParts(m.Content)
}

func convertTools(tools []any, nameMap map[string]string) []gatewayTool {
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
			Name:        wireToolName(name, nameMap),
			Description: strAny(fn["description"]),
			InputSchema: schema,
		})
	}
	return out
}

// maxWireToolName is the gateway's function-name limit. Chat-completions
// clients (Codex Desktop MCP tools in particular) can exceed it, and the
// gateway rejects the whole request with `name must be at most 64 characters`.
const maxWireToolName = 64

// buildWireToolNameMap collects every tool name referenced by a request
// (declarations, assistant tool_calls, tool-result names) and assigns a
// bounded wire alias to each over-limit name. Allocation is deterministic and
// independent of declaration order so retries and re-sends keep the same
// names (prompt cache).
func buildWireToolNameMap(msgs []openAIMessage, tools []any) map[string]string {
	seen := map[string]bool{}
	var names []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	for _, t := range tools {
		if tm, ok := t.(map[string]any); ok {
			if fn, ok := tm["function"].(map[string]any); ok {
				add(strAny(fn["name"]))
			}
		}
	}
	for _, m := range msgs {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				add(tc.Function.Name)
			}
		}
		if m.Role == "tool" {
			add(m.Name)
		}
	}
	return allocateWireToolNames(names)
}

// wireToolName resolves a client tool name to its bounded wire name (identity
// for names within the limit or absent from the map).
func wireToolName(name string, nameMap map[string]string) string {
	if v, ok := nameMap[name]; ok {
		return v
	}
	return name
}

// allocateWireToolNames keeps names within maxWireToolName unchanged and
// aliases longer names as `prefix_<sha256 hex>`, extending the digest until
// the alias is collision-free. Aliases are stable for a given name.
func allocateWireToolNames(names []string) map[string]string {
	out := make(map[string]string)
	claimed := make(map[string]bool, len(names))
	var over []string
	for _, n := range names {
		if len(n) <= maxWireToolName {
			claimed[n] = true
		} else {
			over = append(over, n)
		}
	}
	sort.Strings(over)
	for _, n := range over {
		digest := sha256.Sum256([]byte(n))
		hexs := hex.EncodeToString(digest[:])
		for _, hexLen := range []int{12, 16, 20, 24, 32, 40, 64} {
			if hexLen > len(hexs) {
				break
			}
			prefixLen := maxWireToolName - hexLen - 1
			if prefixLen > len(n) {
				prefixLen = len(n)
			}
			candidate := n[:prefixLen] + "_" + hexs[:hexLen]
			if !claimed[candidate] {
				out[n] = candidate
				claimed[candidate] = true
				break
			}
		}
	}
	return out
}

// toolNameRestore inverts a wire-name map into the response-direction restore
// map (wire alias → original client name).
func toolNameRestore(nameMap map[string]string) map[string]string {
	if len(nameMap) == 0 {
		return nil
	}
	out := make(map[string]string, len(nameMap))
	for original, wire := range nameMap {
		if original != wire {
			out[wire] = original
		}
	}
	if len(out) == 0 {
		return nil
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
	// toolNames maps a bounded wire tool name back to the client's original
	// name so aliased (>64 char) tools surface under the name the client knows.
	toolNames map[string]string
	// nextToolIndex hands out chat tool_calls[].index values in first-sight
	// order, so parallel calls in one turn stay distinct for AI-SDK clients.
	nextToolIndex int
}

// RestoreToolNames installs the wire→client name map produced by
// ConvertOpenAIRequestMapped for this request.
func (c *CommandStreamConverter) RestoreToolNames(m map[string]string) {
	c.toolNames = m
}

// toolWireName resolves a wire name through the restore map (identity when
// absent).
func (c *CommandStreamConverter) toolWireName(name string) string {
	if c.toolNames != nil {
		if original, ok := c.toolNames[name]; ok {
			return original
		}
	}
	return name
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
	if c.finished {
		// The turn has terminated (finish or error): nothing after it may
		// reach the client.
		return nil
	}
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
		index := c.nextToolIndex
		c.nextToolIndex++
		events = append(events, map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": index,
						"id":    id,
						"type":  "function",
						"function": map[string]any{
							"name":      c.toolWireName(strAny(ev["toolName"])),
							"arguments": args,
						},
					}},
				},
			}},
		})
	case "finish-step", "finish":
		if c.finished {
			break
		}
		rawReason := strAny(ev["rawFinishReason"])
		if rawReason == "" {
			rawReason = strAny(ev["finishReason"])
		}
		usageValue, _ := ev["totalUsage"].(map[string]any)
		if usageValue == nil {
			usageValue, _ = ev["usage"].(map[string]any)
		}
		// The gateway reports a failed generation as finishReason "error".
		// Surfacing it as a clean stop masked upstream failures as completed
		// turns; keep the usage because a failed turn still consumed tokens.
		if rawReason == "error" {
			errEvent := map[string]any{"error": map[string]any{
				"message": `Command Code upstream ended the turn with finishReason "error"`,
			}}
			if usageValue != nil {
				errEvent["usage"] = openAIUsage(usageValue)
			}
			events = append(events, errEvent)
			c.finished = true
			break
		}
		// pause_turn is not a completion: leave the turn unfinished so a
		// stream that keeps flowing can continue; EOF still terminates it
		// via Finish().
		if rawReason == "pause_turn" {
			break
		}
		reason := commandFinishMap[rawReason]
		if reason == "" {
			reason = "stop"
		}
		chunk := c.finishChunk(reason)
		if usageValue != nil {
			chunk = usageChunk(chunk, usageValue)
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

// openAIUsage renders a gateway totalUsage object as the OpenAI usage shape
// (with cached_tokens detail).
func openAIUsage(totalUsage map[string]any) map[string]any {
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
	return usage
}

// usageChunk extracts the usage from a finish event's totalUsage and appends
// it to a chunk.
func usageChunk(chunk map[string]any, totalUsage map[string]any) map[string]any {
	chunk["usage"] = openAIUsage(totalUsage)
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
	var writeErr error
	_, readErr := ScanLines(r, func(line string) bool {
		for _, ev := range conv.FeedLine(line) {
			if err := writeSSE(w, ev); err != nil {
				writeErr = err
				return true // abort
			}
		}
		return false
	})
	if writeErr != nil {
		return writeErr
	}
	if readErr != nil {
		// A truncated gateway stream must not be finished as a clean stop.
		return readErr
	}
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
