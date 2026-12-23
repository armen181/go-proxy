package proxy

// Upstream context-window guard (middle-out truncation).
//
// On 2026-09-10 a codex session on deepseek-flash failed twice with:
//
//	[invalid_request_error] This model's maximum context length is 1048576
//	tokens. However, you requested 1722542 tokens (1722542 in the messages,
//	0 in the completion).
//
// Root cause: histories grow unbounded. serveInference translated
// (responses→chat) and sanitized (tool-flow repair) but never estimated or
// truncated — sanitize preserves every turn, estimateInputTokens caps at
// 1000 (TPM only), and tool-result aging is off by default. Codex-side
// auto_compact_token_limit (200000 in the catalog) did not stop this
// session, so the proxy — which sees the final forwarded shape for every
// client — is the right last line of defence.
//
// enforceChatContextLimit / enforceResponsesContextLimit estimate the
// request against the model's upstream window and, when over budget, drop
// whole turns oldest-first while keeping:
//   - leading system/developer messages (incl. translated instructions),
//   - the most recent turn(s),
//   - tool-turn atomicity (assistant tool_calls + its tool outputs are one
//     unit and are never split — re-splitting would re-create the 400 shape
//     the sanitizer just repaired),
//   - reasoning_content / reasoning items inside their own turn (stripping
//     thinking-mode reasoning 400s the NEXT turn upstream).
//
// A request whose minimal keep-set (system + newest turn) still exceeds the
// window cannot be saved by dropping history: the caller must reject it
// with 400 + compaction guidance (writeContextOverflow) instead of burning
// an upstream call that can only 400.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/jsonx"
)

const (
	// charsPerToken is the estimation heuristic: average English/code text
	// carries ~4 bytes per token. Applied to the JSON encoding (which adds
	// syntax overhead), the estimate deliberately over-counts slightly, so
	// the guard fires BEFORE the upstream window is hit.
	charsPerToken = 4
	// perMessageOverhead covers per-message framing tokens the char
	// heuristic misses (role tags, separators).
	perMessageOverhead = 4
	// defaultOutputReserve is held back for the completion when the client
	// did not request an explicit max output size (agentic coding turns can
	// produce long outputs + thinking traces).
	defaultOutputReserve = 16384
	// minOutputReserve is the most that is held back for the reply before
	// history is dropped. A client may allow far longer replies (DSH: 384000
	// tokens); then fitMaxOutput lowers that limit instead.
	minOutputReserve = 32_000
	// taskShare is the part of the budget (1/n) the user's task may take to
	// stay when the history after it is dropped.
	taskShare = 8
	// contextSafetyMargin is extra headroom below the hard window so
	// estimator-vs-upstream-tokenizer drift cannot push a truncated request
	// back over the limit.
	contextSafetyMargin = 2048
	// imageTokenCost is what one image part counts for. Images travel as
	// base64 (hundreds of KB) but are billed a few hundred tokens (~180
	// measured on deepseek-v4.1-flash); 1600 covers high-detail vision
	// models. Counting the base64 length instead inflated screenshot-heavy
	// sessions ~3x and trimmed them far below the real window.
	imageTokenCost = 1600
)

// contextLimitOf is the guard budget source: the input limit when the catalog
// publishes one (gpt-5.6-luna: 922k input inside a 1.05M window), else the
// context window. 0 means unknown (no guard).
func contextLimitOf(f config.Facts) int {
	if f.InputLimit > 0 {
		return f.InputLimit
	}
	return f.ContextWindow
}

// clampMaxOutput lowers any explicit output-token field above the model's
// catalog cap (maxOut > 0) to that cap. Absent fields stay absent (the
// upstream default applies); the body is returned unchanged when nothing
// needs clamping.
func clampMaxOutput(body []byte, maxOut int) []byte {
	if maxOut <= 0 {
		return body
	}
	env, err := parseEnvelope(body)
	if err != nil {
		return body
	}
	changed := false
	for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		raw, ok := env.fields[k]
		if !ok {
			continue
		}
		var v any
		if json.Unmarshal(raw, &v) != nil {
			continue
		}
		if n := intAny(v); n > maxOut {
			if env.Set(k, maxOut) == nil {
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	return env.Bytes()
}

// estimateTextTokens approximates the token cost of a text string. ASCII
// bytes count at charsPerToken (4) per token; non-ASCII runes count at 1.5 per
// token (Armenian, CJK and other non-Latin scripts tokenize far denser than
// bytes/4 suggests). The result is never below bytes/4, so byte-heavy scripts
// (CJK, 3 bytes per rune) stay conservative. Rounded up.
func estimateTextTokens(s string) int {
	ascii, runes := 0, 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			runes++
		}
	}
	byRunes := (ascii+charsPerToken-1)/charsPerToken + (runes*2+2)/3
	if byBytes := len(s) / charsPerToken; byBytes > byRunes {
		return byBytes
	}
	return byRunes
}

