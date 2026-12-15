package upstream

import (
	"testing"
)

// U5: every tool call in a gateway turn must get its own stream index, or
// AI-SDK clients merge parallel calls into one.
func TestCommandStreamParallelToolCallIndexes(t *testing.T) {
	conv := &CommandStreamConverter{}
	lines := []byte(`{"type":"tool-call","toolCallId":"call_a","toolName":"read","input":{"p":"x"}}
{"type":"tool-call","toolCallId":"call_b","toolName":"write","input":{"p":"y"}}
`)
	events := conv.Feed(lines)
	var idx []int
	var ids []string
	for _, ev := range events {
		choices, _ := ev["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		delta, _ := choices[0].(map[string]any)["delta"].(map[string]any)
		tcs, _ := delta["tool_calls"].([]any)
		for _, tc := range tcs {
			m := tc.(map[string]any)
			idx = append(idx, m["index"].(int))
			ids = append(ids, m["id"].(string))
		}
	}
	if len(idx) != 2 {
		t.Fatalf("want 2 tool-call deltas, got %d", len(idx))
	}
	if idx[0] != 0 || idx[1] != 1 {
		t.Fatalf("indexes = %v, want [0 1]", idx)
	}
	if ids[0] != "call_a" || ids[1] != "call_b" {
		t.Fatalf("ids = %v, want preserved [call_a call_b]", ids)
	}
}
