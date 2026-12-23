package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// TestEnvelopePreservesBigInts: a Set on one key must not round the integers
// of untouched keys (json.Unmarshal into map[string]any would turn
// 12345678901234567891 into a float64).
func TestEnvelopePreservesBigInts(t *testing.T) {
	in := []byte(`{"model":"opencode-go/x","seed":12345678901234567891}`)
	env, err := parseEnvelope(in)
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if err := env.Set("model", "x"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	out := env.Bytes()
	if !bytes.Contains(out, []byte("12345678901234567891")) {
		t.Fatalf("big integer lost: %s", out)
	}
	if !bytes.Contains(out, []byte(`"model":"x"`)) {
		t.Fatalf("model not rewritten: %s", out)
	}
}

// TestEnvelopePreservesKeyOrder: keys keep their received order after a Set;
// a new key is appended at the end.
func TestEnvelopePreservesKeyOrder(t *testing.T) {
	in := []byte(`{"z":1,"model":"a","m":[1,2],"a":{"b":true}}`)
	env, err := parseEnvelope(in)
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if err := env.Set("model", "b"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := env.Set("new", 7); err != nil {
		t.Fatalf("Set new: %v", err)
	}
	want := `{"z":1,"model":"b","m":[1,2],"a":{"b":true},"new":7}`
	if got := string(env.Bytes()); got != want {
		t.Fatalf("Bytes() = %s, want %s", got, want)
	}
}

// TestEnvelopeUntouchedIsIdentical: with no Set or Delete the forwarded bytes
// are the received bytes, not a re-encoding.
func TestEnvelopeUntouchedIsIdentical(t *testing.T) {
	in := []byte(`{ "model" : "m", "x" : 1.50 ,"big":1e400 , "messages":[ ] }`)
	env, err := parseEnvelope(in)
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	out := env.Bytes()
	if !bytes.Equal(out, in) {
		t.Fatalf("untouched bytes changed:\n got %s\nwant %s", out, in)
	}
	if &out[0] != &in[0] {
		t.Fatalf("untouched Bytes() must return the input slice itself")
	}
}

// TestEnvelopeMessagesAndDelete: Messages reads the array (messages, else
// input) without copying the values; SetMessages and Delete are spliced in
// place of the array and the key.
func TestEnvelopeMessagesAndDelete(t *testing.T) {
	in := []byte(`{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b,]"}],"stream":true}`)
	env, err := parseEnvelope(in)
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if !env.Stream || env.Model != "m" {
		t.Fatalf("Model=%q Stream=%v", env.Model, env.Stream)
	}
	msgs, err := env.Messages()
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 2 || string(msgs[1]) != `{"role":"assistant","content":"b,]"}` {
		t.Fatalf("messages = %q", msgs)
	}
	env.SetMessages(msgs[1:])
	env.Delete("stream")
	want := `{"model":"m","messages":[{"role":"assistant","content":"b,]"}]}`
	if got := string(env.Bytes()); got != want {
		t.Fatalf("Bytes() = %s, want %s", got, want)
	}
	// "input" is the responses-shaped history key.
	in2 := []byte(`{"model":"m","input":["x"]}`)
	env2, err := parseEnvelope(in2)
	if err != nil {
		t.Fatalf("parseEnvelope input: %v", err)
	}
	if got, _ := env2.Messages(); len(got) != 1 || string(got[0]) != `"x"` {
		t.Fatalf("input messages = %q", got)
	}
}

// TestEnvelopeRejectsNonObject: a body that is not a JSON object is an error,
// so callers keep the old pass-through behaviour for non-JSON.
func TestEnvelopeRejectsNonObject(t *testing.T) {
	for _, in := range []string{``, `[1,2]`, `{"a":`, `"str"`, `{"a":1} trailing`} {
		if _, err := parseEnvelope([]byte(in)); err == nil {
			t.Errorf("parseEnvelope(%q) accepted a non-object body", in)
		}
	}
	if _, err := parseEnvelope([]byte(strings.Repeat(" ", 3) + `{}`)); err != nil {
		t.Errorf("leading whitespace rejected: %v", err)
	}
}

// TestPipelineForwardsReceivedBytes: through the full serveInference path the
// upstream gets the received bytes when nothing is rewritten (big integer,
// key order, number spelling all kept), and a provider-prefix strip changes
// only the model value in place.
func TestPipelineForwardsReceivedBytes(t *testing.T) {
	var mu sync.Mutex
	var seen [][]byte
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	})
	up := httptest.NewServer(mux)
	defer up.Close()
	reg := accounts.NewRegistry(upstream.New(up.URL), nil)
	reg.AddKnown("oc1", "sk-test-bench", true, config.ProviderOpenCode)
	rtr := router.New()
	rtr.Rebuild(reg, nil, config.DefaultSwitchThreshold)
	live := config.NewLiveConfig(config.New())
	srv := New(Options{Accounts: reg, Router: rtr, Client: upstream.New(up.URL), Live: live.Get})

	cases := []struct{ in, want string }{
		{
			in:   `{"z":1.50,"model":"deepseek-v4-flash","seed":12345678901234567891,"a":[{"role":"user","content":"hi é"}],"stream":false}`,
			want: `{"z":1.50,"model":"deepseek-v4-flash","seed":12345678901234567891,"a":[{"role":"user","content":"hi é"}],"stream":false}`,
		},
		{
			in:   `{"z":1.50,"model":"opencode-go/deepseek-v4-flash","seed":12345678901234567891,"a":[{"role":"user","content":"hi"}]}`,
			want: `{"z":1.50,"model":"deepseek-v4-flash","seed":12345678901234567891,"a":[{"role":"user","content":"hi"}]}`,
		},
	}
	for _, c := range cases {
		var rec store.RequestRecord
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		srv.serveInference(req.Context(), w, req, "/v1/chat/completions", http.MethodPost, upstream.AuthBearer, []byte(c.in), &rec)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", w.Code, w.Body.String())
		}
		mu.Lock()
		got := string(seen[len(seen)-1])
		mu.Unlock()
		if got != c.want {
			t.Errorf("forwarded body\n got %s\nwant %s", got, c.want)
		}
	}
}

// TestSanitizeChatBodyKeepsTopLevel: a repaired tool flow re-encodes only the
// messages; the top-level keys keep their order and the big integer keeps its
// digits.
func TestSanitizeChatBodyKeepsTopLevel(t *testing.T) {
	in := `{"z":1,"messages":[{"role":"user","content":"q"},{"role":"tool","tool_call_id":"x","content":"orphan"}],"seed":12345678901234567891,"model":"m"}`
	out, changed := sanitizeChatBody([]byte(in), "m")
	if !changed {
		t.Fatalf("orphan tool message not repaired")
	}
	if !strings.HasPrefix(string(out), `{"z":1,"messages":[`) {
		t.Fatalf("top-level order not kept: %s", out)
	}
	if !strings.Contains(string(out), `"seed":12345678901234567891,"model":"m"}`) {
		t.Fatalf("top-level values changed: %s", out)
	}
}

// Messages returns the elements of the "messages" array (or "input" for
// responses-shaped bodies). A body without either returns nil.
func (e *reqEnvelope) Messages() ([]json.RawMessage, error) {
	if e.msgsReady {
		return e.msgs, nil
	}
	v, ok := e.fields[e.msgKey]
	if !ok {
		e.msgsReady = true
		return nil, nil
	}
	elems, err := splitJSONArray(v)
	if err != nil {
		return nil, err
	}
	e.msgs, e.msgsReady = elems, true
	return elems, nil
}