// estimateJSONTokens approximates the token cost of one message/item plus
// framing overhead. It walks the decoded value: string content is estimated
// with estimateTextTokens (rune-aware), JSON structure (keys, quotes, colons,
// separators) costs a few tokens per entry, and image parts count
// imageTokenCost each instead of their base64 length.
func estimateJSONTokens(v any) int {
	return jsonValueTokens(v) + perMessageOverhead
}

func jsonValueTokens(v any) int {
	switch x := v.(type) {
	case string:
		return estimateTextTokens(x) + 2
	case map[string]any:
		switch strAny(x["type"]) {
		case "image_url", "input_image", "image":
			return imageTokenCost
		}
		n := 2
		for k, e := range x {
			n += estimateTextTokens(k) + 3 + jsonValueTokens(e)
		}
		return n
	case []any:
		n := 2
		for _, e := range x {
			n += jsonValueTokens(e) + 1
		}
		return n
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return 0
		}
		return len(b)/charsPerToken + 1
	}
}

// cacheStableKeepFrom widens a minimal cut (units[:minKeepFrom] dropped) so
// the dropped prefix ends on a chunk boundary of cumulative estimated tokens.
// The boundary depends only on the (unchanging) oldest history, so a
// conversation that keeps growing keeps the SAME cut — and the same prompt
// prefix, which the upstream prompt cache needs — until it has grown by a
// whole chunk, instead of moving the cut (a cache miss) on every turn. The
// newest unit is always kept.
func cacheStableKeepFrom(unitTokens []int, minKeepFrom, chunk int) int {
	if minKeepFrom <= 0 || chunk <= 0 || len(unitTokens) == 0 {
		return minKeepFrom
	}
	need := 0
	for _, t := range unitTokens[:minKeepFrom] {
		need += t
	}
	target := ((need + chunk - 1) / chunk) * chunk
	last := len(unitTokens) - 1
	cum := 0
	for k := 0; k < last; k++ {
		if k >= minKeepFrom && cum >= target {
			return k
		}
		cum += unitTokens[k]
	}
	return last
}

// fitMaxOutput lowers the reply limit of a request to what the window has left
// after a prompt of est tokens. Providers refuse a request whose prompt and
// reply limit together are longer than the window.
func fitMaxOutput(body []byte, f config.Facts, est int) []byte {
	if est <= 0 || contextLimitOf(f) <= 0 {
		return body
	}
	return clampMaxOutput(body, max(max(f.ContextWindow, f.InputLimit)-contextSafetyMargin-est, 1024))
}

// outputReserve is what is held back for the reply: the limit the client set
// in the body (chat: max_tokens/max_completion_tokens, responses:
// max_output_tokens) within [1024, minOutputReserve] and at most limit/2;
// default when absent.
func outputReserve(doc map[string]any, limit int) int {
	reserve := 0
	for _, k := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if n := intAny(doc[k]); n > 0 {
			reserve = n
			break
		}
	}
	if reserve <= 0 {
		reserve = defaultOutputReserve
	}
	reserve = min(max(reserve, 1024), minOutputReserve)
	if cap := limit / 2; cap > 0 && reserve > cap {
		reserve = cap
	}
	return reserve
}

// contextBudget is the input-token budget: the hard window minus the held
// completion reserve minus the safety margin.
func contextBudget(limit, reserve int) int {
	b := limit - reserve - contextSafetyMargin
	if b < 1024 {
		b = 1024
	}
	return b
}

