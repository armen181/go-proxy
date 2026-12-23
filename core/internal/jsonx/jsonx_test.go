package jsonx

import (
	"encoding/json"
	"testing"
)

func TestMarshalKeepsTextAsItIs(t *testing.T) {
	b, err := Marshal(map[string]any{"a": "<b> & c", "raw": json.RawMessage(`"<d>"`)})
	if err != nil || string(b) != `{"a":"<b> & c","raw":"<d>"}` {
		t.Fatalf("%s %v", b, err)
	}
	if _, err := Marshal(func() {}); err == nil {
		t.Fatal("no error for a value without JSON")
	}
}
