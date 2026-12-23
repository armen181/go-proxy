package upstream

import (
	"encoding/json"
	"strings"
	"testing"
)

// A model sometimes writes broken JSON as arguments. The client keeps that call
// in its history, so refusing it would fail every later turn of the session.
func TestBrokenToolArgumentsDoNotFailTheSession(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"x"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"bash","arguments":"{\"command\": \"ls"}}]},
		{"role":"tool","tool_call_id":"a","content":"Error: invalid arguments"}]}`
	out, _, _, err := ConvertOpenAIRequestMapped([]byte(body))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if !strings.Contains(string(out), `{\"command\": \"ls`) {
		t.Fatalf("the model does not see what it wrote: %s", out)
	}
}

// Newer OpenAI clients send their instructions with the role "developer".
func TestDeveloperMessageIsSent(t *testing.T) {
	out, _, _, err := ConvertOpenAIRequestMapped([]byte(`{"model":"m","messages":[{"role":"developer","content":"RULES"},{"role":"user","content":"x"}]}`))
	if err != nil || !strings.Contains(string(out), "RULES") {
		t.Fatalf("instructions lost: %s %v", out, err)
	}
}

// Large ids stay exact, and < > & stay one character.
func TestToolCallInputIsKeptExactly(t *testing.T) {
	line := `{"type":"tool-call","toolCallId":"x","toolName":"get","input":{"zeta":1, "id":1234567890123456789,"alpha":"<a> & b"}}`
	want := `{"zeta":1,"id":1234567890123456789,"alpha":"<a> & b"}`
	for name, events := range map[string][]map[string]any{
		"FeedLine": (&CommandStreamConverter{}).FeedLine(line),
		"Feed":     (&CommandStreamConverter{}).Feed([]byte(line + "\n")),
	} {
		b, _ := json.Marshal(events)
		var d []struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Function struct{ Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal(b, &d); err != nil || len(d) != 1 {
			t.Fatalf("%s: %s %v", name, b, err)
		}
		if got := d[0].Choices[0].Delta.ToolCalls[0].Function.Arguments; got != want {
			t.Errorf("%s: arguments %s, want %s", name, got, want)
		}
	}
}

func TestConvertedRequestDoesNotGrow(t *testing.T) {
	code := strings.Repeat("<b>{x && y}</b>", 500)
	out, _, _, err := ConvertOpenAIRequestMapped([]byte(`{"model":"m","messages":[{"role":"user","content":"` + code + `"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"` + code + `"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(out), code); n != 2 {
		t.Fatalf("%d of 2 texts are as received", n)
	}
}