// contextTruncation describes a successful guard pass that rewrote history.
type contextTruncation struct {
	Truncated bool
	Model     string
	Limit     int
	Budget    int
	EstBefore int
	EstAfter  int
	// DroppedMsgs / KeptMsgs count chat messages (or responses input
	// items); DroppedUnits counts whole dropped turns.
	DroppedMsgs  int
	KeptMsgs     int
	DroppedUnits int
}

// contextOverflow is returned when even the minimal keep-set (pinned system
// + newest turn) exceeds the budget: history-dropping cannot save the
// request. It implements error for the request log.
type contextOverflow struct {
	Model     string
	Estimated int
	Limit     int
	Budget    int
	// SingleTurn is true when one turn alone exceeds the budget (as opposed
	// to pinned system instructions alone exceeding it).
	SingleTurn bool
}

func (e *contextOverflow) Error() string {
	return fmt.Sprintf("context overflow for model %s: estimated ~%d tokens exceeds the %d-token window (input budget ~%d)", e.Model, e.Estimated, e.Limit, e.Budget)
}

// overflowGuidance is the user-facing recovery message: what to do now plus
// what the guard already tried.
func (e *contextOverflow) guidance(dropped int) string {
	kept := ""
	if dropped > 0 {
		kept = fmt.Sprintf(" The proxy already dropped the %d oldest message(s) and kept only the newest turn, which still does not fit.", dropped)
	}
	return fmt.Sprintf("model %s context overflow: estimated ~%d tokens exceeds the %d-token window (input budget ~%d).%s "+
		"Start a new session or run /compact, then retry; reduce large tool outputs (long command results, dumps), "+
		"lower the reasoning effort, and avoid pasting huge files inline. If a single tool result is that large, "+
		"fetch only the needed slice instead of the whole output.",
		e.Model, e.Estimated, e.Limit, e.Budget, kept)
}

// truncationNote is inserted (as a system message / item) where history was
// removed so the model knows earlier turns are gone instead of hallucinating
// them.
func truncationNote(model string, limit, droppedMsgs int) string {
	return fmt.Sprintf("[go-proxy context guard] Dropped %d oldest message(s) to fit %s's %d-token window. "+
		"Earlier tool results and reasoning are no longer visible; ask for anything still needed instead of assuming it.",
		droppedMsgs, model, limit)
}

// ---------------------------------------------------------------------------
// chat shape
// ---------------------------------------------------------------------------

// chatUnit is one atomic history unit: either a single message or a tool
// turn (assistant tool_calls + its tool outputs) that must never be split.
type chatUnit struct {
	msgs   []any
	tokens int
}

// isMediaCarrier reports whether m is the user message the sanitizer built
// for a tool turn's pictures (its first part is the carrier header).
func isMediaCarrier(m map[string]any) bool {
	if strAny(m["role"]) != "user" {
		return false
	}
	parts, ok := m["content"].([]any)
	if !ok || len(parts) == 0 {
		return false
	}
	first, ok := parts[0].(map[string]any)
	return ok && strAny(first["type"]) == "text" && strAny(first["text"]) == mediaCarrierHeader
}

// groupChatUnits splits messages (already sanitized) into pinned system
// prefix + atomic units. Tool outputs always join their assistant's unit;
// stray tools with no open turn join the previous tool unit when adjacent,
// else stand alone (the caller re-sanitizes after truncation, which drops
// any orphan that survives).
func groupChatUnits(msgs []any) (pinned []any, units []chatUnit) {
	i := 0
	for i < len(msgs) {
		mm, ok := msgs[i].(map[string]any)
		if !ok {
			break
		}
		if r := strAny(mm["role"]); r == "system" || r == "developer" {
			i++
			continue
		}
		break
	}
	pinned = msgs[:i]
	rest := msgs[i:]

	var cur *chatUnit
	flush := func() {
		if cur != nil {
			units = append(units, *cur)
			cur = nil
		}
	}
	for _, m := range rest {
		mm, ok := m.(map[string]any)
		if !ok {
			flush()
			units = append(units, chatUnit{msgs: []any{m}, tokens: estimateJSONTokens(m)})
			continue
		}
		switch {
		case strAny(mm["role"]) == "assistant" && isAssistantToolCalls(m):
			flush()
			cur = &chatUnit{msgs: []any{m}, tokens: estimateJSONTokens(m)}
		case strAny(mm["role"]) == "tool" && cur != nil:
			cur.msgs = append(cur.msgs, m)
			cur.tokens += estimateJSONTokens(m)
		case cur != nil && isMediaCarrier(mm):
			// The pictures of the open tool turn (sanitizeChatMessages puts
			// them right after its last tool message): one unit with it.
			cur.msgs = append(cur.msgs, m)
			cur.tokens += estimateJSONTokens(m)
		case strAny(mm["role"]) == "tool" && len(units) > 0:
			// Stray tool right after a tool unit (split shape the
			// sanitizer would have merged): re-attach instead of
			// orphaning it into a splittable unit.
			prev := &units[len(units)-1]
			if len(prev.msgs) > 0 {
				if pm, ok := prev.msgs[0].(map[string]any); ok && isAssistantToolCalls(pm) {
					prev.msgs = append(prev.msgs, m)
					prev.tokens += estimateJSONTokens(m)
					continue
				}
			}
			units = append(units, chatUnit{msgs: []any{m}, tokens: estimateJSONTokens(m)})
		default:
			flush()
			units = append(units, chatUnit{msgs: []any{m}, tokens: estimateJSONTokens(m)})
		}
	}
	flush()
	return pinned, units
}

