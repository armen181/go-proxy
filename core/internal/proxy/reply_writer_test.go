package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// replyFake answers every provider path with the handler of the request's key.
func replyFake(t *testing.T, byKey map[string]http.HandlerFunc) (*httptest.Server, map[string]*atomic.Int32) {
	t.Helper()
	hits := map[string]*atomic.Int32{}
	for k := range byKey {
		hits[k] = &atomic.Int32{}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "" {
			key = r.Header.Get("x-api-key")
		}
		id := strings.TrimPrefix(key, "sk-test-")
		if h := byKey[id]; h != nil && r.Method == http.MethodPost {
			_, _ = io.Copy(io.Discard, r.Body)
			hits[id].Add(1)
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

// sse answers with an event stream; cut drops the connection at the end
// instead of finishing the reply.
func sse(cut bool, parts ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, p := range parts {
			_, _ = io.WriteString(w, p)
			w.(http.Flusher).Flush()
		}
		if cut {
			panic(http.ErrAbortHandler)
		}
	}
}

func replyHarness(t *testing.T, accts []config.Account, url string) (*failoverHarness, *store.Store) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := newFailoverHarness(t, accts, func(o *Options) {
		odWire(url)(o)
		o.Client = upstream.New(url)
		o.Command = upstream.NewCommandClientWithClient(url, &http.Client{})
		o.Store = st
	})
	return h, st
}

// sseEvents checks that every data line of an SSE body is JSON or [DONE], as
// clients require, and returns the payloads.
func sseEvents(t *testing.T, body string) []string {
	t.Helper()
	var out []string
	for ev := range strings.SplitSeq(body, "\n\n") {
		var data []string
		for line := range strings.SplitSeq(ev, "\n") {
			if d, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimSpace(d))
			}
		}
		if len(data) == 0 {
			continue
		}
		p := strings.Join(data, "\n")
		if p != "[DONE]" && !json.Valid([]byte(p)) {
			t.Errorf("event is not JSON: %q", p)
		}
		out = append(out, p)
	}
	return out
}

const (
	rwText   = `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}` + "\n\n"
	rwRole   = `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n"
	rwStop   = `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	rwUsage  = `data: {"id":"c","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}` + "\n\n"
	rwCost   = `data: {"choices":[],"cost":"0.0001"}` + "\n\n"
	rwDone   = "data: [DONE]\n\n"
	rwTool1  = `data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ls","arguments":"{\"path\":"}}]},"finish_reason":null}]}` + "\n\n"
	rwTool2  = `data: {"id":"c","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"/tmp\"}"}}]},"finish_reason":null}]}` + "\n\n"
	rwMsg    = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"role\":\"assistant\",\"content\":[]}}\n\n"
	rwMsgTxt = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n"
	rwMsgEnd = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	rwPing   = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	rwResp   = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"error\":null}}\n\n"
	rwRespTx = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
	rwRespOK = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"error\":null,\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n"
)

// The three client formats, each on a provider that speaks it natively.
type replyRoute struct{ path, body string }

var (
	routeChat     = replyRoute{"/opencode-go/v1/chat/completions", `{"model":"kimi-k3","stream":true,"messages":[{"role":"user","content":"hi"}]}`}
	routeMessages = replyRoute{"/opencode-go/v1/messages", `{"model":"minimax-m3","stream":true,"max_tokens":50,"messages":[{"role":"user","content":"hi"}]}`}
	routeResp     = replyRoute{"/opencode-go/v1/responses", `{"model":"grok-4.5","stream":true,"input":"hi"}`}
)

