package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

const theTask = "THE-TASK: port the parser, never touch /etc"

// toolHistory is a session: the user's task, then turns that read size bytes.
func toolHistory(turns, size, maxOut int) []byte {
	msgs := []any{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{"role": "user", "content": theTask},
	}
	pad := strings.Repeat("lorem ipsum ", size/12)
	for i := range turns {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function",
				"function": map[string]any{"name": "read", "arguments": `{"n":1}`}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": pad})
	}
	b, _ := json.Marshal(map[string]any{"model": "m", "max_tokens": maxOut, "stream": true, "messages": msgs})
	return b
}

func maxTokensOf(t *testing.T, body []byte) int {
	t.Helper()
	var d struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatal(err)
	}
	return d.MaxTokens
}

// DSH asks for replies of up to 384000 tokens. History that fits must not be
// dropped to keep that much free: the reply's limit goes down first.
func TestLargeReplyLimitDoesNotCostHistory(t *testing.T) {
	facts := config.Facts{ContextWindow: 1_000_000, MaxOutput: 384_000}
	body := toolHistory(350, 8000, 384_000) // about 710k tokens
	_, trunc, over, est := enforceChatContextLimitFactsRatio(body, "m", facts, 1)
	if trunc != nil || over != nil {
		t.Fatalf("history was dropped for a reply limit: %+v %v", trunc, over)
	}
	got := maxTokensOf(t, fitMaxOutput(body, facts, est))
	if got+est > facts.ContextWindow {
		t.Fatalf("prompt %d + reply %d do not fit the window", est, got)
	}
	if got < 200_000 {
		t.Fatalf("reply limit %d is lower than it must be (prompt %d)", got, est)
	}
	small := toolHistory(10, 8000, 384_000)
	if out := fitMaxOutput(small, facts, 20_000); string(out) != string(small) {
		t.Fatal("a request that fits was changed")
	}
}

// The user's task stays when the history before the newest turns is dropped.
func TestCutKeepsTheTask(t *testing.T) {
	facts := config.Facts{ContextWindow: 200_000}
	body := toolHistory(350, 8000, 4096)
	out, trunc, _, _ := enforceChatContextLimitFactsRatio(body, "m", facts, 1)
	if trunc == nil {
		t.Fatal("not cut")
	}
	if !strings.Contains(string(out), "THE-TASK") {
		t.Error("chat: the task was dropped")
	}
	resp, ok := chatToResponses(body)
	if !ok {
		t.Fatal("no translation")
	}
	out, trunc, _, _ = enforceResponsesContextLimitFactsRatio(resp, "m", facts, 1)
	if trunc == nil {
		t.Fatal("responses: not cut")
	}
	if !strings.Contains(string(out), "THE-TASK") {
		t.Error("responses: the task was dropped")
	}
}

// A task as large as a file must not push out the newest turn, or make the
// request fail that fits without it.
func TestCutDropsATaskThatIsTooLarge(t *testing.T) {
	facts := config.Facts{ContextWindow: 100_000}
	big := strings.Repeat("lorem ipsum ", 20_000) // about 60k tokens
	b, _ := json.Marshal(map[string]any{"model": "m", "messages": []any{
		map[string]any{"role": "user", "content": theTask + big},
		map[string]any{"role": "assistant", "content": "ok"},
		map[string]any{"role": "user", "content": "NEWEST" + big},
	}})
	out, trunc, over, _ := enforceChatContextLimitFactsRatio(b, "m", facts, 1)
	if over != nil || trunc == nil {
		t.Fatalf("want a cut, got %+v %v", trunc, over)
	}
	if strings.Contains(string(out), "THE-TASK") || !strings.Contains(string(out), "NEWEST") {
		t.Fatal("the newest message must stay and the huge first one go")
	}
}

