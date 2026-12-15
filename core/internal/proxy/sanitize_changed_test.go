package proxy

import (
	"bytes"
	"testing"
)

// TestSanitizeNormalizationOnlyIsApplied pins P9: a body whose only defects
// are in-place normalizations (empty args, null tool content, camelCase
// toolCallId) must still be reported as changed and returned rewritten.
func TestSanitizeNormalizationOnlyIsApplied(t *testing.T) {
	in := `{"model":"glm-5.3","messages":[{"role":"user","content":"x"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":""}}]},
		{"role":"tool","toolCallId":"c1","content":null}]}`
	out, changed := sanitizeChatBody([]byte(in), "glm-5.3")
	if !changed {
		t.Fatal("normalization was discarded")
	}
	for _, want := range []string{`"arguments":"{}"`, `"tool_call_id":"c1"`, `"content":""`} {
		if !bytes.Contains(out, []byte(want)) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
}

// TestSanitizeChangedFalseWhenClean guards the other direction: a body that
// needs no repair must not be reported as changed.
func TestSanitizeChangedFalseWhenClean(t *testing.T) {
	in := `{"model":"m","messages":[{"role":"user","content":"x"},
		{"role":"assistant","content":"ok","tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"done"}]}`
	if out, changed := sanitizeChatBody([]byte(in), "m"); changed {
		t.Fatalf("clean body must not be rewritten: %s", out)
	}
}
