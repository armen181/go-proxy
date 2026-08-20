package aging

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// BuildReceipt renders the compact receipt for an aged tool result
// (TOOL_RESULT_AGING_REQUIREMENTS.md §2.2). It carries the byte size, sha256,
// the tool name (when derivable), the "repeat the call" recovery instruction,
// and head/tail previews. Deterministic: identical input → identical receipt.
func BuildReceipt(text, toolName string) string {
	sum := sha256.Sum256([]byte(text))
	hash := hex.EncodeToString(sum[:])
	size := len([]byte(text))

	head := preview(text, PreviewUnits, false)
	tail := preview(text, PreviewUnits, true)

	var b strings.Builder
	fmt.Fprintf(&b, "[Older tool result compacted by GoProxy after the model acted on it: %d bytes, sha256:%s.\n", size, hash)
	if toolName != "" {
		b.WriteString("Repeat the preceding ")
		b.WriteString(toolName)
		b.WriteString(" call with the same arguments if exact or omitted content is needed.\n")
	} else {
		b.WriteString("Repeat the preceding tool call with the same arguments if exact or omitted content is needed.\n")
	}
	b.WriteString("The original result is not retained; only this routed copy was compacted.]\n\n")
	b.WriteString("--- beginning of original result ---\n")
	b.WriteString(head)
	b.WriteString("\n--- omitted middle of original result ---\n")
	b.WriteString(tail)
	b.WriteString("\n--- end of original result ---")
	return b.String()
}

// preview extracts the first (head) or last (tail) PreviewUnits characters of
// text without splitting a UTF-8 rune (surrogate-safe: it operates on runes,
// so multi-byte code points are never cut). The size guard compares RUNES (the
// slicing unit), not bytes — a multi-byte string can have more bytes than runes
// but fewer than n runes, in which case slicing runes[:n] would panic.
func preview(text string, n int, tail bool) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	if !tail {
		return string(runes[:n])
	}
	return string(runes[len(runes)-n:])
}
