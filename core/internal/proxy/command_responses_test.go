package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// commandGatewayResponse wraps an NDJSON gateway body as the upstream reply
// pipeCommandAsResponses receives. Request is nil, so no tool names need
// restoring.
func commandGatewayResponse(status int, ndjson string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/x-ndjson"}},
		Body:       io.NopCloser(strings.NewReader(ndjson)),
	}
}

// TestPipeCommandAsResponsesStreamingText: text deltas from the gateway reach
// the client as Responses output_text deltas, and the stream completes with
// the usage the gateway reported.
func TestPipeCommandAsResponsesStreamingText(t *testing.T) {
	ndjson := "" +
		`{"type":"start"}` + "\n" +
		`{"type":"text-delta","text":"Hel"}` + "\n" +
		`{"type":"text-delta","text":"lo"}` + "\n" +
		`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":9,"outputTokens":3,"inputTokenDetails":{"cacheReadTokens":4}}}` + "\n"
	rec := httptest.NewRecorder()
	s := &Server{}
	tokens := s.pipeCommandAsResponses(rec, commandGatewayResponse(http.StatusOK, ndjson), true, "deepseek-v4-flash")

	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, body)
	}
	for _, want := range []string{`"response.output_text.delta"`, `"Hel"`, `"lo"`, `"response.completed"`} {
		if !strings.Contains(body, want) {
			t.Errorf("stream missing %s:\n%s", want, body)
		}
	}
	if strings.Contains(body, `"error"`) {
		t.Errorf("clean stream carried an error frame:\n%s", body)
	}
	if tokens.Input == 0 && tokens.Output == 0 {
		t.Errorf("tokens = %+v, want the gateway usage reported", tokens)
	}
}

// TestPipeCommandAsResponsesStreamingToolCall: a gateway tool-call becomes a
// Responses function_call item with its name and arguments.
func TestPipeCommandAsResponsesStreamingToolCall(t *testing.T) {
	ndjson := "" +
		`{"type":"start"}` + "\n" +
		`{"type":"tool-call","toolCallId":"call_1","toolName":"calc","input":{"a":2}}` + "\n" +
		`{"type":"finish","finishReason":"tool_use","totalUsage":{"inputTokens":10,"outputTokens":5}}` + "\n"
	rec := httptest.NewRecorder()
	s := &Server{}
	s.pipeCommandAsResponses(rec, commandGatewayResponse(http.StatusOK, ndjson), true, "deepseek-v4-flash")

	body := rec.Body.String()
	for _, want := range []string{`"function_call"`, `"calc"`, `"call_1"`, `"response.completed"`} {
		if !strings.Contains(body, want) {
			t.Errorf("tool-call stream missing %s:\n%s", want, body)
		}
	}
	if !strings.Contains(body, `\"a\":2`) {
		t.Errorf("tool-call arguments missing from stream:\n%s", body)
	}
}

// TestPipeCommandAsResponsesGatewayErrorMidStream: a gateway error frame after
// some text is surfaced as an error event and the completion is never reported
// as successful.
func TestPipeCommandAsResponsesGatewayErrorMidStream(t *testing.T) {
	ndjson := "" +
		`{"type":"text-delta","text":"partial"}` + "\n" +
		`{"type":"error","message":"stream exploded"}` + "\n"
	rec := httptest.NewRecorder()
	s := &Server{}
	s.pipeCommandAsResponses(rec, commandGatewayResponse(http.StatusOK, ndjson), true, "deepseek-v4-flash")

	body := rec.Body.String()
	if !strings.Contains(body, "stream exploded") {
		t.Fatalf("gateway error not surfaced:\n%s", body)
	}
	if !strings.Contains(body, `"error"`) {
		t.Errorf("no error event in stream:\n%s", body)
	}
	if strings.Contains(body, `"response.completed"`) {
		t.Errorf("failed stream reported response.completed:\n%s", body)
	}
}

// TestPipeCommandAsResponsesNonStreamingGatewayError: the non-streaming path
// turns a mid-stream gateway error into a 502 with the error message.
func TestPipeCommandAsResponsesNonStreamingGatewayError(t *testing.T) {
	ndjson := `{"type":"error","message":"stream exploded"}` + "\n"
	rec := httptest.NewRecorder()
	s := &Server{}
	s.pipeCommandAsResponses(rec, commandGatewayResponse(http.StatusOK, ndjson), false, "deepseek-v4-flash")

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "stream exploded") {
		t.Errorf("gateway message missing: %s", rec.Body.String())
	}
}

// plainResponseWriter hides http.Flusher, so the streaming path must write
// frames straight to the client without flushing.
type plainResponseWriter struct{ http.ResponseWriter }

// TestPipeCommandAsResponsesNonStreamingText: a complete gateway reply becomes
// one Responses object carrying the assembled text and the reported usage.
func TestPipeCommandAsResponsesNonStreamingText(t *testing.T) {
	ndjson := "" +
		`{"type":"start"}` + "\n" +
		`{"type":"text-delta","text":"Hel"}` + "\n" +
		`{"type":"text-delta","text":"lo"}` + "\n" +
		`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":9,"outputTokens":3,"inputTokenDetails":{"cacheReadTokens":4}}}` + "\n"
	rec := httptest.NewRecorder()
	s := &Server{}
	tokens := s.pipeCommandAsResponses(rec, commandGatewayResponse(http.StatusOK, ndjson), false, "deepseek-v4-flash")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"Hello"`) {
		t.Errorf("assembled text missing from reply: %s", body)
	}
	if tokens.Input != 9 || tokens.Output != 3 {
		t.Errorf("tokens = %+v, want input 9 and output 3", tokens)
	}
}

// TestPipeCommandAsResponsesStreamingWithoutFlusher: a writer that cannot flush
// still receives the converted stream.
func TestPipeCommandAsResponsesStreamingWithoutFlusher(t *testing.T) {
	ndjson := "" +
		`{"type":"text-delta","text":"plain"}` + "\n" +
		`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":1,"outputTokens":1}}` + "\n"
	rec := httptest.NewRecorder()
	s := &Server{}
	s.pipeCommandAsResponses(plainResponseWriter{rec}, commandGatewayResponse(http.StatusOK, ndjson), true, "deepseek-v4-flash")

	if body := rec.Body.String(); !strings.Contains(body, `"plain"`) || !strings.Contains(body, `"response.completed"`) {
		t.Errorf("stream without flusher incomplete:\n%s", body)
	}
}
