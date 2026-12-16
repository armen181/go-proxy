package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/store"
)

// Every translating pipe writes its own SSE, so the client always gets
// text/event-stream and no-cache, whatever the upstream's headers say.
func TestTranslatingPipesOwnStreamHeaders(t *testing.T) {
	upstreamResp := func(body string) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":  []string{"application/json"},
				"Cache-Control": []string{"max-age=60"},
				"X-Request-Id":  []string{"req-1"},
			},
			Body:    io.NopCloser(strings.NewReader(body)),
			Request: httptest.NewRequest(http.MethodPost, "/", nil),
		}
	}
	s := &Server{}
	cases := map[string]func(w http.ResponseWriter) store.Tokens{
		"command as responses": func(w http.ResponseWriter) store.Tokens {
			return s.pipeCommandAsResponses(w, upstreamResp(`{"type":"finish","finishReason":"end_turn"}`+"\n"), true, "m")
		},
		"chat as responses": func(w http.ResponseWriter) store.Tokens {
			return s.pipeChatAsResponses(w, upstreamResp("data: [DONE]\n\n"), true, "m")
		},
		"responses as chat": func(w http.ResponseWriter) store.Tokens {
			return s.pipeResponsesAsChat(w, upstreamResp("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n"), true, "m")
		},
	}
	for name, pipe := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			pipe(rec)
			if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
				t.Errorf("Content-Type = %q, want text/event-stream", ct)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Errorf("Cache-Control = %q, want no-cache", cc)
			}
			if id := rec.Header().Get("X-Request-Id"); id != "req-1" {
				t.Errorf("X-Request-Id = %q, want the upstream's req-1", id)
			}
		})
	}
}