// A complete answer reaches the client byte for byte, whatever the provider
// sends or leaves out after its end.
func TestCompleteReplyIsNotTouched(t *testing.T) {
	for _, tc := range []struct {
		name  string
		route replyRoute
		parts []string
	}{
		{"finish reason, no DONE", routeChat, []string{rwRole, rwText, rwStop}},
		{"finish reason, usage, no DONE", routeChat, []string{rwText, rwStop, rwUsage}},
		{"comment after DONE", routeChat, []string{rwText, rwStop, rwDone, ": keep-alive\n\n"}},
		{"cost after DONE", routeChat, []string{rwText, rwStop, rwDone, rwCost}},
		{"complete tool call, then the end", routeChat, []string{rwRole, rwTool1, rwTool2}},
		{"only a DONE without a newline", routeChat, []string{rwText, "data: [DONE]"}},
		{"an answer that quotes a finish", routeChat, []string{strings.Replace(rwText, "hello", `say \"finish_reason\":\"stop\" and \"error\":{}`, 1), rwStop, rwDone}},
		{"empty answer", routeChat, []string{rwRole, rwStop, rwDone}},
		{"ping after message_stop", routeMessages, []string{rwMsg, rwMsgTxt, rwMsgEnd, rwPing}},
		{"comment after response.completed", routeResp, []string{rwResp, rwRespTx, rwRespOK, ": bye\n\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": sse(false, tc.parts...)})
			h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
			status, body, _ := h.post(t, tc.route.path, tc.route.body)
			if want := strings.Join(tc.parts, ""); status != 200 || body != want {
				t.Errorf("status %d, body:\n%s\nwant:\n%s", status, body, want)
			}
			if rec := waitRecord(t, st); rec.Error != "" || rec.Status != 200 {
				t.Errorf("record status %d error %q, want a clean 200", rec.Status, rec.Error)
			}
		})
	}
}

// An answer that is cut after its first content ends with one readable error
// event, also when the cut is in the middle of an event.
func TestCutReplyEndsWithOneReadableError(t *testing.T) {
	half := rwText[:len(rwText)/2]
	for _, tc := range []struct {
		name  string
		route replyRoute
		cut   bool
		parts []string
		typ   string
	}{
		{"chat, clean end", routeChat, false, []string{rwText}, `"upstream_error"`},
		{"chat, inside an event", routeChat, true, []string{rwText, half}, `"upstream_error"`},
		{"chat, after a line", routeChat, true, []string{rwText, strings.TrimSuffix(rwText, "\n")}, `"upstream_error"`},
		{"chat, inside a tool call", routeChat, false, []string{rwRole, rwTool1}, `"upstream_error"`},
		{"messages, inside an event", routeMessages, true, []string{rwMsg, rwMsgTxt, "event: content_block_delta\ndata: {\"ty"}, `"api_error"`},
		{"responses, clean end", routeResp, false, []string{rwResp, rwRespTx}, `"upstream_stream_error"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": sse(tc.cut, tc.parts...)})
			h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
			status, body, _ := h.post(t, tc.route.path, tc.route.body)
			evs := sseEvents(t, body)
			if status != 200 || len(evs) == 0 || !strings.Contains(evs[len(evs)-1], tc.typ) || strings.Count(body, "upstream stream interrupted") != 1 {
				t.Errorf("status %d, body:\n%s\nwant one %s event at the end", status, body, tc.typ)
			}
			if rec := waitRecord(t, st); rec.Error == "" {
				t.Error("the request record has no error")
			}
		})
	}
}

// A provider's own error event is passed on once and recorded; GoProxy does
// not add a second one.
func TestProviderErrorEventIsNotDoubled(t *testing.T) {
	bad := `data: {"error":{"message":"model overloaded","type":"server_error"}}` + "\n\n"
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": func(w http.ResponseWriter, r *http.Request) {
		sse(false, rwText)(w, r)
		time.Sleep(50 * time.Millisecond) // the client has the text by now
		_, _ = io.WriteString(w, bad)
	}})
	h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	if _, body, _ := h.post(t, routeChat.path, routeChat.body); body != rwText+bad {
		t.Errorf("body:\n%s", body)
	}
	if rec := waitRecord(t, st); !strings.Contains(rec.Error, "model overloaded") {
		t.Errorf("record error = %q, want the provider's message", rec.Error)
	}
}

// A translated reply that is cut has exactly one error, in the client's
// format.
func TestCutTranslatedReplyHasOneError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		route replyRoute
		parts []string
		want  string
	}{
		{"responses client on a chat model", replyRoute{"/opencode-go/v1/responses", `{"model":"kimi-k3","stream":true,"input":"hi"}`},
			[]string{rwText}, `"type":"response.failed"`},
		{"chat client on a responses model", replyRoute{"/opencode-go/v1/chat/completions", `{"model":"muse-spark-1.3-contributor","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
			[]string{rwResp, rwRespTx}, `{"error":{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": sse(true, tc.parts...)})
			h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
			_, body, _ := h.post(t, tc.route.path, tc.route.body)
			failed := 0
			for _, ev := range sseEvents(t, body) {
				if strings.Contains(ev, `"message":"upstream`) {
					failed++
				}
			}
			if failed != 1 || !strings.Contains(body, tc.want) || !strings.Contains(body, "hello") {
				t.Errorf("%d error events, want one %s after the text; body:\n%s", failed, tc.want, body)
			}
			if rec := waitRecord(t, st); rec.Error == "" {
				t.Error("the request record has no error")
			}
		})
	}
}