// "too long" names prompt and reply together. Only the prompt tells how many
// tokens the text has.
func TestTooLongWithReplyLearnsThePromptOnly(t *testing.T) {
	facts := config.Facts{ContextWindow: 1_000_000, MaxOutput: 384_000}
	body := toolHistory(288, 8000, 384_000)
	_, _, _, est := enforceChatContextLimitFactsRatio(body, "m", facts, 1)
	real := est * 112 / 100
	for _, msg := range []string{
		fmt.Sprintf("This model's maximum context length is 1000000 tokens. However, you requested %d tokens (%d in the messages, 384000 in the completion).", real+384_000, real),
		fmt.Sprintf("input length and `max_tokens` exceed context limit: %d + 384000 > 1000000, decrease input length", real),
	} {
		s := &Server{}
		f := &forwardRequest{body: body, path: "/v1/chat/completions", model: "m"}
		nb, trunc, over, _ := s.cutTooLong(f, facts, "s", est, &upstream.Error{StatusCode: 400, Message: msg})
		if r := s.contextRatio("m", "s"); r < 1.12 || r > 1.3 {
			t.Errorf("learned ratio %.2f, the true one is 1.12", r)
		}
		if trunc != nil || over != nil {
			t.Errorf("history was dropped though the prompt fits: %+v %v", trunc, over)
		}
		if nb == nil {
			t.Error("nothing to send again")
		} else if got := maxTokensOf(t, nb); got+real > 1_000_000 {
			t.Errorf("sent again with prompt %d + reply %d", real, got)
		}
	}
}

// Re-encoding a repaired history must not write < > & as six characters: that
// makes a history of code far larger to upload.
func TestRepairedHistoryDoesNotGrow(t *testing.T) {
	code := strings.Repeat("<div>{x && y ? <B/> : <></>}</div>\n", 1000)
	msgs := []any{
		map[string]any{"role": "user", "content": "x"},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "a", "type": "function",
			"function": map[string]any{"name": "read", "arguments": ""}}}},
		map[string]any{"role": "tool", "tool_call_id": "a", "content": code},
	}
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"model": "m", "messages": msgs}); err != nil {
		t.Fatal(err)
	}
	body := []byte(sb.String())
	nb, changed := sanitizeChatBody(body, "m")
	if !changed || len(nb) > len(body)+100 {
		t.Errorf("sanitized: %d -> %d bytes (changed %v)", len(body), len(nb), changed)
	}
	if nb, ok := chatToResponses(body); !ok || len(nb) > len(body)+400 {
		t.Errorf("translated: %d -> %d bytes", len(body), len(nb))
	}
}

func TestTextPartsOfToolResultsStayText(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"x"},
		{"role":"assistant","content":[{"type":"text","text":"PLAN"}]},
		{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":[{"type":"text","text":"line1"},{"type":"text","text":"a < \"b\""}]}]}`
	nb, _ := sanitizeChatBody([]byte(body), "m")
	var d struct {
		Messages []struct {
			Role    string
			Content any
		}
	}
	if err := json.Unmarshal(nb, &d); err != nil {
		t.Fatal(err)
	}
	if len(d.Messages) != 3 {
		t.Fatalf("messages: %s", nb)
	}
	if d.Messages[1].Content != "PLAN" {
		t.Errorf("the text of a merged turn is lost: %v", d.Messages[1].Content)
	}
	if d.Messages[2].Content != "line1\na < \"b\"" {
		t.Errorf("tool result: %v", d.Messages[2].Content)
	}
}

// In a turn with text and calls the text comes first; between a call and its
// result it would let the guard cut the two apart.
func TestTranslatedTurnKeepsCallAndResultTogether(t *testing.T) {
	msgs := []any{map[string]any{"role": "user", "content": "task"}}
	pad := strings.Repeat("lorem ipsum ", 700)
	for i := range 60 {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": "I read a file", "tool_calls": []any{map[string]any{"id": id, "type": "function",
				"function": map[string]any{"name": "read", "arguments": `{}`}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": pad})
	}
	b, _ := json.Marshal(map[string]any{"model": "m", "max_tokens": 4096, "messages": msgs})
	resp, ok := chatToResponses(b)
	if !ok {
		t.Fatal("no translation")
	}
	type item struct{ Type, Role, CallID string }
	read := func(body []byte) (out []item) {
		var d struct{ Input []map[string]any }
		if err := json.Unmarshal(body, &d); err != nil {
			t.Fatal(err)
		}
		for _, it := range d.Input {
			out = append(out, item{strAny(it["type"]), strAny(it["role"]), strAny(it["call_id"])})
		}
		return out
	}
	if in := read(resp); in[1].Role != "assistant" || in[2].Type != "function_call" || in[3].Type != "function_call_output" {
		t.Errorf("order of the first turn: %+v", in[1:4])
	}
	// A client may send the other order itself.
	native := strings.NewReplacer().Replace(string(resp))
	var d map[string]any
	_ = json.Unmarshal([]byte(native), &d)
	in := d["input"].([]any)
	for i := 1; i+2 < len(in); i += 3 {
		in[i], in[i+1] = in[i+1], in[i]
	}
	swapped, _ := json.Marshal(d)
	for _, body := range [][]byte{resp, swapped} {
		for extra := range 40 {
			out, trunc, _, _ := enforceResponsesContextLimitFactsRatio(body, "m", config.Facts{ContextWindow: 60_000 + extra*500}, 1)
			if trunc == nil {
				t.Fatal("not cut")
			}
			calls := map[string]bool{}
			for _, it := range read(out) {
				if it.Type == "function_call" {
					calls[it.CallID] = true
				} else if it.Type == "function_call_output" && !calls[it.CallID] {
					t.Fatalf("window +%d: a result without its call", extra*500)
				}
			}
		}
	}
}

// A picture in a tool result survives the way to a Responses-only model.
func TestToolPictureReachesResponsesModel(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"x"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"shot","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`
	nb, ok := chatToResponses([]byte(body))
	if !ok || !strings.Contains(string(nb), "data:image/png;base64,AAAA") {
		t.Fatalf("the picture is lost: %s", nb)
	}
}

