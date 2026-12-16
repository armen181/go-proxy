package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// responsesOnlyUpstream serves a muse-spark-like responses model. It records
// the last path and body it received; reply is the non-streaming result and
// sse the streaming event sequence.
type responsesOnlyUpstream struct {
	mu   sync.Mutex
	path string
	body string
}

func (u *responsesOnlyUpstream) serve(t *testing.T, reply, sse string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.path, u.body = r.URL.Path, string(b)
		u.mu.Unlock()
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, sse)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const museReply = `{"id":"resp_m1","object":"response","created_at":1788716627,"status":"completed","model":"muse-spark-1.2-contributor",` +
	`"output":[{"type":"message","content":[{"type":"output_text","text":"muse-ok"}]}],` +
	`"usage":{"input_tokens":13,"output_tokens":5,"total_tokens":18}}`

const museSSE = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_m2","created_at":7,"model":"muse-spark-1.2-contributor","status":"in_progress"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"mu"}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"se"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_m2","status":"completed","usage":{"input_tokens":4,"output_tokens":2,"total_tokens":6}}}` + "\n\n"

func museHarness(t *testing.T, up *responsesOnlyUpstream, reply, sse string) *failoverHarness {
	t.Helper()
	srv := up.serve(t, reply, sse)
	return newFailoverHarness(t, []config.Account{ocAccount("oc1")}, func(o *Options) {
		o.Client = upstream.New(srv.URL)
	})
}

// P2: a chat client on a responses-only model must get a chat reply back.
func TestMuseSparkChatClientGetsChatShape(t *testing.T) {
	up := &responsesOnlyUpstream{}
	h := museHarness(t, up, museReply, museSSE)
	body := `{"model":"muse-spark-1.2-contributor","messages":[{"role":"user","content":"hi"}]}`
	status, out, _ := h.post(t, "/v1/chat/completions", body)
	if status != 200 {
		t.Fatalf("status %d: %s", status, out)
	}
	if up.path != "/v1/responses" {
		t.Fatalf("upstream path = %s, want /v1/responses (translated request)", up.path)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode: %v: %s", err, out)
	}
	if doc["object"] != "chat.completion" {
		t.Fatalf("object = %v, want chat.completion: %s", doc["object"], out)
	}
	choices, _ := doc["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices = %d: %s", len(choices), out)
	}
	msg, _ := choices[0].(map[string]any)["message"].(map[string]any)
	if msg["content"] != "muse-ok" {
		t.Fatalf("content = %v, want muse-ok", msg["content"])
	}
}

func TestMuseSparkChatClientStreamingGetsChunks(t *testing.T) {
	up := &responsesOnlyUpstream{}
	h := museHarness(t, up, museReply, museSSE)
	body := `{"model":"muse-spark-1.2-contributor","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	status, out, _ := h.post(t, "/v1/chat/completions", body)
	if status != 200 {
		t.Fatalf("status %d: %s", status, out)
	}
	if !strings.Contains(out, `"object":"chat.completion.chunk"`) {
		t.Fatalf("no chat chunks: %s", out)
	}
	if strings.Contains(out, `"object":"response`) {
		t.Fatalf("responses frames leaked to chat client: %s", out)
	}
	if !strings.Contains(out, `"content":"mu"`) || !strings.Contains(out, `"content":"se"`) {
		t.Fatalf("content deltas missing: %s", out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "data: [DONE]") {
		t.Fatalf("stream must end with [DONE]: %s", out)
	}
}

// P18: an explicit client output cap is forwarded unchanged; the 256k default
// only fills an absent limit.
func TestMuseSparkClientLimitRespectedAbsentStaysAbsent(t *testing.T) {
	up := &responsesOnlyUpstream{}
	h := museHarness(t, up, museReply, museSSE)
	body := `{"model":"muse-spark-1.2-contributor","max_tokens":32000,"messages":[{"role":"user","content":"hi"}]}`
	if status, out, _ := h.post(t, "/v1/chat/completions", body); status != 200 {
		t.Fatalf("status %d: %s", status, out)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(up.body), &sent); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	if sent["max_output_tokens"] != float64(32000) {
		t.Fatalf("max_output_tokens = %v, want client's 32000", sent["max_output_tokens"])
	}

	up2 := &responsesOnlyUpstream{}
	h2 := museHarness(t, up2, museReply, museSSE)
	if status, out, _ := h2.post(t, "/v1/chat/completions", `{"model":"muse-spark-1.2-contributor","messages":[{"role":"user","content":"hi"}]}`); status != 200 {
		t.Fatalf("status %d: %s", status, out)
	}
	var sent2 map[string]any
	_ = json.Unmarshal([]byte(up2.body), &sent2)
	// Facts registry (Task 29): the hard-coded 256000 default is gone; an
	// absent limit stays absent and the upstream default applies.
	if v, present := sent2["max_output_tokens"]; present {
		t.Fatalf("absent limit must stay absent, got %v", v)
	}
}

// P4 / P11 / effort mapping on the responses→chat request translation.
func TestResponsesToChatStreamingRequestsUsage(t *testing.T) {
	out, ok := responsesToChat([]byte(`{"model":"m","stream":true,"input":"hi"}`))
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	so, _ := doc["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatalf("stream_options = %v, want include_usage true: %s", doc["stream_options"], out)
	}
}

func TestResponsesToChatKeepsImages(t *testing.T) {
	out, ok := responsesToChat([]byte(`{"model":"m","input":[{"role":"user","content":[` +
		`{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`))
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	if !strings.Contains(string(out), `"type":"image_url"`) || !strings.Contains(string(out), `"url":"data:image/png;base64,AAAA"`) {
		t.Fatalf("image dropped: %s", out)
	}
	if !strings.Contains(string(out), `"text":"look"`) {
		t.Fatalf("text part dropped: %s", out)
	}
}

func TestResponsesToChatMapsReasoningEffort(t *testing.T) {
	out, ok := responsesToChat([]byte(`{"model":"m","reasoning":{"effort":"high","summary":"auto"},"text":{"format":{"type":"text"}},"input":"hi"}`))
	if !ok {
		t.Fatal("responsesToChat failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	if doc["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort = %v, want high: %s", doc["reasoning_effort"], out)
	}
	if _, has := doc["text"]; has {
		t.Fatalf("text must be dropped: %s", out)
	}
	if _, has := doc["reasoning"]; has {
		t.Fatalf("reasoning object must not reach chat: %s", out)
	}
}

func TestChatToResponsesMapsEffortToolChoiceMaxTokens(t *testing.T) {
	in := `{"model":"muse-spark-1.2-contributor","reasoning_effort":"low","max_completion_tokens":777,
		"stream_options":{"include_usage":true},"tool_choice":{"type":"function","function":{"name":"f"}},
		"messages":[{"role":"user","content":"hi"}]}`
	out, ok := chatToResponses([]byte(in))
	if !ok {
		t.Fatal("chatToResponses failed")
	}
	var doc map[string]any
	_ = json.Unmarshal(out, &doc)
	if r, _ := doc["reasoning"].(map[string]any); r["effort"] != "low" {
		t.Errorf("reasoning = %v, want effort low", doc["reasoning"])
	}
	if _, has := doc["reasoning_effort"]; has {
		t.Errorf("reasoning_effort must not survive: %s", out)
	}
	if doc["max_output_tokens"] != float64(777) {
		t.Errorf("max_output_tokens = %v, want 777", doc["max_output_tokens"])
	}
	if _, has := doc["stream_options"]; has {
		t.Errorf("stream_options must be deleted: %s", out)
	}
	tc, _ := doc["tool_choice"].(map[string]any)
	if tc["type"] != "function" || tc["name"] != "f" {
		t.Errorf("tool_choice = %v, want {type:function,name:f}", doc["tool_choice"])
	}
}