// As long as the client has seen no content, a broken reply moves to the next
// account and the client never notices: on every path, native or translated,
// streaming or not.
func TestBrokenReplyBeforeContentFailsOver(t *testing.T) {
	goodChat := sse(false, rwRole, rwText, rwStop, rwUsage, rwDone)
	goodResp := sse(false, rwResp, rwRespTx, rwRespOK)
	jsonCut := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChat[:len(okChat)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	jsonOK := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, okChat)
	}
	ndjsonCut := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"type":"start"}`+"\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	ndjsonOK := func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"type":"text-delta","text":"hello"}`+"\n"+
			`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":9,"outputTokens":3}}`+"\n")
	}
	noStream := func(r replyRoute) replyRoute {
		return replyRoute{r.path, strings.Replace(r.body, `"stream":true`, `"stream":false`, 1)}
	}
	respOnChat := replyRoute{"/opencode-go/v1/responses", `{"model":"kimi-k3","stream":true,"input":"hi"}`}
	chatOnResp := replyRoute{"/opencode-go/v1/chat/completions", `{"model":"muse-spark-1.3-contributor","stream":true,"messages":[{"role":"user","content":"hi"}]}`}
	ccChat := replyRoute{"/commandcode/v1/chat/completions", `{"model":"deepseek/deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`}
	oc := []config.Account{ocAccount("a"), ocAccount("b")}
	cc := []config.Account{ccAccount("a"), ccAccount("b")}
	for _, tc := range []struct {
		name      string
		route     replyRoute
		accts     []config.Account
		bad, good http.HandlerFunc
	}{
		{"a comment, then nothing", routeChat, oc, sse(false, ": keep-alive\n\n"), goodChat},
		{"only the role", routeChat, oc, sse(true, rwRole), goodChat},
		{"an error event first", routeChat, oc, sse(false, `data: {"error":{"message":"overloaded"}}`+"\n\n"), goodChat},
		{"message_start only", routeMessages, oc, sse(true, rwMsg, rwPing), sse(false, rwMsg, rwMsgTxt, rwMsgEnd)},
		{"response.created only", routeResp, oc, sse(true, rwResp), goodResp},
		{"plain JSON cut in the middle", noStream(routeChat), oc, jsonCut, jsonOK},
		{"responses client on a chat model", respOnChat, oc, sse(true, rwRole), goodChat},
		{"the same without streaming", noStream(respOnChat), oc, jsonCut, jsonOK},
		{"chat client on a responses model", chatOnResp, oc, sse(true, rwResp), goodResp},
		{"command code", ccChat, cc, ndjsonCut, ndjsonOK},
		{"command code without streaming", noStream(ccChat), cc, ndjsonCut, ndjsonOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, hits := replyFake(t, map[string]http.HandlerFunc{"a": tc.bad, "b": tc.good})
			h, st := replyHarness(t, tc.accts, srv.URL)
			status, body, _ := h.post(t, tc.route.path, tc.route.body)
			if status != 200 || !strings.Contains(body, "hello") || strings.Contains(body, "interrupted") || strings.Contains(body, `"message":"`+"overloaded") {
				t.Errorf("status %d, body:\n%s\nwant the second account's answer", status, body)
			}
			if strings.Contains(body, "response.failed") || hits["a"].Load() != 1 || hits["b"].Load() != 1 {
				t.Errorf("hits a=%d b=%d, want 1 and 1; body:\n%s", hits["a"].Load(), hits["b"].Load(), body)
			}
			rec := waitRecord(t, st)
			if rec.Status != 200 || rec.Error != "" || rec.AccountID != "b" || len(rec.Tries) != 2 || rec.Tries[0].Error == "" {
				t.Errorf("record = status %d error %q account %q tries %+v", rec.Status, rec.Error, rec.AccountID, rec.Tries)
			}
		})
	}
}

