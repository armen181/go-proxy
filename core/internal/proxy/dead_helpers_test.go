// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package proxy

import (
	"github.com/goproxy/goproxy-core/internal/config"
)

// Len returns the number of cached entries (for tests/diagnostics).
func (c *ResponseCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Size returns the total cached body bytes (for tests/diagnostics).
func (c *ResponseCache) Size() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// closeIdle closes idle connections on every cached client.
func (c *transportCache) closeIdle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ent := range c.m {
		ent.client.CloseIdleConnections()
	}
}

// modelContextLimit returns the upstream-enforced context window (tokens)
// for a model, or 0 when unknown (no guard — forward unchanged and let the
// upstream answer honestly). The table lives in config (shared with the model
// facts the admin/UI expose); DeepSeek V4 keeps the enforced 1000000
// (per the live 400; normalized to 1000000 in the tables).
func modelContextLimit(model string) int {
	return contextLimitOf(config.FactsFor(config.ProviderOpenCode, model))
}

// enforceChatContextLimit estimates a chat.completions body and truncates
// oldest-first when over budget. Returns (body, nil, nil) when under budget
// (body unchanged), (newBody, trunc, nil) when truncated, or
// (nil, nil, over) when unsalvageable. Unknown models pass through.
func enforceChatContextLimit(body []byte, model string) ([]byte, *contextTruncation, *contextOverflow) {
	return enforceChatContextLimitFacts(body, model, config.FactsFor(config.ProviderOpenCode, model))
}

// enforceResponsesContextLimit is the responses-shape counterpart of
// enforceChatContextLimit (same contract).
func enforceResponsesContextLimit(body []byte, model string) ([]byte, *contextTruncation, *contextOverflow) {
	return enforceResponsesContextLimitFacts(body, model, config.FactsFor(config.ProviderOpenCode, model))
}

// openCodeSessionID derives a stable conversation id from a request body
// (used by tests and by callers without request headers).
func openCodeSessionID(body []byte) string {
	return openCodeSessionIDFor(nil, body)
}