// The gateway ends every answer with a finish event. Without it the connection
// broke, and half an answer must not look like a whole one.
func TestCutCommandCodeStreamIsAnError(t *testing.T) {
	read := func(lines ...string) string {
		b, err := io.ReadAll(&commandToSSEReader{src: strings.NewReader(strings.Join(lines, "\n") + "\n")})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	half := `{"type":"text-delta","text":"half an ans"}`
	if got := read(half); strings.Contains(got, `"finish_reason":"stop"`) || !strings.Contains(got, `"error"`) || strings.Contains(got, "[DONE]") {
		t.Errorf("cut stream: %s", got)
	}
	if got := read(half, `{"type":"finish","finishReason":"stop"}`); !strings.Contains(got, `"finish_reason":"stop"`) || strings.Contains(got, `"error"`) {
		t.Errorf("whole stream: %s", got)
	}
	if _, _, gatewayErr := assembleCommandChatCompletion(strings.NewReader(half+"\n"), "m", nil); gatewayErr == "" {
		t.Error("cut answer without streaming passed as whole")
	}
	if got := read(half, `{"type":"finish-step","finishReason":"pause_turn"}`); !strings.Contains(got, `"finish_reason":"stop"`) || strings.Contains(got, `"error"`) {
		t.Errorf("paused turn: %s", got)
	}
}

// Old tool results are shortened before the guard looks at the size: history
// that fits then is not dropped.
func TestAgingComesBeforeTheGuard(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	settings := config.DefaultSettings()
	settings.ToolResultAging = &config.ToolResultAgingSettings{Enabled: true, MinBytes: 1000, Frontier: 4}
	srv, _, _, _ := buildProxy(t, z, []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}, nil, settings)
	ts := setupServer(t, srv)
	const model = "deepseek-v4.1-flash"
	limit := contextLimitOf(config.FactsFor(config.ProviderOpenCode, model))
	if limit < 100_000 {
		t.Fatalf("the test needs a model with a known window, got %d", limit)
	}
	body := strings.Replace(string(toolHistory(20, limit*4/19, 4096)), `"model":"m"`, `"model":"`+model+`"`, 1)
	resp := doChat(t, ts.URL, strings.Replace(body, `"stream":true`, `"stream":false`, 1))
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	sent := z.lastBody("/v1/chat/completions")
	if n := strings.Count(sent, `"role":"tool"`); n != 20 || strings.Contains(sent, "context guard") {
		t.Fatalf("%d of 20 tool results left; the guard dropped history that fits after aging", n)
	}
}

// What was learned about a model's tokens is still known after a restart.
func TestLearnedRatioSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{opts: Options{Store: st}}
	for range contextRatioSamples {
		s.observeContextRatio("m", "s", 60_000, 100_000)
	}
	want := s.contextRatio("m", "")
	if want == 1 {
		t.Fatal("nothing learned")
	}
	if err := st.SaveState(store.StateSnapshot{}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	snap, err := st2.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	st2.SetContextRatios(snap.ContextRatios)
	next := &Server{opts: Options{Store: st2}}
	if got := next.contextRatio("m", "other"); got != want {
		t.Fatalf("after the restart the ratio is %v, before it was %v", got, want)
	}
	if got := next.contextRatio("unknown", ""); got != 1 {
		t.Fatalf("an unknown model has the ratio %v", got)
	}
}
