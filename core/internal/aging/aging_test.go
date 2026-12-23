package aging

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func msg(role string, content any) Message {
	return Message{Role: role, Content: content}
}

func toolMsg(id, content string) Message {
	return Message{Role: "tool", ToolCallID: id, Content: content}
}

func asstToolMsg(id, name string) Message {
	return Message{
		Role: "assistant",
		ToolCalls: []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		}{{ID: id, Function: struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}{Name: name, Arguments: "{}"}}},
	}
}

func bigText(n int) string { return strings.Repeat("x", n) }

// fillerPairs returns k small (assistant tool-call, tool-result) message pairs.
// They push an earlier tool result out of the protected frontier window (the
// last `frontier` tool messages are always intact), so tests targeting a single
// large result can still observe aging.
func fillerPairs(k int, prefix string) []Message {
	var out []Message
	for i := 0; i < k; i++ {
		id := prefix + "-f" + itoa(i)
		out = append(out, asstToolMsg(id, "bash"), toolMsg(id, "tiny"))
	}
	return out
}

// fillerTurnsStr is the JSON-string analog of fillerPairs for MaybeAge bodies
// (comma-joined "asst,tool" turns, each with a leading comma).
func fillerTurnsStr(k int, prefix string) string {
	var sb strings.Builder
	for i := 0; i < k; i++ {
		sb.WriteString("," + toolTurn(prefix+"-f"+itoa(i), "bash", "tiny"))
	}
	return sb.String()
}

// TestAgeBasic qualifies: >32KiB, textual, followed by an assistant message.
// Four filler tool turns follow it so it sits outside the protected frontier.
func TestAgeBasic(t *testing.T) {
	big := bigText(40 << 10)
	msgs := []Message{
		msg("user", "run git diff"),
		asstToolMsg("call-1", "bash"),
		toolMsg("call-1", big),
	}
	msgs = append(msgs, fillerPairs(4, "call")...)
	msgs = append(msgs, msg("assistant", "done"))
	out, st := AgeMessages(msgs, Options{})
	if st.Aged != 1 {
		t.Fatalf("aged = %d, want 1", st.Aged)
	}
	// role + tool_call_id intact; content is the receipt.
	tm := out[2]
	if tm.Role != "tool" || tm.ToolCallID != "call-1" {
		t.Fatalf("tool message mutated: %+v", tm)
	}
	rcpt, ok := tm.Content.(string)
	if !ok || !strings.Contains(rcpt, "sha256:") || !strings.Contains(rcpt, "bash") {
		t.Fatalf("content not a receipt: %v", tm.Content)
	}
	if st.BytesSaved <= 0 {
		t.Fatalf("bytes saved = %d", st.BytesSaved)
	}
}

// TestNoActionAfter: no later assistant message → never touched.
func TestNoActionAfter(t *testing.T) {
	big := bigText(40 << 10)
	msgs := []Message{
		msg("user", "run"),
		asstToolMsg("call-1", "bash"),
		toolMsg("call-1", big),
		// no assistant after the tool result
	}
	out, st := AgeMessages(msgs, Options{})
	if st.Aged != 0 {
		t.Fatalf("aged = %d, want 0", st.Aged)
	}
	if out[2].Content != big {
		t.Fatalf("unacted result was rewritten")
	}
}

// TestFrontierProtectsNewest: the last `frontier` tool messages stay intact.
func TestFrontierProtectsNewest(t *testing.T) {
	big := bigText(40 << 10)
	// 6 tool results, each followed later by an assistant message, then a
	// final assistant. The LAST 4 tool messages must be protected.
	msgs := []Message{msg("user", "go")}
	for i := 0; i < 6; i++ {
		id := "call-" + itoa(i)
		msgs = append(msgs, asstToolMsg(id, "bash"), toolMsg(id, big))
	}
	msgs = append(msgs, msg("assistant", "all done"))
	out, st := AgeMessages(msgs, Options{})
	// 6 tool messages, frontier 4 → 2 aged (the first two).
	if st.Aged != 2 {
		t.Fatalf("aged = %d, want 2", st.Aged)
	}
	// First two tool messages rewritten; last four intact.
	for i := 0; i < 6; i++ {
		tm := out[2+i*2] // index of the tool message
		content, _ := tm.Content.(string)
		if i < 2 && content == big {
			t.Fatalf("tool %d not aged", i)
		}
		if i >= 2 && content != big {
			t.Fatalf("tool %d was aged despite frontier", i)
		}
	}
}

