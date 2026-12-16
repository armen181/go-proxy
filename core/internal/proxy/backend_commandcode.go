package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// translateCCResponsesBody converts a responses-shaped body to chat for a
// Command Code account. The gateway envelope has no `input` list, so a
// messages-only conversion of a responses body would send an empty history.
// Bodies already in chat shape (any non-responses path) pass through.
func translateCCResponsesBody(path string, body []byte) ([]byte, error) {
	if path != "/v1/responses" {
		return body, nil
	}
	nb, ok := responsesToChat(body)
	if !ok {
		return nil, fmt.Errorf("command code: cannot translate a responses-shaped body to chat")
	}
	return nb, nil
}

// mapModelToCommandSlug rewrites the request body's model field to the
// Command Code gateway slug when a matching GOAT catalog entry exists.
func mapModelToCommandSlug(cmd *upstream.CommandClient, body []byte) ([]byte, error) {
	var doc struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, nil // not JSON / no model — pass through
	}
	if doc.Model == "" {
		return body, nil
	}
	slug := cmd.MapModelToSlug(doc.Model)
	if slug == doc.Model {
		return body, nil
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body, nil
	}
	m["model"] = slug
	return json.Marshal(m)
}

// pipeCommandNonStreaming drains the gateway NDJSON stream, converts it to
// OpenAI chunks, assembles a single chat.completions body and writes it with
// Content-Type: application/json + a real Content-Length. A mid-stream
// gateway error aborts the assembly and surfaces as a 502 JSON error (headers
// are not yet committed here, so an HTTP error status is still possible).
func (s *Server) pipeCommandNonStreaming(w http.ResponseWriter, status int, model string, resp *http.Response) store.Tokens {
	chatBody, usage, gatewayErr := assembleCommandChatCompletion(resp.Body, model, upstream.ToolNameRestore(resp.Request))
	if gatewayErr != "" {
		body := map[string]any{"error": map[string]any{"type": "commandcode_generate_error", "message": gatewayErr}}
		b, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(b)
		return store.Tokens{}
	}
	if chatBody == nil {
		http.Error(w, "failed to assemble response", http.StatusInternalServerError)
		return store.Tokens{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(chatBody)))
	w.WriteHeader(status)
	_, _ = w.Write(chatBody)
	return usage
}

