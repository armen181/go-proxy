package proxy

import "testing"

// Stripping a vendor prefix changes only the model value: big integers,
// key order (including inside tool schemas) and characters stay as received.
func TestBareModelBodyChangesOnlyModel(t *testing.T) {
	in := `{"model":"deepseek/deepseek-v4.1-flash","stream":false,"seed":12345678901234567891,` +
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"z":{},"a":{}}}}}],` +
		`"messages":[{"role":"user","content":"a<b & c"}]}`
	want := `{"model":"deepseek-v4.1-flash","stream":false,"seed":12345678901234567891,` +
		`"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"z":{},"a":{}}}}}],` +
		`"messages":[{"role":"user","content":"a<b & c"}]}`
	if got := string((openCodeBackend{}).WireBody([]byte(in))); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	plain := `{"model":"deepseek-v4.1-flash","seed":12345678901234567891}`
	if got := (openCodeBackend{}).WireBody([]byte(plain)); string(got) != plain {
		t.Fatalf("a bare model id must leave the body untouched: %s", got)
	}
}

// The Open-Design effort repair changes only the effort value, in both the
// chat shape and the Responses shape (where "reasoning" keeps its key order).
func TestRepairReasoningEffortChangesOnlyEffort(t *testing.T) {
	allowed := []string{"low", "medium", "high", "max"}
	cases := []struct{ in, want string }{
		{
			`{"model":"m","seed":12345678901234567891,"reasoning_effort":"xhigh","messages":[{"role":"user","content":"a<b"}]}`,
			`{"model":"m","seed":12345678901234567891,"reasoning_effort":"max","messages":[{"role":"user","content":"a<b"}]}`,
		},
		{
			`{"model":"m","reasoning":{"summary":"auto","effort":"xhigh"},"seed":12345678901234567891}`,
			`{"model":"m","reasoning":{"summary":"auto","effort":"max"},"seed":12345678901234567891}`,
		},
		{
			`{"model":"m","seed":12345678901234567891,"reasoning_effort":"turbo"}`,
			`{"model":"m","seed":12345678901234567891}`,
		},
	}
	for _, c := range cases {
		got, _, ok := repairReasoningEffort([]byte(c.in), allowed)
		if !ok || string(got) != c.want {
			t.Errorf("repair(%s)\n got  %s (ok=%v)\n want %s", c.in, got, ok, c.want)
		}
	}
}
