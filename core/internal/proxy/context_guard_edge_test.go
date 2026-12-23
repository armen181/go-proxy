package proxy

// Edge-case tests for the context guard: nothing droppable must return an
// overflow (never panic), and non-Latin text must be estimated per rune so
// Armenian/CJK-heavy histories are truncated before the upstream 400.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGuardNoPanicOnlyHugeSystemMessage(t *testing.T) {
	huge := strings.Repeat("s", 6<<20) // >1M tokens, pinned system only
	body, _ := json.Marshal(map[string]any{
		"model": "deepseek-flash",
		"messages": []any{
			map[string]any{"role": "system", "content": huge},
		},
	})
	_, trunc, over := enforceChatContextLimit(body, "deepseek-flash")
	if over == nil {
		t.Fatalf("huge system-only request must overflow (trunc=%+v)", trunc)
	}
	if !over.SingleTurn {
		t.Fatal("pinned-only overflow must be flagged SingleTurn")
	}
}

func TestGuardNoPanicResponsesHugeInstructions(t *testing.T) {
	huge := strings.Repeat("i", 6<<20)
	body, _ := json.Marshal(map[string]any{
		"model":        "muse-spark-1.3-contributor",
		"instructions": huge,
		"input":        []any{},
	})
	_, trunc, over := enforceResponsesContextLimit(body, "muse-spark-1.3-contributor")
	if over == nil {
		t.Fatalf("huge instructions with empty input must overflow (trunc=%+v)", trunc)
	}
	if !over.SingleTurn {
		t.Fatal("instructions-only overflow must be flagged SingleTurn")
	}
}

// armenianMessages builds n alternating user/assistant messages of runes
// Armenian letters each (2 UTF-8 bytes per rune, ~0.67 tokens per rune by
// the rune-aware estimate, ~0.5 by a bytes/4 estimate).
func armenianMessages(n, runes int) []any {
	text := strings.Repeat("բ", runes)
	msgs := []any{map[string]any{"role": "system", "content": "sys"}}
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": text})
	}
	return msgs
}

func TestGuardTruncatesNonLatinNearLimit(t *testing.T) {
	// deepseek-flash: 1,000,000-token window; minOutputReserve is held back
	// for the reply, so the input budget is ~966k tokens.
	// 500 x 3000 runes: bytes/4 says ~750k (fits, would be forwarded and 400);
	// rune-aware says ~1M (must truncate).
	body, _ := json.Marshal(map[string]any{
		"model":      "deepseek-flash",
		"max_tokens": 500000,
		"messages":   armenianMessages(500, 3000),
	})
	nb, trunc, over := enforceChatContextLimit(body, "deepseek-flash")
	if over != nil {
		t.Fatalf("chat: must truncate, not reject: %v", over)
	}
	if trunc == nil || !trunc.Truncated {
		t.Fatal("chat: non-Latin history near the limit must be truncated")
	}
	if trunc.EstAfter > trunc.Budget {
		t.Fatalf("chat: truncated est %d still over budget %d", trunc.EstAfter, trunc.Budget)
	}
	if len(nb) >= len(body) {
		t.Fatalf("chat: truncated body (%d bytes) must be smaller than original (%d)", len(nb), len(body))
	}

	// Responses shape, same arithmetic.
	items := make([]any, 0, 500)
	text := strings.Repeat("բ", 3000)
	for i := 0; i < 500; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		items = append(items, map[string]any{"role": role, "content": text})
	}
	rbody, _ := json.Marshal(map[string]any{
		"model":             "muse-spark-1.3-contributor",
		"max_output_tokens": 500000,
		"input":             items,
	})
	_, rtrunc, rover := enforceResponsesContextLimit(rbody, "muse-spark-1.3-contributor")
	if rover != nil {
		t.Fatalf("responses: must truncate, not reject: %v", rover)
	}
	if rtrunc == nil || !rtrunc.Truncated {
		t.Fatal("responses: non-Latin history near the limit must be truncated")
	}
}

func TestEstimateTextTokensRuneAware(t *testing.T) {
	// ASCII: 4 bytes per token.
	if got := estimateTextTokens(strings.Repeat("a", 4000)); got != 1000 {
		t.Fatalf("ascii estimate = %d, want 1000", got)
	}
	// Armenian: 1.5 runes per token (3000 runes -> 2000), never less than bytes/4.
	if got := estimateTextTokens(strings.Repeat("բ", 3000)); got < 2000 {
		t.Fatalf("armenian estimate = %d, want >= 2000", got)
	}
	// CJK (3 bytes/rune): bytes/4 dominates and stays conservative.
	cjk := strings.Repeat("漢", 3000)
	if got := estimateTextTokens(cjk); got < len(cjk)/4 {
		t.Fatalf("cjk estimate = %d, want >= bytes/4 = %d", got, len(cjk)/4)
	}
	if got := estimateTextTokens(""); got != 0 {
		t.Fatalf("empty estimate = %d, want 0", got)
	}
}