// taskUnits counts the leading units that are the user's task: what the user
// wrote before the first answer. They stay when the history after them is
// dropped, unless they need more than room tokens. The newest unit is never
// counted.
func taskUnits(n int, unit func(int) (first any, items, tokens int), room int) int {
	k := 0
	for ; k < n-1; k++ {
		first, items, tokens := unit(k)
		m, _ := first.(map[string]any)
		if items != 1 || strAny(m["role"]) != "user" || tokens > room {
			break
		}
		room -= tokens
	}
	return k
}

// taskRoom is how many tokens the task may take: a part of the budget, and only
// what the fixed parts and the newest unit leave.
func taskRoom(rawBudget, fixed, newest int) int {
	const note = 200 // the note about the dropped messages
	return min(rawBudget/taskShare, rawBudget-fixed-newest-note)
}

// enforceChatContextLimitFacts is enforceChatContextLimit with the model's
// facts already resolved for the provider that will serve the request.
func enforceChatContextLimitFacts(body []byte, model string, f config.Facts) ([]byte, *contextTruncation, *contextOverflow) {
	b, t, o, _ := enforceChatContextLimitFactsRatio(body, model, f, 1)
	return b, t, o
}

// enforceChatContextLimitFactsRatio applies ratio (actual/raw token estimate,
// with safety margin) to the budget and also returns the raw estimate of the
// body that would be forwarded, so the caller can keep learning the ratio
// from the upstream's prompt_tokens.
func enforceChatContextLimitFactsRatio(body []byte, model string, f config.Facts, ratio float64) ([]byte, *contextTruncation, *contextOverflow, int) {
	if ratio <= 0 {
		ratio = 1
	}
	scale := func(n int) int { return int(float64(n) * ratio) }
	limit := contextLimitOf(f)
	if limit <= 0 {
		return body, nil, nil, 0
	}
	env, err := parseEnvelope(body)
	if err != nil {
		return body, nil, nil, 0
	}
	rawMsgs, err := chatMessagesOf(env)
	if err != nil || len(rawMsgs) == 0 {
		return body, nil, nil, 0
	}
	// Only the messages are decoded in full; the other top-level values the
	// estimate reads (tools, output caps) are decoded alone and the rest of
	// the body is forwarded as received.
	raw := make([]any, len(rawMsgs))
	for i, m := range rawMsgs {
		if json.Unmarshal(m, &raw[i]) != nil {
			return body, nil, nil, 0
		}
	}
	doc := map[string]any{}
	for _, k := range []string{"tools", "max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if v, ok := env.fields[k]; ok {
			var dv any
			if json.Unmarshal(v, &dv) == nil {
				doc[k] = dv
			}
		}
	}
	// Sanitize first (idempotent — serveInference already ran it): grouping
	// below assumes the tool-flow invariant holds.
	msgs, msgsChanged := sanitizeChatMessages(raw, model)
	// idx maps each decoded message to its received bytes while the sanitizer
	// has changed nothing, so kept messages are spliced in without re-encoding.
	var idx map[uintptr]json.RawMessage
	if !msgsChanged {
		idx = chatRawIndex(msgs, rawMsgs)
	}

	toolsTokens := 0
	if t, ok := doc["tools"].([]any); ok && len(t) > 0 {
		for _, tt := range t {
			toolsTokens += estimateJSONTokens(tt)
		}
	}
	pinned, units := groupChatUnits(msgs)
	pinnedTokens := 0
	for _, m := range pinned {
		pinnedTokens += estimateJSONTokens(m)
	}
	estTotal := pinnedTokens + toolsTokens + 8
	for _, u := range units {
		estTotal += u.tokens
	}
	budget := contextBudget(limit, outputReserve(doc, limit))
	rawBudget := int(float64(budget) / ratio)
	if estTotal <= rawBudget {
		return body, nil, nil, estTotal
	}
	if len(units) == 0 {
		// Pinned system/developer messages (and tools) alone exceed the
		// budget: there is no history to drop.
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}

	task := taskUnits(len(units), func(i int) (any, int, int) { return units[i].msgs[0], len(units[i].msgs), units[i].tokens },
		taskRoom(rawBudget, pinnedTokens+toolsTokens+8, units[len(units)-1].tokens))
	pinned = append([]any{}, pinned...)
	for _, u := range units[:task] {
		pinned = append(pinned, u.msgs...)
		pinnedTokens += u.tokens
	}
	units = units[task:]

	// Suffix-keep from the newest turn backwards; the newest turn is
	// unconditional (dropping the user's current question to keep older
	// history would be perverse).
	noteCost := func(dropped int) int {
		if dropped <= 0 {
			return 0
		}
		return estimateJSONTokens(map[string]any{"role": "system", "content": truncationNote(model, limit, dropped)})
	}
	keepFrom := len(units) - 1 // index of oldest kept unit
	keptTokens := 0
	if len(units) > 0 {
		keptTokens = units[len(units)-1].tokens
	}
	if len(units) > 0 && pinnedTokens+toolsTokens+8+keptTokens+noteCost(countMsgs(units[:len(units)-1])) > rawBudget {
		// Even system + newest turn alone does not fit.
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}
	for keepFrom > 0 {
		candidate := keptTokens + units[keepFrom-1].tokens
		if pinnedTokens+toolsTokens+8+candidate+noteCost(countMsgs(units[:keepFrom-1])) > rawBudget {
			break
		}
		keptTokens = candidate
		keepFrom--
	}
	{
		tok := make([]int, len(units))
		for i, u := range units {
			tok[i] = u.tokens
		}
		keepFrom = cacheStableKeepFrom(tok, keepFrom, rawBudget/4)
	}
	droppedUnits := keepFrom // units[:keepFrom] are dropped
	droppedMsgs := countMsgs(units[:keepFrom])
	if droppedMsgs == 0 {
		// Nothing droppable (e.g. only one unit and it fits with system —
		// unreachable given the checks above, but never forward over
		// budget silently).
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}

	out := make([]any, 0, len(pinned)+len(units)-keepFrom+2)
	out = append(out, pinned...)
	out = append(out, map[string]any{"role": "system", "content": truncationNote(model, limit, droppedMsgs)})
	keptMsgs := 0
	for _, u := range units[keepFrom:] {
		out = append(out, u.msgs...)
		keptMsgs += len(u.msgs)
	}
	// Re-sanitize the stitched history (drops any orphan the cut exposed)
	// and verify the result fits; shrink one more unit while over.
	out, outChanged := sanitizeChatMessages(out, model)
	if outChanged {
		idx = nil
	}
	nb, err := encodeChatHistory(env, out, idx)
	if err != nil {
		return body, nil, nil, 0
	}
	estAfter := toolsTokens + 8
	for _, m := range out {
		estAfter += estimateJSONTokens(m)
	}
	for estAfter > rawBudget && keepFrom < len(units)-1 {
		keepFrom++
		droppedUnits = keepFrom
		out = make([]any, 0, len(pinned)+2)
		out = append(out, pinned...)
		droppedMsgs = countMsgs(units[:keepFrom])
		out = append(out, map[string]any{"role": "system", "content": truncationNote(model, limit, droppedMsgs)})
		for _, u := range units[keepFrom:] {
			out = append(out, u.msgs...)
		}
		out, outChanged = sanitizeChatMessages(out, model)
		if outChanged {
			idx = nil
		}
		if nb2, err := encodeChatHistory(env, out, idx); err == nil {
			nb = nb2
		}
		estAfter = toolsTokens + 8
		for _, m := range out {
			estAfter += estimateJSONTokens(m)
		}
	}
	if estAfter > rawBudget {
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}
	keptMsgs = len(out) - len(pinned) - 1 // minus the inserted note
	trunc := &contextTruncation{
		Truncated: true, Model: model, Limit: limit, Budget: budget,
		EstBefore: scale(estTotal), EstAfter: scale(estAfter),
		DroppedMsgs: droppedMsgs, KeptMsgs: keptMsgs, DroppedUnits: droppedUnits,
	}
	return nb, trunc, nil, estAfter
}

