package config

// ModelProtocol is the API format a model speaks upstream. The proxy routes
// to the matching endpoint and rewrites auth accordingly.
type ModelProtocol string

const (
	// ProtocolResponses is the OpenAI Responses API (POST /v1/responses).
	ProtocolResponses ModelProtocol = "responses"
	// ProtocolChat is the OpenAI Chat Completions API (POST /v1/chat/completions).
	ProtocolChat ModelProtocol = "chat"
	// ProtocolMessages is the Anthropic Messages API (POST /v1/messages).
	ProtocolMessages ModelProtocol = "messages"
)

// DefaultModelProtocols maps known model IDs to their upstream protocol
// (ARCHITECTURE.md §2.1, verified against the live catalog 2026-08-16, updated 2026-09-02 for muse-spark).
//
// It ships as config data so it can be updated without a release. Unknown /
// uncatalogued models default to "chat" (see ProtocolForModel).
var builtinModelProtocols = map[string]ModelProtocol{
	// Responses API.
	"grok-4.5":                   ProtocolResponses,
	"gpt-5.6-luna":               ProtocolResponses,
	"muse-spark-1.2-contributor": ProtocolResponses,
	"muse-spark-1.3-contributor": ProtocolResponses,
	// Anthropic Messages API.
	"minimax-m3":   ProtocolMessages,
	"minimax-m2.7": ProtocolMessages,
	"minimax-m2.5": ProtocolMessages,
	"qwen3.8-max":  ProtocolMessages,
	"qwen3.7-max":  ProtocolMessages,
	"qwen3.7-plus": ProtocolMessages,
	"qwen3.6-plus": ProtocolMessages,
	// qwen3.5-plus is in the live catalog and Messages (it is part of the
	// Qwen Messages family).
	"qwen3.5-plus": ProtocolMessages,
	// Everything else in the price table is Chat (deepseek, glm, kimi,
	// mimo, hy3, …).
}

// DefaultModelProtocols returns the built-in protocol map. It is package-level
// and read-only: callers must not modify it.
func DefaultModelProtocols() map[string]ModelProtocol {
	return builtinModelProtocols
}

// ProtocolForModel returns the upstream protocol for a model ID, defaulting
// to "chat" for unknown / uncatalogued models.
func ProtocolForModel(m string) ModelProtocol {
	if p, ok := builtinModelProtocols[m]; ok {
		return p
	}
	return ProtocolChat
}
