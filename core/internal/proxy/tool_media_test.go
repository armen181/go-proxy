package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/vision"
)

const testPNG = "data:image/png;base64,iVBORw0KGgo="

// decodeMsgs turns a JSON array of chat messages into the []any shape the
// sanitizer works on.
func decodeMsgs(t *testing.T, s string) []any {
	t.Helper()
	var out []any
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatalf("bad test json: %v", err)
	}
	return out
}

func encodeMsgs(t *testing.T, v []any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestToolImageResultReachesModelAsPicture pins the wanted shape: the tool
// message keeps its text as a string, and the picture moves to one user
// message placed directly after the turn's last tool message.
func TestToolImageResultReachesModelAsPicture(t *testing.T) {
	in := decodeMsgs(t, `[
		{"role":"user","content":"look"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"Image read"},{"type":"image_url","image_url":{"url":"`+testPNG+`"}}]},
		{"role":"user","content":"next"}]`)
	out, changed := sanitizeChatMessages(in, "m")
	if !changed {
		t.Fatal("picture in tool result was not rewritten")
	}
	want := decodeMsgs(t, `[
		{"role":"user","content":"look"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":"Image read"},
		{"role":"user","content":[{"type":"text","text":"Attached media from tool result:"},{"type":"image_url","image_url":{"url":"`+testPNG+`"}}]},
		{"role":"user","content":"next"}]`)
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("got  %s\nwant %s", encodeMsgs(t, out), encodeMsgs(t, want))
	}
}

// TestToolImageResultWithoutTextUsesPlaceholder covers a picture-only result.
func TestToolImageResultWithoutTextUsesPlaceholder(t *testing.T) {
	in := decodeMsgs(t, `[
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"`+testPNG+`"}}]}]`)
	out, _ := sanitizeChatMessages(in, "m")
	tool := out[1].(map[string]any)
	if tool["content"] != "Media attached in the following user message." {
		t.Fatalf("tool content = %#v", tool["content"])
	}
	if len(out) != 3 || out[2].(map[string]any)["role"] != "user" {
		t.Fatalf("carrier missing: %s", encodeMsgs(t, out))
	}
}

// TestParallelToolImagesShareOneCarrier checks that the carrier follows all
// tool messages of one assistant turn, in order, and is one message.
func TestParallelToolImagesShareOneCarrier(t *testing.T) {
	in := decodeMsgs(t, `[
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}},
			{"id":"b","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":[{"type":"text","text":"A"},{"type":"image_url","image_url":{"url":"`+testPNG+`"}}]},
		{"role":"tool","tool_call_id":"b","content":[{"type":"text","text":"B"},{"type":"image_url","image_url":{"url":"data:image/png;base64,QQ=="}}]}]`)
	out, _ := sanitizeChatMessages(in, "m")
	if len(out) != 4 {
		t.Fatalf("want assistant, 2 tools, 1 carrier; got %s", encodeMsgs(t, out))
	}
	carrier := out[3].(map[string]any)
	parts := carrier["content"].([]any)
	if len(parts) != 3 || parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != testPNG ||
		parts[2].(map[string]any)["image_url"].(map[string]any)["url"] != "data:image/png;base64,QQ==" {
		t.Fatalf("carrier parts out of order: %s", encodeMsgs(t, parts))
	}
}