func countMsgs(units []chatUnit) int {
	n := 0
	for _, u := range units {
		n += len(u.msgs)
	}
	return n
}

// ---------------------------------------------------------------------------
// responses shape (responses-native models: muse-spark, grok, gpt-5.6-luna)
// ---------------------------------------------------------------------------

// respUnit is one atomic responses input unit: a message, a tool turn
// (function_call group + its outputs), or reasoning attached to its turn.
type respUnit struct {
	items  []any
	tokens int
}

// groupRespUnits splits responses input items into pinned leading system /
// developer items + atomic units. Reasoning items attach to the following
// unit (they belong to that turn); trailing orphan reasoning stands alone.
func groupRespUnits(items []any) (pinned []any, units []respUnit) {
	i := 0
	for i < len(items) {
		mm, ok := items[i].(map[string]any)
		if !ok {
			break
		}
		if t, _ := mm["type"].(string); t == "reasoning" {
			break
		}
		if r, ok := mm["role"].(string); ok && (r == "system" || r == "developer") {
			i++
			continue
		}
		break
	}
	pinned = items[:i]
	rest := items[i:]

	var pendingReasoning []any
	var pendingCalls []any
	var openTool *respUnit
	flushCalls := func() {
		if len(pendingCalls) > 0 {
			u := respUnit{items: append(append([]any{}, pendingReasoning...), pendingCalls...)}
			for _, it := range u.items {
				u.tokens += estimateJSONTokens(it)
			}
			units = append(units, u)
			pendingReasoning = nil
			pendingCalls = nil
		}
	}
	flushTool := func() {
		if openTool != nil {
			units = append(units, *openTool)
			openTool = nil
		}
	}
	for _, it := range rest {
		mm, ok := it.(map[string]any)
		if !ok {
			flushCalls()
			flushTool()
			units = append(units, respUnit{items: []any{it}, tokens: estimateJSONTokens(it)})
			continue
		}
		switch t, _ := mm["type"].(string); t {
		case "reasoning":
			pendingReasoning = append(pendingReasoning, it)
		case "function_call":
			flushTool()
			pendingCalls = append(pendingCalls, it)
		case "function_call_output":
			if len(pendingCalls) > 0 {
				openTool = &respUnit{items: append(append([]any{}, pendingReasoning...), pendingCalls...)}
				for _, x := range openTool.items {
					openTool.tokens += estimateJSONTokens(x)
				}
				pendingReasoning = nil
				pendingCalls = nil
			}
			if openTool != nil {
				openTool.items = append(openTool.items, it)
				openTool.tokens += estimateJSONTokens(it)
				for _, r := range pendingReasoning {
					openTool.items = append(openTool.items, r)
					openTool.tokens += estimateJSONTokens(r)
				}
				pendingReasoning = nil
			} else if len(units) > 0 {
				// Stray output: attach to the previous tool unit when
				// adjacent so the pair is never split apart.
				prev := &units[len(units)-1]
				attached := false
				for _, p := range prev.items {
					if pm, ok := p.(map[string]any); ok && strAny(pm["type"]) == "function_call" {
						attached = true
						break
					}
				}
				if attached {
					prev.items = append(prev.items, it)
					prev.tokens += estimateJSONTokens(it)
				} else {
					units = append(units, respUnit{items: []any{it}, tokens: estimateJSONTokens(it)})
				}
			} else {
				units = append(units, respUnit{items: []any{it}, tokens: estimateJSONTokens(it)})
			}
		default:
			if role, hasRole := mm["role"]; hasRole {
				if len(pendingCalls) > 0 && strAny(role) == "assistant" {
					// Text between a call and its result belongs to the turn.
					pendingCalls = append(pendingCalls, it)
					continue
				}
				flushCalls()
				flushTool()
				u := respUnit{items: append(append([]any{}, pendingReasoning...), it)}
				pendingReasoning = nil
				for _, x := range u.items {
					u.tokens += estimateJSONTokens(x)
				}
				units = append(units, u)
			} else {
				flushCalls()
				flushTool()
				units = append(units, respUnit{items: []any{it}, tokens: estimateJSONTokens(it)})
			}
		}
	}
	flushCalls()
	flushTool()
	if len(pendingReasoning) > 0 {
		u := respUnit{items: pendingReasoning}
		for _, it := range u.items {
			u.tokens += estimateJSONTokens(it)
		}
		units = append(units, u)
	}
	return pinned, units
}