// TestMinBytesFloor: ≤32KiB never touched.
func TestMinBytesFloor(t *testing.T) {
	small := bigText(10 << 10)
	msgs := []Message{
		msg("user", "run"),
		asstToolMsg("call-1", "bash"),
		toolMsg("call-1", small),
		msg("assistant", "done"),
	}
	_, st := AgeMessages(msgs, Options{})
	if st.Aged != 0 {
		t.Fatalf("small result aged = %d", st.Aged)
	}
}

// TestNonTextualSkipped: parts with no text are not aged.
func TestNonTextualSkipped(t *testing.T) {
	msgs := []Message{
		msg("user", "run"),
		asstToolMsg("call-1", "bash"),
		{Role: "tool", ToolCallID: "call-1", Content: []any{map[string]any{"type": "image", "image": "x"}}},
		msg("assistant", "done"),
	}
	_, st := AgeMessages(msgs, Options{})
	if st.Aged != 0 {
		t.Fatalf("binary result aged = %d", st.Aged)
	}
}

// TestNoSavingsSkipped: a receipt bigger than the original is skipped. The
// receipt has fixed overhead (~2.2KB previews), so a result just over a tiny
// MinBytes floor yields a receipt that does NOT save bytes.
func TestNoSavingsSkipped(t *testing.T) {
	small := bigText(100)
	msgs := []Message{
		msg("user", "run"),
		asstToolMsg("call-1", "bash"),
		toolMsg("call-1", small),
		msg("assistant", "done"),
	}
	// MinBytes=1 so the 100-char result qualifies on size, but the receipt
	// (~2.2KB) is bigger → skipped.
	_, st := AgeMessages(msgs, Options{MinBytes: 1})
	if st.Aged != 0 {
		t.Fatalf("no-savings result aged = %d", st.Aged)
	}
}

// TestReceiptFormat: size, sha256, tool name, recovery, head/tail markers.
func TestReceiptFormat(t *testing.T) {
	text := "hello world " + strings.Repeat("z", 3000)
	rcpt := BuildReceipt(text, "bash")
	sum := sha256.Sum256([]byte(text))
	if !strings.Contains(rcpt, "sha256:"+hex.EncodeToString(sum[:])) {
		t.Fatalf("receipt missing sha256")
	}
	if !strings.Contains(rcpt, "Repeat the preceding bash call") {
		t.Fatalf("receipt missing tool name + recovery")
	}
	if !strings.Contains(rcpt, "--- beginning of original result ---") ||
		!strings.Contains(rcpt, "--- omitted middle of original result ---") ||
		!strings.Contains(rcpt, "--- end of original result ---") {
		t.Fatalf("receipt missing markers")
	}
	if !strings.Contains(rcpt, "hello world") {
		t.Fatalf("receipt missing head preview")
	}
}

// TestReceiptDeterministic: identical input → identical receipt.
func TestReceiptDeterministic(t *testing.T) {
	a := BuildReceipt("some content "+strings.Repeat("q", 5000), "tool")
	b := BuildReceipt("some content "+strings.Repeat("q", 5000), "tool")
	if a != b {
		t.Fatalf("receipt not deterministic")
	}
}

// TestPreviewSurrogateSafe: multi-byte runes never split.
func TestPreviewSurrogateSafe(t *testing.T) {
	text := strings.Repeat("é", 5000) // é is 2 bytes
	head := preview(text, PreviewUnits, false)
	if !utf8.ValidString(head) {
		t.Fatalf("head is invalid UTF-8 (split rune)")
	}
	if len([]rune(head)) != PreviewUnits {
		t.Fatalf("head runes = %d, want %d", len([]rune(head)), PreviewUnits)
	}
	tail := preview(text, PreviewUnits, true)
	if !utf8.ValidString(tail) {
		t.Fatalf("tail is invalid UTF-8 (split rune)")
	}
	if len([]rune(tail)) != PreviewUnits {
		t.Fatalf("tail runes = %d, want %d", len([]rune(tail)), PreviewUnits)
	}
}