// pipeCommandAsResponses serves the reply of a responses→chat auto-translated
// request that landed on a Command Code account: the gateway NDJSON is
// converted back to the responses shape the client speaks. Streaming clients
// get a converted SSE event stream; non-streaming clients get the JSON result
// object. Conversion failure passes the chat-shaped bytes through (same as
// the untranslated commandcode behavior).
func (s *Server) pipeCommandAsResponses(w http.ResponseWriter, resp *http.Response, streaming bool, model string) store.Tokens {
	if streaming {
		defer func() { _ = resp.Body.Close() }()
		// Upstream headers first: this pipe writes its own SSE, so its
		// stream headers win over whatever the upstream declared.
		copyInferenceHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		streamConv := &upstream.CommandStreamConverter{}
		streamConv.RestoreToolNames(upstream.ToolNameRestore(resp.Request))
		conv := &commandToSSEReader{src: resp.Body, conv: streamConv}
		if flusher, ok := w.(http.Flusher); ok {
			return translateChatStreamToResponses(&flushWriter{w: w, f: flusher}, conv, model)
		}
		return translateChatStreamToResponses(w, conv, model)
	}
	defer func() { _ = resp.Body.Close() }()
	chatBody, usage, gatewayErr := assembleCommandChatCompletion(resp.Body, model, upstream.ToolNameRestore(resp.Request))
	if gatewayErr != "" {
		body := map[string]any{"error": map[string]any{"type": "commandcode_generate_error", "message": gatewayErr}}
		b, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(b)
		return store.Tokens{}
	}
	converted, tokens, ok := chatCompletionToResponses(chatBody, model)
	if !ok {
		copyInferenceHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(chatBody)
		return usage
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(converted)
	return tokens
}

// assembleCommandChatCompletion drains a gateway NDJSON stream and assembles
// a single chat.completions JSON body (plus parsed usage). A mid-stream
// gateway error yields gatewayErr (no body). Extracted from
// pipeCommandNonStreaming so responses-shaped callers can reuse it.
func assembleCommandChatCompletion(r io.Reader, model string, toolNames map[string]string) (chatBody []byte, tokens store.Tokens, gatewayErr string) {
	// Read the whole gateway stream, converting chunk-by-chunk.
	conv := &upstream.CommandStreamConverter{}
	conv.RestoreToolNames(toolNames)
	var content strings.Builder
	var reasoningContent strings.Builder
	var finishReason string
	var usage store.Tokens
	var toolCalls []map[string]any
	var errMsg string

	_, readErr := upstream.ScanLines(r, func(line string) bool {
		for _, ev := range conv.FeedLine(line) {
			if e, ok := ev["error"].(map[string]any); ok {
				errMsg = strAny(e["message"])
				return true // stop conversion on error
			}
			choices, _ := ev["choices"].([]any)
			if len(choices) == 0 {
				continue
			}
			c0, _ := choices[0].(map[string]any)
			delta, _ := c0["delta"].(map[string]any)
			if t, ok := delta["content"].(string); ok {
				content.WriteString(t)
			}
			// Keep thinking-mode reasoning in its own field so the
			// responses translation can round-trip it (folding it into
			// content breaks the next turn with "reasoning_content must
			// be passed back").
			if t, ok := delta["reasoning_content"].(string); ok {
				reasoningContent.WriteString(t)
			}
			if tcs, ok := delta["tool_calls"].([]any); ok {
				for _, tc := range tcs {
					tm, _ := tc.(map[string]any)
					args, _ := tm["function"].(map[string]any)
					toolCalls = append(toolCalls, map[string]any{
						"id":   strAny(tm["id"]),
						"type": "function",
						"function": map[string]any{
							"name":      strAny(args["name"]),
							"arguments": strAny(args["arguments"]),
						},
					})
				}
			}
			if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
				finishReason = fr
			}
			if u, ok := ev["usage"].(map[string]any); ok {
				usage = chatUsageToTokens(u)
			}
		}
		return false
	})
	// Any unconverted remainder is a finish chunk.
	for _, ev := range conv.Finish() {
		choices, _ := ev["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		c0, _ := choices[0].(map[string]any)
		if fr, ok := c0["finish_reason"].(string); ok && fr != "" {
			finishReason = fr
		}
		if u, ok := ev["usage"].(map[string]any); ok {
			usage = chatUsageToTokens(u)
		}
	}
	if errMsg == "" && readErr != nil {
		// The gateway stream broke before its finish event. Reporting it as a
		// clean stop would present a cut-off answer as complete.
		errMsg = "upstream stream read failed: " + readErr.Error()
	}
	if errMsg != "" {
		return nil, store.Tokens{}, errMsg
	}
	if finishReason == "" {
		finishReason = "stop"
	}
	message := map[string]any{"role": "assistant", "content": content.String()}
	if content.Len() == 0 && len(toolCalls) == 0 {
		message["content"] = nil
	}
	if reasoningContent.Len() > 0 {
		message["reasoning_content"] = reasoningContent.String()
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}
	body := map[string]any{
		"id":      "chatcmpl-commandcode",
		"object":  "chat.completion",
		"model":   model,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finishReason}},
	}
	if usage.Total > 0 || usage.Input > 0 || usage.Output > 0 {
		body["usage"] = map[string]any{
			"prompt_tokens":     usage.Input,
			"completion_tokens": usage.Output,
			"total_tokens":      usage.Total,
		}
		if usage.Cached > 0 {
			body["usage"].(map[string]any)["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.Cached}
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, store.Tokens{}, ""
	}
	return b, usage, ""
}

// commandToSSEReader adapts the gateway NDJSON stream into an io.Reader of
// OpenAI SSE frames (data: {...}\n\n ... data: [DONE]). It is an incremental
// pull-reader: each Read consumes only as many upstream bytes as needed to
// produce the next SSE frame, so the first token reaches the client before
// the upstream stream has finished (codex-router's readGenerateEvents
// behavior). A partial line at a chunk boundary is carried in the partial
// buffer across reads. When the upstream reports EOF the remaining buffer is
// drained, the converter is finished and the stream terminates with
// data: [DONE].
type commandToSSEReader struct {
	src io.Reader
	// partial holds bytes that do not yet form a complete NDJSON line.
	partial []byte
	conv    *upstream.CommandStreamConverter
	// frames is the queue of pre-rendered SSE frames pending delivery.
	frames []string
	// scanFrom is the offset into partial already known to hold no newline.
	scanFrom int
	// errMsg is a mid-stream gateway error (emitted as an error frame before
	// the stream ends, codex-router relay.mjs:138-151).
	errMsg string
	// errorFrameQueued reports whether the error frame came from a gateway
	// error line (as opposed to being synthesized at EOF in drain).
	errorFrameQueued bool
	// contentSeen is true once any converted chunk carried content,
	// reasoning, or a tool call — the stream produced a real completion
	// (the empty-completion guard synthesizes an error frame when a 200
	// stream finishes with none).
	contentSeen bool
	// done is set once upstream EOF has been seen and the terminal frames
	// have been queued; finished marks that Read returned io.EOF.
	done     bool
	finished bool
}

func (r *commandToSSEReader) Read(p []byte) (int, error) {
	if r.conv == nil {
		r.conv = &upstream.CommandStreamConverter{}
	}
	if len(r.frames) > 0 {
		return r.frameNext(p)
	}
	if r.finished {
		return 0, io.EOF
	}
	for {
		if r.done {
			r.finished = true
			if len(r.frames) == 0 {
				return 0, io.EOF
			}
			return r.frameNext(p)
		}
		// Pull the next upstream chunk (4KB) — blocking read.
		chunk := make([]byte, 4096)
		n, err := r.src.Read(chunk)
		if n > 0 {
			r.ingest(chunk[:n])
		}
		if r.errMsg != "" {
			// A gateway error line or an oversized line ended the stream: stop
			// reading upstream so nothing that follows can be converted.
			r.drain()
			continue
		}
		if err == io.EOF {
			r.drain()
			continue // loop back: pending now has the terminal frames
		}
		if err != nil {
			// Upstream transport error mid-stream: surface an error frame,
			// then terminate cleanly (codex-router relay.mjs:138-151).
			if r.errMsg == "" {
				r.errMsg = err.Error()
			}
			r.drain()
			continue
		}
		if len(r.frames) > 0 {
			return r.frameNext(p)
		}
	}
}

// ingest feeds one upstream chunk into the partial-line buffer and the
// converter, queueing any produced frames.
func (r *commandToSSEReader) ingest(chunk []byte) {
	if r.errMsg != "" {
		return
	}
	r.partial = append(r.partial, chunk...)
	for {
		// scanFrom skips bytes already known to hold no newline, so a long
		// line is scanned once rather than once per 4KB chunk.
		idx := bytes.IndexByte(r.partial[r.scanFrom:], '\n')
		if idx < 0 {
			r.scanFrom = len(r.partial)
			break
		}
		end := r.scanFrom + idx
		line := strings.TrimSpace(string(r.partial[:end]))
		r.partial = r.partial[end+1:]
		r.scanFrom = 0
		if line == "" {
			continue
		}
		for _, ev := range r.conv.FeedLine(line) {
			r.queue(ev)
		}
		if r.errMsg != "" {
			// A gateway error line was seen: stop consuming further lines.
			r.partial = nil
			return
		}
	}
	if len(r.partial) > upstream.MaxStreamLine {
		// One line without a newline past the cap: a broken or hostile
		// upstream. Fail the stream rather than buffer without bound.
		r.errMsg = upstream.ErrLineTooLong.Error()
		r.partial = nil
	}
}

// drain handles upstream EOF: convert any trailing partial line, finish the
// converter (terminal chunk + usage) and append data: [DONE].
func (r *commandToSSEReader) drain() {
	if r.done {
		return
	}
	r.done = true
	if len(r.partial) > 0 {
		line := strings.TrimSpace(string(r.partial))
		r.partial = nil
		if line != "" {
			for _, ev := range r.conv.FeedLine(line) {
				r.queue(ev)
			}
		}
	}
	if r.errMsg == "" && !r.contentSeen {
		// Empty-completion guard: a 200 stream that produced no content would
		// otherwise surface as a confusing empty success (some gateways do
		// this). Synthesize an error frame instead (codex-router's
		// empty-completion-guard) so the client reports a clean failure.
		r.queue(map[string]any{
			"error": map[string]any{"type": "api_error", "message": "upstream returned an empty completion"},
		})
		return
	}
	if r.errMsg == "" {
		for _, ev := range r.conv.Finish() {
			r.queue(ev)
		}
		r.frames = append(r.frames, "data: [DONE]\n\n")
		return
	}
	if !r.errorFrameQueued {
		// Mid-stream gateway error: emit an error frame instead of the
		// normal finish chunk + [DONE]. The AI SDK surfaces error.message to
		// the caller. (When the gateway error line itself already queued an
		// error chunk, that one is delivered and nothing more is appended.)
		r.queue(map[string]any{
			"error": map[string]any{"type": "api_error", "message": r.errMsg},
		})
	}
}

// queue appends a converted chunk as a pending SSE frame, tracking a
// mid-stream gateway error so the stream can terminate with an error frame.
func (r *commandToSSEReader) queue(ev map[string]any) {
	if e, ok := ev["error"].(map[string]any); ok {
		if r.errMsg == "" {
			r.errMsg = strAny(e["message"])
		}
		r.errorFrameQueued = true
	} else if !r.contentSeen {
		r.contentSeen = frameHasContent(ev)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	r.frames = append(r.frames, "data: "+string(b)+"\n\n")
}

// frameHasContent reports whether a converted chunk carries any content,
// reasoning text, or tool calls (the empty-completion guard's signal that the
// stream produced a real completion).
func frameHasContent(ev map[string]any) bool {
	choices, _ := ev["choices"].([]any)
	for _, c := range choices {
		c0, _ := c.(map[string]any)
		delta, _ := c0["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if s, _ := delta["content"].(string); s != "" {
			return true
		}
		if s, _ := delta["reasoning_content"].(string); s != "" {
			return true
		}
		if tcs, ok := delta["tool_calls"].([]any); ok && len(tcs) > 0 {
			return true
		}
	}
	return false
}

// frameNext copies the next pending frame into p, splitting delivery when the
// frame is larger than p.
func (r *commandToSSEReader) frameNext(p []byte) (int, error) {
	frame := r.frames[0]
	if len(frame) <= len(p) {
		r.frames = r.frames[1:]
		return copy(p, frame), nil
	}
	// Frame larger than p: deliver a prefix, keep the rest queued.
	n := copy(p, frame)
	r.frames[0] = frame[n:]
	return n, nil
}

// commandCodeBackend is the Command Code GOAT gateway.
type commandCodeBackend struct{}

func (commandCodeBackend) Kind() config.ProviderKind { return config.ProviderCommandCode }

func (commandCodeBackend) Prefix() string { return "commandcode/" }

func (commandCodeBackend) Classify(resp *http.Response, errBody []byte) *upstream.Error {
	return upstream.ParseCommandError(resp, errBody)
}

func (commandCodeBackend) PlanGate(uerr *upstream.Error) planGate {
	if upstream.IsPlanGatedError(uerr) {
		return gateCommandEntitlement
	}
	return gateNone
}

func (commandCodeBackend) Repair([]byte, []byte) ([]byte, string, bool) { return nil, "", false }

func (commandCodeBackend) Normalize(_ string, body []byte) ([]byte, string) { return body, "" }

// WireBody: the gateway maps bare ids to its own slugs (mapModelToCommandSlug),
// so the id is sent as the client wrote it.
func (commandCodeBackend) WireBody(body []byte) []byte { return body }

func (commandCodeBackend) StyleFor(_ string, style upstream.AuthStyle) upstream.AuthStyle {
	return style
}

// Accepts: the gateway converter speaks OpenAI chat only, so an Anthropic
// /v1/messages request goes to it only when the client pinned Command Code.
func (commandCodeBackend) Accepts(path string, pinned bool) bool {
	return path != "/v1/messages" || pinned
}

func (commandCodeBackend) GatewayReply() bool { return true }

func (commandCodeBackend) NewRequest(s *Server, ctx context.Context, acct *accounts.Account, body []byte, path, method string, style upstream.AuthStyle) (*http.Request, error) {
	if s.opts.Command == nil {
		return nil, fmt.Errorf("commandcode provider not configured")
	}
	// A responses-protocol model (gpt-5.6-luna, grok-4.5, muse …) can be
	// routed to a Command Code account. The gateway envelope speaks the
	// chat message list only, so translate per account; the NDJSON reply
	// is converted back to responses in forwardWithRetryMethod.
	ccInput, err := translateCCResponsesBody(path, body)
	if err != nil {
		return nil, err
	}
	// Map a bare opencode model id ("deepseek-v4-flash") to the Command
	// Code gateway slug ("deepseek/deepseek-v4-flash") so the gateway
	// recognizes the model. Models already scoped to commandcode keep
	// their slug.
	ccBody, err := mapModelToCommandSlug(s.opts.Command, ccInput)
	if err != nil {
		return nil, err
	}
	return s.opts.Command.NewGenerateRequest(ctx, ccBody, acct.Key)
}