func countRespItems(units []respUnit) int {
	n := 0
	for _, u := range units {
		n += len(u.items)
	}
	return n
}

// enforceResponsesContextLimitFacts is enforceResponsesContextLimit with the
// model's facts already resolved for the serving provider.
func enforceResponsesContextLimitFacts(body []byte, model string, f config.Facts) ([]byte, *contextTruncation, *contextOverflow) {
	b, t, o, _ := enforceResponsesContextLimitFactsRatio(body, model, f, 1)
	return b, t, o
}

func enforceResponsesContextLimitFactsRatio(body []byte, model string, f config.Facts, ratio float64) ([]byte, *contextTruncation, *contextOverflow, int) {
	if ratio <= 0 {
		ratio = 1
	}
	scale := func(n int) int { return int(float64(n) * ratio) }
	limit := contextLimitOf(f)
	if limit <= 0 {
		return body, nil, nil, 0
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, nil, nil, 0
	}
	instrTokens := 0
	if s, ok := doc["instructions"].(string); ok {
		instrTokens = estimateTextTokens(s) + perMessageOverhead
	}
	inArr, _ := doc["input"].([]any)
	if inArr == nil {
		// String input or no input: estimate the whole body; single-turn
		// requests either fit or are rejected as one oversized turn.
		est := estimateTextTokens(string(body)) + perMessageOverhead
		budget := contextBudget(limit, outputReserve(doc, limit))
		rawBudget := int(float64(budget) / ratio)
		if est <= rawBudget {
			return body, nil, nil, est
		}
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(est), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}
	toolsTokens := 0
	if t, ok := doc["tools"].([]any); ok && len(t) > 0 {
		for _, tt := range t {
			toolsTokens += estimateJSONTokens(tt)
		}
	}
	pinned, units := groupRespUnits(inArr)
	pinnedTokens := 0
	for _, it := range pinned {
		pinnedTokens += estimateJSONTokens(it)
	}
	estTotal := instrTokens + pinnedTokens + toolsTokens + 8
	for _, u := range units {
		estTotal += u.tokens
	}
	budget := contextBudget(limit, outputReserve(doc, limit))
	rawBudget := int(float64(budget) / ratio)
	if estTotal <= rawBudget {
		return body, nil, nil, estTotal
	}
	if len(units) == 0 {
		// Instructions and pinned items alone exceed the budget.
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}

	task := taskUnits(len(units), func(i int) (any, int, int) { return units[i].items[0], len(units[i].items), units[i].tokens },
		taskRoom(rawBudget, instrTokens+pinnedTokens+toolsTokens+8, units[len(units)-1].tokens))
	pinned = append([]any{}, pinned...)
	for _, u := range units[:task] {
		pinned = append(pinned, u.items...)
		pinnedTokens += u.tokens
	}
	units = units[task:]

	keepFrom := len(units) - 1
	keptTokens := 0
	if len(units) > 0 {
		keptTokens = units[len(units)-1].tokens
	}
	noteCost := func(dropped int) int {
		if dropped <= 0 {
			return 0
		}
		return estimateJSONTokens(map[string]any{"role": "system", "content": truncationNote(model, limit, dropped)})
	}
	if instrTokens+pinnedTokens+toolsTokens+8+keptTokens+noteCost(countRespItems(units[:len(units)-1])) > rawBudget {
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}
	for keepFrom > 0 {
		candidate := keptTokens + units[keepFrom-1].tokens
		if instrTokens+pinnedTokens+toolsTokens+8+candidate+noteCost(countRespItems(units[:keepFrom-1])) > rawBudget {
			break
		}
		keptTokens = candidate
		keepFrom--
	}
	{
		tok := make([]int, len(units))
		for i, u := range units {
			tok[i] = u.tokens
		}
		keepFrom = cacheStableKeepFrom(tok, keepFrom, rawBudget/4)
	}
	droppedItems := countRespItems(units[:keepFrom])
	if droppedItems == 0 {
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}
	out := make([]any, 0, len(pinned)+len(units)-keepFrom+1)
	out = append(out, pinned...)
	out = append(out, map[string]any{"role": "system", "content": truncationNote(model, limit, droppedItems)})
	for _, u := range units[keepFrom:] {
		out = append(out, u.items...)
	}
	doc["input"] = out
	nb, err := jsonx.Marshal(doc)
	if err != nil {
		return body, nil, nil, 0
	}
	estAfter := instrTokens + toolsTokens + 8
	for _, it := range out {
		estAfter += estimateJSONTokens(it)
	}
	if estAfter > rawBudget {
		return nil, nil, &contextOverflow{Model: model, Estimated: scale(estTotal), Limit: limit, Budget: budget, SingleTurn: true}, 0
	}
	trunc := &contextTruncation{
		Truncated: true, Model: model, Limit: limit, Budget: budget,
		EstBefore: scale(estTotal), EstAfter: scale(estAfter),
		DroppedMsgs: droppedItems, KeptMsgs: len(out) - len(pinned) - 1, DroppedUnits: keepFrom,
	}
	return nb, trunc, nil, estAfter
}

