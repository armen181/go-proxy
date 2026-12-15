package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The context guard was the cause of long-session prompt-cache loss: base64
// screenshots inflated its estimate ~50k tokens each (the model is billed a
// few hundred), so it trimmed far below the real window, and it moved the cut
// point on almost every turn, changing the prompt prefix each time.

func bigImageURL(kb int) string {
	return "data:image/png;base64," + strings.Repeat("A", kb*1024)
}

func TestEstimateCountsImagesAtFixedCost(t *testing.T) {
	shapes := map[string]any{
		"openai chat": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "look at this"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": bigImageURL(400)}},
		}},
		"anthropic": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": strings.Repeat("A", 400*1024)}},
		}},
		"responses": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "input_image", "image_url": bigImageURL(400)},
		}},
	}
	for name, m := range shapes {
		got := estimateJSONTokens(m)
		if got < imageTokenCost || got > imageTokenCost+200 {
			t.Errorf("%s: estimate %d tokens, want ~%d (fixed per-image cost, not base64 length)", name, got, imageTokenCost)
		}
	}
	// Text is still counted by length.
	if got := estimateJSONTokens(map[string]any{"role": "user", "content": strings.Repeat("x", 40000)}); got < 10000 {
		t.Errorf("text estimate %d, want >= 10000", got)
	}
}

// 30 screenshots (~200 KiB each) used to estimate ~1.5M tokens and get
// trimmed on a 202k-window model; their real cost is a few thousand tokens.
func TestGuardDoesNotTruncateImageHeavyHistory(t *testing.T) {
	msgs := []any{map[string]any{"role": "system", "content": "sys"}}
	for i := 0; i < 30; i++ {
		msgs = append(msgs,
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": fmt.Sprintf("screenshot %d", i)},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": bigImageURL(200)}},
			}},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("seen %d", i)})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "continue"})
	body, _ := json.Marshal(map[string]any{"model": "glm-5", "max_tokens": 4096, "messages": msgs})
	out, trunc, over := enforceChatContextLimit(body, "glm-5")
	if over != nil || trunc != nil || string(out) != string(body) {
		t.Fatalf("image-heavy history under the real window was rewritten: trunc=%+v over=%v", trunc, over)
	}
}

// chatHistory builds system + n question/answer pairs (~2k est tokens each)
// + a final question.
func chatHistory(n int) []byte {
	msgs := []any{map[string]any{"role": "system", "content": "system prompt"}}
	pad := strings.Repeat("lorem ipsum ", 650) // ~7.8 KB ≈ 2k tokens
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			map[string]any{"role": "user", "content": fmt.Sprintf("question %d %s", i, pad)},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("answer %d", i)})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "final question"})
	b, _ := json.Marshal(map[string]any{"model": "glm-5", "max_tokens": 4096, "messages": msgs})
	return b
}

// firstKept returns the first history message after the pinned system prompt
// and the truncation note — the start of the cached prefix.
func firstKept(t *testing.T, body []byte) string {
	t.Helper()
	var doc struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	for _, m := range doc.Messages {
		c := strAny(m["content"])
		if m["role"] == "system" {
			continue
		}
		if len(c) > 16 {
			c = c[:16]
		}
		return c
	}
	return ""
}

// A conversation that keeps growing by one small turn at a time must keep the
// SAME cut point for many turns (one cache miss per chunk), not move it every
// turn (one cache miss per turn).
func TestGuardTruncationCutIsStableAcrossTurns(t *testing.T) {
	cuts := map[string]bool{}
	var seq []string
	for turn := 0; turn < 20; turn++ {
		out, trunc, over := enforceChatContextLimit(chatHistory(120+turn), "glm-5")
		if over != nil || trunc == nil {
			t.Fatalf("turn %d: want truncation, got trunc=%v over=%v", turn, trunc, over)
		}
		if trunc.EstAfter > trunc.Budget {
			t.Fatalf("turn %d: est after %d over budget %d", turn, trunc.EstAfter, trunc.Budget)
		}
		c := firstKept(t, out)
		cuts[c] = true
		seq = append(seq, c)
	}
	if len(cuts) > 2 {
		t.Fatalf("cut moved %d times over 20 one-turn steps (want <= 2): %v", len(cuts)-1, seq)
	}
}

// Same property for the Responses API shape (Codex).
func TestGuardResponsesCutIsStableAcrossTurns(t *testing.T) {
	pad := strings.Repeat("lorem ipsum ", 650)
	build := func(n int) []byte {
		items := []any{}
		for i := 0; i < n; i++ {
			items = append(items,
				map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": fmt.Sprintf("question %d %s", i, pad)}}},
				map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("answer %d", i)}}})
		}
		items = append(items, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "final"}}})
		b, _ := json.Marshal(map[string]any{"model": "glm-5", "max_output_tokens": 4096, "instructions": "sys", "input": items})
		return b
	}
	cuts := map[string]bool{}
	for turn := 0; turn < 20; turn++ {
		out, trunc, over := enforceResponsesContextLimit(build(120+turn), "glm-5")
		if over != nil || trunc == nil {
			t.Fatalf("turn %d: want truncation, got trunc=%v over=%v", turn, trunc, over)
		}
		var doc struct {
			Input []map[string]any `json:"input"`
		}
		_ = json.Unmarshal(out, &doc)
		for _, it := range doc.Input {
			if it["role"] == "system" {
				continue
			}
			b, _ := json.Marshal(it["content"])
			s := string(b)
			if len(s) > 40 {
				s = s[:40]
			}
			cuts[s] = true
			break
		}
	}
	if len(cuts) > 2 {
		t.Fatalf("responses cut moved %d times over 20 one-turn steps (want <= 2)", len(cuts)-1)
	}
}
