package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// requestShape describes a request for a failure log line: sizes and counts,
// never its text (AGENTS.md: no prompts in logs). It lets a failing request
// be compared with the ones that work and reported to the provider.
func requestShape(body []byte) string {
	parts := []string{fmt.Sprintf("body %d KB", (len(body)+1023)/1024), fmt.Sprintf("est ~%d tokens", estimateBodyTokens(body))}
	var doc struct {
		Stream          *bool                    `json:"stream"`
		MaxTokens       *int                     `json:"max_tokens"`
		MaxCompletion   *int                     `json:"max_completion_tokens"`
		MaxOutput       *int                     `json:"max_output_tokens"`
		ReasoningEffort string                   `json:"reasoning_effort"`
		Reasoning       *struct{ Effort string } `json:"reasoning"`
		Tools           []json.RawMessage        `json:"tools"`
		Messages        []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return strings.Join(append(parts, "not JSON"), ", ")
	}
	if len(doc.Messages) > 0 {
		toolResults, images := 0, 0
		for _, m := range doc.Messages {
			if m.Role == "tool" {
				toolResults++
			}
			var items []struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(m.Content, &items) == nil {
				for _, it := range items {
					switch it.Type {
					case "image_url", "image", "input_image":
						images++
					case "tool_result":
						toolResults++
					}
				}
			}
		}
		parts = append(parts, fmt.Sprintf("%d messages", len(doc.Messages)), fmt.Sprintf("%d tool results", toolResults), fmt.Sprintf("%d images", images))
	} else if len(doc.Input) > 0 {
		var items []json.RawMessage
		if json.Unmarshal(doc.Input, &items) == nil {
			parts = append(parts, fmt.Sprintf("%d input items", len(items)))
		}
	}
	parts = append(parts, fmt.Sprintf("%d tools", len(doc.Tools)))
	for _, mt := range []*int{doc.MaxTokens, doc.MaxCompletion, doc.MaxOutput} {
		if mt != nil {
			parts = append(parts, fmt.Sprintf("max_tokens %d", *mt))
			break
		}
	}
	effort := doc.ReasoningEffort
	if effort == "" && doc.Reasoning != nil {
		effort = doc.Reasoning.Effort
	}
	if effort != "" {
		parts = append(parts, "effort "+clipLog(effort))
	}
	if doc.Stream != nil {
		parts = append(parts, fmt.Sprintf("stream %v", *doc.Stream))
	}
	return strings.Join(parts, ", ")
}

// estimateBodyTokens approximates a request's input tokens with the context
// guard's estimator (uncapped), so a failure log says how large the request
// really was instead of the TPM rate-limit's capped 1000-token placeholder.
func estimateBodyTokens(body []byte) int {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		n := estimateTextTokens(string(body)) + perMessageOverhead
		if n < 1 {
			n = 1
		}
		return n
	}
	total := 8
	if s, ok := doc["instructions"].(string); ok {
		total += estimateTextTokens(s) + perMessageOverhead
	}
	if sys, ok := doc["system"]; ok {
		if s, ok := sys.(string); ok {
			total += estimateTextTokens(s) + perMessageOverhead
		} else {
			total += jsonValueTokens(sys)
		}
	}
	if msgs, ok := doc["messages"].([]any); ok {
		for _, m := range msgs {
			total += estimateJSONTokens(m)
		}
	}
	switch in := doc["input"].(type) {
	case []any:
		for _, it := range in {
			total += estimateJSONTokens(it)
		}
	case string:
		total += estimateTextTokens(in) + perMessageOverhead
	}
	if tools, ok := doc["tools"].([]any); ok {
		for _, t := range tools {
			total += estimateJSONTokens(t)
		}
	}
	return total
}

// responseIDs names a provider's ids for a response (Open-Design's
// x-request-id, Cloudflare's cf-ray), for reporting a failure to it.
func responseIDs(resp *http.Response) string {
	id := func(h string) string {
		if v := strings.TrimSpace(resp.Header.Get(h)); v != "" {
			return clipLog(v)
		}
		return "-"
	}
	return "request-id " + id("X-Request-Id") + ", cf-ray " + id("Cf-Ray")
}