// writeContextOverflow rejects an unsalvageable request with a 400 carrying
// compaction guidance (instead of forwarding it to an upstream 400). The
// shape mirrors OpenAI's context_length_exceeded so Codex/opencode surface
// the message.
func writeContextOverflow(w http.ResponseWriter, path, model string, over *contextOverflow) {
	dropped := 0
	_ = path
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"code":    "context_length_exceeded",
			"message": over.guidance(dropped),
		},
	})
	log.Printf("proxy: context guard rejected model %s: est ~%d tokens > %d window (budget ~%d)", model, over.Estimated, over.Limit, over.Budget)
}

// chatMessagesOf returns the raw elements of the "messages" array. It fails
// when the key is absent or is not an array. Unlike Messages it never falls
// back to "input".
func chatMessagesOf(env *reqEnvelope) ([]json.RawMessage, error) {
	v, ok := env.fields["messages"]
	if !ok {
		return nil, errNotObject
	}
	return splitJSONArray(v)
}

// chatRawIndex maps the identity of each decoded message map to the bytes it
// was decoded from. msgs and raw must be the same messages in the same order.
func chatRawIndex(msgs []any, raw []json.RawMessage) map[uintptr]json.RawMessage {
	if len(msgs) != len(raw) {
		return nil
	}
	idx := make(map[uintptr]json.RawMessage, len(msgs))
	for i, m := range msgs {
		if mm, ok := m.(map[string]any); ok {
			idx[reflect.ValueOf(mm).Pointer()] = raw[i]
		}
	}
	return idx
}

// encodeChatHistory sets the envelope's messages to out and returns the body.
// A message that is still the received map (see chatRawIndex) keeps its bytes;
// anything new, merged or synthesized is encoded.
func encodeChatHistory(env *reqEnvelope, out []any, idx map[uintptr]json.RawMessage) ([]byte, error) {
	raws := make([]json.RawMessage, len(out))
	for i, m := range out {
		if mm, ok := m.(map[string]any); ok && idx != nil {
			if b, ok := idx[reflect.ValueOf(mm).Pointer()]; ok {
				raws[i] = b
				continue
			}
		}
		b, err := jsonx.Marshal(m)
		if err != nil {
			return nil, err
		}
		raws[i] = b
	}
	env.SetMessages(raws)
	return env.Bytes(), nil
}
