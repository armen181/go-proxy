package proxy

import (
	"bytes"
	"encoding/json"
)

// streamEnded reports whether the last event of an SSE reply marks the end of
// an answer: "[DONE]" (chat), message_stop (Anthropic) or a final response
// event (Responses). tail is the end of the reply. Only the last data line
// counts, so an answer that quotes a marker is not taken for a finished one.
func streamEnded(tail []byte) bool {
	tail = bytes.TrimSpace(tail)
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	}
	data, ok := bytes.CutPrefix(tail, []byte("data:"))
	if !ok {
		return false
	}
	data = bytes.TrimSpace(data)
	if string(data) == "[DONE]" {
		return true
	}
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return false
	}
	switch ev.Type {
	case "message_stop", "response.completed", "response.incomplete", "response.failed":
		return true
	}
	return false
}