// TestToolImageSanitizeIsStable: a second pass over the output changes
// nothing, and the bytes of the body are the same on every turn.
func TestToolImageSanitizeIsStable(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"Image read"},{"type":"image_url","image_url":{"url":"` + testPNG + `"}}]},
		{"role":"user","content":"next"}]}`)
	once, changed := sanitizeChatBody(body, "m")
	if !changed {
		t.Fatal("first pass did not change the body")
	}
	twice, changed2 := sanitizeChatBody(once, "m")
	if changed2 || !bytes.Equal(once, twice) {
		t.Fatalf("second pass changed the body:\n%s\n%s", once, twice)
	}
}

// TestTextOnlyToolArrayUnchanged pins that text-only arrays keep today's
// behaviour: the whole array is stringified as JSON.
func TestTextOnlyToolArrayUnchanged(t *testing.T) {
	in := decodeMsgs(t, `[
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"hi"}]}]`)
	out, _ := sanitizeChatMessages(in, "m")
	if got := out[1].(map[string]any)["content"]; got != `[{"text":"hi","type":"text"}]` {
		t.Fatalf("text-only array changed: %#v", got)
	}
	if len(out) != 2 {
		t.Fatalf("no carrier expected for text-only: %s", encodeMsgs(t, out))
	}
}

// TestOrphanToolImageBecomesUserCarrier: a picture in a tool result without
// its call keeps its text in the user carrier text and its picture in a
// separate carrier, never as base64 text.
func TestOrphanToolImageBecomesUserCarrier(t *testing.T) {
	in := decodeMsgs(t, `[{"role":"tool","tool_call_id":"zz","content":[{"type":"text","text":"Image read"},{"type":"image_url","image_url":{"url":"`+testPNG+`"}}]}]`)
	out, _ := sanitizeChatMessages(in, "m")
	enc := encodeMsgs(t, out)
	if strings.Contains(enc, "base64") && strings.Count(enc, "base64") != 1 {
		t.Fatalf("base64 duplicated: %s", enc)
	}
	if strings.Contains(out[0].(map[string]any)["content"].(string), "base64") {
		t.Fatalf("picture leaked into text: %s", enc)
	}
	if len(out) != 2 {
		t.Fatalf("want text message + carrier: %s", enc)
	}
}

// TestResponsesFunctionOutputWithImageIsPicture covers the Codex path:
// a function_call_output whose output is a list with input_image.
func TestResponsesFunctionOutputWithImageIsPicture(t *testing.T) {
	in := []byte(`{"model":"m","input":[
		{"type":"function_call","call_id":"c1","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":[
			{"type":"input_text","text":"Image read"},
			{"type":"input_image","image_url":"` + testPNG + `"}]}]}`)
	out, ok := responsesToChat(in)
	if !ok {
		t.Fatal("translation refused")
	}
	var doc struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Messages) != 3 {
		t.Fatalf("want assistant, tool, carrier: %s", out)
	}
	if doc.Messages[1]["content"] != "Image read" {
		t.Fatalf("tool content = %#v", doc.Messages[1]["content"])
	}
	carrier, _ := doc.Messages[2]["content"].([]any)
	if doc.Messages[2]["role"] != "user" || len(carrier) != 2 {
		t.Fatalf("carrier = %#v", doc.Messages[2])
	}
}

// TestToolImageCountsAsImageNotBase64 pins the context guard input: a huge
// picture in a tool result must cost the image estimate (estimateJSONTokens),
// not its base64 length.
func TestToolImageCountsAsImageNotBase64(t *testing.T) {
	big := strings.Repeat("A", 4<<20)
	body := []byte(`{"model":"m","messages":[
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"Image read"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + big + `"}}]}]}`)
	nb, changed := sanitizeChatBody(body, "m")
	if !changed {
		t.Fatal("not rewritten")
	}
	var doc struct {
		Messages []any `json:"messages"`
	}
	if err := json.Unmarshal(nb, &doc); err != nil {
		t.Fatal(err)
	}
	var n int
	for _, m := range doc.Messages {
		n += estimateJSONTokens(m)
	}
	if n > 10*imageTokenCost {
		t.Fatalf("context guard estimate %d tokens; base64 counted as text", n)
	}
}

// TestMediaCarrierStaysWithItsToolTurn: the context guard may drop old turns,
// so the picture carrier must travel with its assistant turn, never alone.
func TestMediaCarrierStaysWithItsToolTurn(t *testing.T) {
	in := decodeMsgs(t, `[
		{"role":"system","content":"s"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"Image read"},{"type":"image_url","image_url":{"url":"`+testPNG+`"}}]},
		{"role":"user","content":"next"}]`)
	out, _ := sanitizeChatMessages(in, "m")
	_, units := groupChatUnits(out)
	if len(units) != 2 {
		t.Fatalf("want 2 units (turn with carrier, user), got %d", len(units))
	}
	if len(units[0].msgs) != 3 {
		t.Fatalf("carrier split from its turn: unit0 has %d msgs", len(units[0].msgs))
	}
}

// TestToolImageTextOnlyModelGetsPlaceholder: after the sanitizer, a text-only
// model is still served by the vision bridge, which strips the picture into
// a placeholder inside the carrier message (the base64 never reaches it).
func TestToolImageTextOnlyModelGetsPlaceholder(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"Image read"},{"type":"image_url","image_url":{"url":"` + testPNG + `"}}]}]}`)
	nb, _ := sanitizeChatBody(body, "m")
	b := &vision.Bridge{Enabled: false, Capability: func(string) bool { return false }}
	out, stats := b.MaybeBridge(context.Background(), "m", nb)
	if !stats.Stripped {
		t.Fatalf("bridge did not handle the carrier picture: %+v", stats)
	}
	if bytes.Contains(out, []byte("base64")) {
		t.Fatalf("base64 reached the text-only model: %s", out)
	}
}
