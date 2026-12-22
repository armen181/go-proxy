package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Once a wait has started a stream, an error can only be an event in it, in
// the format of the client.
func TestHeldStreamErrorsSpeakTheClientsFormat(t *testing.T) {
	limit := `{"type":"error","error":{"type":"GoUsageLimitError","message":"out of quota"},"metadata":{"limitName":"weekly"}}` + "\n"
	for _, tc := range []struct{ name, protocol, body, event, message, typ string }{
		{"chat keeps the whole error", "chat", limit, "", "out of quota", "GoUsageLimitError"},
		{"chat, plain text", "chat", "no \"eligible\"\naccount\n", "", "no \"eligible\"\naccount", "upstream_error"},
		{"messages", "messages", limit, "error", "out of quota", "GoUsageLimitError"},
		{"responses", "responses", limit, "error", "out of quota", ""},
		{"error as a string", "messages", `{"error":"bad key"}`, "error", "bad key", "api_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			hw := &holdableWriter{ResponseWriter: rec, held: true, protocol: tc.protocol}
			hw.WriteHeader(http.StatusTooManyRequests)
			if n, err := hw.Write([]byte(tc.body)); n != len(tc.body) || err != nil {
				t.Fatalf("write = %d, %v", n, err)
			}
			out := rec.Body.String()
			frame, ok := strings.CutSuffix(out, "\n\n")
			if !ok || strings.Contains(frame, "\n\n") {
				t.Fatalf("not one event: %q", out)
			}
			event := ""
			if e, rest, found := strings.Cut(frame, "\n"); found {
				event, frame = strings.TrimPrefix(e, "event: "), rest
			}
			var got struct {
				Type    string `json:"type"`
				Message string `json:"message"`
				Error   struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(frame, "data: ")), &got); err != nil {
				t.Fatalf("%v: %q", err, out)
			}
			msg := got.Error.Message
			if tc.protocol == "responses" {
				msg = got.Message
			}
			if event != tc.event || msg != tc.message || got.Error.Type != tc.typ || (event != "" && got.Type != "error") {
				t.Errorf("event %q, parsed %+v; want event %q, message %q, type %q", event, got, tc.event, tc.message, tc.typ)
			}
			if tc.protocol == "chat" && tc.body == limit && !strings.Contains(out, "weekly") {
				t.Errorf("the metadata is gone: %q", out)
			}
		})
	}
}

// A success after the wait passes through untouched.
func TestHeldStreamPassesTheAnswer(t *testing.T) {
	rec := httptest.NewRecorder()
	hw := &holdableWriter{ResponseWriter: rec, held: true, protocol: "messages"}
	hw.WriteHeader(http.StatusOK)
	_, _ = hw.Write([]byte(rwMsgTxt))
	if rec.Body.String() != rwMsgTxt {
		t.Errorf("body = %q", rec.Body.String())
	}
}