// When no other account is left the client gets an error it can act on: a 502
// for a reply that broke off, the provider's own words for its error event.
func TestBrokenReplyWithoutAnotherAccount(t *testing.T) {
	own := `data: {"error":{"message":"content blocked"}}` + "\n\n"
	for _, tc := range []struct {
		name   string
		h      http.HandlerFunc
		status int
		want   string
	}{
		{"broke off", sse(true, rwRole), http.StatusBadGateway, "upstream request failed"},
		{"own error event", sse(false, rwRole, own), http.StatusOK, rwRole + own},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": tc.h})
			h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
			status, body, _ := h.post(t, routeChat.path, routeChat.body)
			if status != tc.status || !strings.Contains(body, tc.want) {
				t.Errorf("status %d body %s; want %d with %q", status, body, tc.status, tc.want)
			}
			if status == http.StatusBadGateway && !json.Valid([]byte(body)) {
				t.Errorf("the 502 body is not JSON: %s", body)
			}
			if rec := waitRecord(t, st); rec.Error == "" {
				t.Error("the request record has no error")
			}
		})
	}
}

// A provider that only keeps the line alive is passed on after a while, so
// the client's own timers see a living connection.
func TestReplyWithoutContentIsPassedOnAfterAWhile(t *testing.T) {
	old := replyHoldBack
	replyHoldBack = 50 * time.Millisecond
	t.Cleanup(func() { replyHoldBack = old })
	first := make(chan struct{})
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 20 {
			_, _ = io.WriteString(w, ": keep-alive\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-first:
				_, _ = io.WriteString(w, rwText+rwStop+rwDone)
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}})
	h, _ := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	resp, err := http.Post(h.ts.URL+routeChat.path, "application/json", strings.NewReader(routeChat.body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 14)
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != ": keep-alive\n\n" {
		t.Fatalf("first bytes %q, %v; want the keep-alive before any content", buf, err)
	}
	close(first)
	if rest, _ := io.ReadAll(resp.Body); !strings.HasSuffix(string(rest), rwText+rwStop+rwDone) {
		t.Fatalf("rest = %q", rest)
	}
}

// An error is never passed on while another account can answer, also when it
// is the first thing the provider says after a long silence.
func TestLateReplyErrorStillFailsOver(t *testing.T) {
	old := replyHoldBack
	replyHoldBack = time.Nanosecond
	t.Cleanup(func() { replyHoldBack = old })
	srv, _ := replyFake(t, map[string]http.HandlerFunc{
		"a": sse(false, `data: {"error":{"message":"overloaded"}}`+"\n\n"),
		"b": sse(false, rwText, rwStop, rwDone),
	})
	h, _ := replyHarness(t, []config.Account{ocAccount("a"), ocAccount("b")}, srv.URL)
	if status, body, _ := h.post(t, routeChat.path, routeChat.body); status != 200 || body != rwText+rwStop+rwDone {
		t.Fatalf("status %d body %q", status, body)
	}
}

// The timer runs only while waiting for the provider, not while the client is
// slow to take what is already there.
func TestStallTimerIgnoresASlowClient(t *testing.T) {
	r := newStallReadCloser(io.NopCloser(strings.NewReader("abcdef")), func() time.Duration { return 40 * time.Millisecond })
	defer r.Close()
	b := make([]byte, 3)
	for range 2 {
		if n, err := r.Read(b); n != 3 || err != nil {
			t.Fatalf("read = %d, %v", n, err)
		}
		time.Sleep(90 * time.Millisecond) // a client that takes its time
	}
	if _, err := r.Read(b); err != io.EOF {
		t.Fatalf("after a slow client: %v, want EOF", err)
	}
}

// Before any content the whole wait is limited, below the 5 minutes after
// which opencode gives up, so there is time to answer or to fail over.
func TestSilentReplyIsGivenUpBeforeTheClientLeaves(t *testing.T) {
	old := upstreamFirstContent
	upstreamFirstContent = 120 * time.Millisecond
	t.Cleanup(func() { upstreamFirstContent = old })
	silent := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			_, _ = io.WriteString(w, ": keep-alive\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	srv, hits := replyFake(t, map[string]http.HandlerFunc{"a": silent, "b": sse(false, rwText, rwStop, rwDone)})
	h, _ := replyHarness(t, []config.Account{ocAccount("a"), ocAccount("b")}, srv.URL)
	status, body, _ := h.post(t, routeChat.path, routeChat.body)
	if status != 200 || body != rwText+rwStop+rwDone || hits["b"].Load() != 1 {
		t.Fatalf("status %d body %q", status, body)
	}
	if upstreamFirstContent = old; old >= 280*time.Second || old < 200*time.Second {
		t.Errorf("first content limit = %v, want between the longest prefill and 280 s", old)
	}
}
