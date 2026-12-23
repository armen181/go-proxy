package aging

import (
	"encoding/json"
	"strings"
	"testing"
)

// One original that cannot be kept stays in the request. The others are still
// shortened: sending all of them again would cost the prompt cache.
func TestOneFailedRetainLeavesTheOthersAged(t *testing.T) {
	big := strings.Repeat("<a> & b ", 1000)
	msgs := []any{}
	for _, id := range []string{"one", "two", "three"} {
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "read", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": id + big})
	}
	msgs = append(msgs, map[string]any{"role": "assistant", "content": "done"})
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"messages": msgs})
	body := []byte(sb.String())
	out, st, changed := MaybeAge(body, Options{MinBytes: 1000, Frontier: 1}, func(text string) bool { return !strings.HasPrefix(text, "one") })
	if !changed || st.Aged != 1 {
		t.Fatalf("changed %v, aged %d, want 1", changed, st.Aged)
	}
	if !strings.Contains(string(out), "one"+big) || strings.Contains(string(out), "two"+big) || !strings.Contains(string(out), "three"+big) {
		t.Fatal("want: one unchanged (not kept), two shortened, three unchanged (newest)")
	}
	if saved := int64(len(body) - len(out)); st.BytesSaved < saved-200 || st.BytesSaved > saved+200 {
		t.Fatalf("reported %d bytes saved, really %d", st.BytesSaved, saved)
	}
}