// TestToolCallIDPreservedAcrossAging: tool_call_id survives the rewrite.
func TestToolCallIDPreservedAcrossAging(t *testing.T) {
	big := bigText(40 << 10)
	msgs := []Message{
		msg("user", "run"),
		asstToolMsg("call-xyz", "bash"),
		toolMsg("call-xyz", big),
	}
	msgs = append(msgs, fillerPairs(4, "call")...)
	msgs = append(msgs, msg("assistant", "done"))
	out, _ := AgeMessages(msgs, Options{})
	if out[2].ToolCallID != "call-xyz" {
		t.Fatalf("tool_call_id lost: %q", out[2].ToolCallID)
	}
}

// --- MaybeAge (body-rewrite entry) ---

func toolBody(extraTop string, msgs string) []byte {
	if extraTop == "" {
		return []byte(`{"model":"deepseek-v4-flash","messages":[` + msgs + `]}`)
	}
	return []byte(`{"model":"deepseek-v4-flash","stream":false,` + extraTop + `,"messages":[` + msgs + `]}`)
}

func toolTurn(toolID, toolName, content string) string {
	return `{"role":"assistant","tool_calls":[{"id":"` + toolID + `","type":"function","function":{"name":"` + toolName + `","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"` + toolID + `","content":` + jsonString(content) + `}`
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestMaybeAgeLargeToolResult: a body with a large acted-on tool result is
// rewritten — receipt in the output, changed=true, all top-level fields +
// tool_call_id preserved.
func TestMaybeAgeLargeToolResult(t *testing.T) {
	big := bigText(40 << 10)
	body := toolBody(`"custom":"field","tools":[{"type":"function","function":{"name":"bash"}}]`,
		toolTurn("call-1", "bash", big)+fillerTurnsStr(4, "call")+`,{"role":"assistant","content":"done"}`)

	out, st, changed := MaybeAge(body, Options{}, nil)
	if !changed {
		t.Fatalf("changed = false, want true")
	}
	if st.Aged != 1 || st.BytesSaved <= 0 {
		t.Fatalf("stats = %+v, want aged 1 + savings", st)
	}
	if string(out) == string(body) {
		t.Fatalf("output identical to input")
	}

	// Top-level fields preserved.
	for _, key := range []string{`"custom":"field"`, `"stream":false`, `"tools":`, `"model":"deepseek-v4-flash"`} {
		if !strings.Contains(string(out), key) {
			t.Fatalf("output lost top-level %s: %s", key, out)
		}
	}
	// Receipt present; original gone; tool_call_id intact; assistant msg kept.
	if !strings.Contains(string(out), "Older tool result compacted by GoProxy") {
		t.Fatalf("output missing receipt: %s", out)
	}
	if strings.Contains(string(out), big) {
		t.Fatalf("output still carries the original bytes")
	}
	if !strings.Contains(string(out), `"tool_call_id":"call-1"`) {
		t.Fatalf("tool_call_id lost in output: %s", out)
	}
	if !strings.Contains(string(out), `"content":"done"`) {
		t.Fatalf("later assistant message lost: %s", out)
	}
	// The receipt mentions the tool name (recovery instruction).
	if !strings.Contains(string(out), "Repeat the preceding bash call") {
		t.Fatalf("receipt missing tool name: %s", out)
	}
}

// TestMaybeAgeNoQualifyingResult: no qualifying tool result → byte-identical
// body, changed=false.
func TestMaybeAgeNoQualifyingResult(t *testing.T) {
	body := toolBody(`"custom":"field"`,
		`{"role":"user","content":"hi"},`+toolTurn("call-1", "bash", "tiny"))
	out, st, changed := MaybeAge(body, Options{}, nil)
	if changed {
		t.Fatalf("changed = true for a small result")
	}
	if string(out) != string(body) {
		t.Fatalf("output not byte-identical:\n got %s\nwant %s", out, body)
	}
	if st.Aged != 0 || st.BytesSaved != 0 {
		t.Fatalf("stats must be zeroed for nothing-qualified: %+v", st)
	}
}

// TestMaybeAgeRetentionHook: the retain hook receives the PRE-receipt text of
// every aged result (and is not called when nothing is aged).
func TestMaybeAgeRetentionHook(t *testing.T) {
	big := bigText(40 << 10)
	body := toolBody("", toolTurn("call-1", "bash", big)+fillerTurnsStr(4, "call")+`,{"role":"assistant","content":"done"}`)

	var retained []string
	_, _, changed := MaybeAge(body, Options{}, func(text string) bool {
		retained = append(retained, text)
		return true
	})
	if !changed {
		t.Fatalf("changed = false")
	}
	if len(retained) != 1 {
		t.Fatalf("retain calls = %d, want 1", len(retained))
	}
	if retained[0] != big {
		t.Fatalf("retain got %d bytes, want the original %d bytes", len(retained[0]), len(big))
	}
	// Nothing qualified → hook not called.
	var calls int
	_, _, changed = MaybeAge(toolBody("", `{"role":"user","content":"hi"}`), Options{}, func(string) bool {
		calls++
		return true
	})
	if changed || calls != 0 {
		t.Fatalf("nothing-qualified: changed=%v calls=%d, want false/0", changed, calls)
	}
}

// TestMaybeAgeRetainFalseForwardsUnaged: when retention is enabled but the
// retain hook returns false (write failure / at cap), the request must be
// forwarded UNAGED — shipping the receipt would destroy the only copy of the
// original with nothing retained (R3.3/R3.8).
func TestMaybeAgeRetainFalseForwardsUnaged(t *testing.T) {
	big := bigText(40 << 10)
	body := toolBody("", toolTurn("call-1", "bash", big)+fillerTurnsStr(4, "call")+`,{"role":"assistant","content":"done"}`)
	out, _, changed := MaybeAge(body, Options{}, func(string) bool { return false })
	if changed {
		t.Fatalf("changed = true, want false (forward uncompacted on retain failure)")
	}
	if string(out) != string(body) {
		t.Fatalf("body was modified despite retain failure")
	}
	if strings.Contains(string(out), "Older tool result compacted by GoProxy") {
		t.Fatalf("receipt shipped despite retain failure (original would be lost)")
	}
}

// TestFrontierExactlyNProtectsAll: with EXACTLY `frontier` tool messages, all
// of them are protected (the spec's "the last N are always intact"). Guards
// the > vs >= off-by-one.
func TestFrontierExactlyNProtectsAll(t *testing.T) {
	big := bigText(40 << 10)
	msgs := []Message{msg("user", "go")}
	for i := 0; i < 4; i++ { // exactly 4 tool messages, frontier default 4
		id := "call-" + itoa(i)
		msgs = append(msgs, asstToolMsg(id, "bash"), toolMsg(id, big))
	}
	msgs = append(msgs, msg("assistant", "all done"))
	_, st := AgeMessages(msgs, Options{})
	if st.Aged != 0 {
		t.Fatalf("aged = %d, want 0 (exactly-frontier case protects all)", st.Aged)
	}
}

// TestMixedContentSkipped: a tool result with text AND a binary part is never
// aged (aging would replace the parts array with a string, destroying the
// binary part) — R1.5.
func TestMixedContentSkipped(t *testing.T) {
	big := bigText(40 << 10)
	parts := []any{
		map[string]any{"type": "text", "text": big},
		map[string]any{"type": "image", "image": "x"},
	}
	msgs := []Message{
		msg("user", "run"),
		asstToolMsg("call-1", "bash"),
		{Role: "tool", ToolCallID: "call-1", Content: parts},
		msg("assistant", "done"),
	}
	_, st := AgeMessages(msgs, Options{})
	if st.Aged != 0 {
		t.Fatalf("mixed text+binary result aged = %d, want 0", st.Aged)
	}
}

// TestPreviewByteRuneMismatchNoPanic: a string with MORE bytes than runes but
// fewer than n runes must not panic (the old byte-guard / rune-slice mismatch).
func TestPreviewByteRuneMismatchNoPanic(t *testing.T) {
	// 400 CJK chars = 1200 bytes (> 1024? no) — use enough to exceed the byte
	// threshold while staying under n runes. 900 × 3-byte runes = 2700 bytes,
	// 900 runes (< 1024).
	text := strings.Repeat("中", 900)
	if len(text) <= PreviewUnits {
		t.Fatalf("test precondition broken: bytes %d should exceed %d", len(text), PreviewUnits)
	}
	if len([]rune(text)) >= PreviewUnits {
		t.Fatalf("test precondition broken: runes %d should be under %d", len([]rune(text)), PreviewUnits)
	}
	head := preview(text, PreviewUnits, false) // would panic on the old code
	tail := preview(text, PreviewUnits, true)
	if head != text || tail != text {
		t.Fatalf("short-rune string should be returned whole")
	}
}

// TestMaybeAgePartsContent: a tool result with [{type:"text"}] parts is aged
// like a string result.
func TestMaybeAgePartsContent(t *testing.T) {
	big := bigText(40 << 10)
	parts := `[{"type":"text","text":` + jsonString(big) + `}]`
	body := toolBody("", toolTurn("call-1", "bash", parts)+fillerTurnsStr(4, "call")+`,{"role":"assistant","content":"done"}`)
	out, st, changed := MaybeAge(body, Options{}, nil)
	if !changed || st.Aged != 1 {
		t.Fatalf("changed=%v aged=%d, want true/1", changed, st.Aged)
	}
	if !strings.Contains(string(out), "Older tool result compacted by GoProxy") {
		t.Fatalf("parts result not aged: %s", out)
	}
}

// TestMaybeAgeInvalidJSON: a non-JSON body is returned byte-identical.
func TestMaybeAgeInvalidJSON(t *testing.T) {
	body := []byte(`not json at all`)
	out, st, changed := MaybeAge(body, Options{}, nil)
	if changed || string(out) != string(body) || st.Aged != 0 {
		t.Fatalf("invalid JSON: changed=%v, out=%q", changed, out)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d [20]byte
	i := len(d)
	for n > 0 {
		i--
		d[i] = byte('0' + n%10)
		n /= 10
	}
	return string(d[i:])
}

// Only the content of the shortened tool results changes: every other field of
// every message stays, also the ones GoProxy does not know.
func TestMaybeAgeKeepsAllFields(t *testing.T) {
	big := bigText(40 << 10)
	turn := func(id string) string {
		return `{"role":"assistant","content":null,"reasoning_content":"I think","tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"bash","arguments":"{}"},"index":0}]},` +
			`{"role":"tool","tool_call_id":"` + id + `","content":"` + big + `","cache_control":{"type":"ephemeral"}}`
	}
	first := `{"role":"user","content":[{"type":"text","text":"a < b & 12345678901234567890","cache_control":{"type":"ephemeral"}}],"name":"me"}`
	body := `{"model":"m","messages":[` + first + `,` + turn("a") + `,` + turn("b") + `,{"role":"assistant","content":"done"}]}`
	out, st, changed := MaybeAge([]byte(body), Options{Frontier: 1}, nil)
	if !changed || st.Aged != 1 {
		t.Fatalf("aged %+v", st)
	}
	parse := func(b []byte) []map[string]any {
		var d struct{ Messages []map[string]any }
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.UseNumber()
		if err := dec.Decode(&d); err != nil {
			t.Fatal(err)
		}
		return d.Messages
	}
	want, got := parse([]byte(body)), parse(out)
	if s, _ := got[2]["content"].(string); !strings.Contains(s, "compacted by GoProxy") {
		t.Errorf("receipt = %.80v", got[2]["content"])
	}
	want[2]["content"] = got[2]["content"]
	if !reflect.DeepEqual(got, want) {
		t.Errorf("messages changed:\n%.900v\n%.900v", got, want)
	}
}
