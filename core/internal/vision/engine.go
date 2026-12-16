package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Engine is one resolved vision engine: an account-backed model or a local
// Ollama/LM Studio endpoint. LocalBase set → local engine (no account).
type Engine struct {
	// AccountID is the configured account backing this engine ("" for local).
	AccountID string
	// Model is the model id / gateway slug to call (e.g. "gpt-5.6-luna").
	Model string
	// LocalBase is the local endpoint base URL ("" for account-backed).
	LocalBase string
	// Provider is the account's provider ("opencode" | "commandcode"), empty
	// for local engines.
	Provider string `json:"provider,omitempty"`
}

// Reader performs vision-engine calls: it builds a minimal chat.completions
// body carrying the prompt + one image_url part and returns the model's
// description text. Account-backed engines reuse the provider clients; local
// engines are a direct no-auth POST.
type Reader struct {
	Client   *upstream.Client        // OpenCode client (may be nil)
	Command  *upstream.CommandClient // Command Code client (may be nil)
	Accounts *accounts.Registry
	Timeout  time.Duration // per-read timeout (default 120s)
	MaxRetry int           // transient retries (default 2)
	HTTP     *http.Client  // local-engine client
	// RetryBackoff is the pause before each transient retry (nil: the
	// retryDelay ladder). Tests shorten it instead of sleeping for real.
	RetryBackoff []time.Duration
	maxBytes     int64 // response cap (default 8 MB)
}

// Defaults for the vision reader (VISION_BRIDGE_REQUIREMENTS.md §4.5).
const (
	DefaultVisionTimeout     = 120 * time.Second
	DefaultVisionMaxRetries  = 2
	DefaultVisionMaxResponse = 8 << 20 // 8 MB
)

// retryDelay is the backoff ladder between transient retries.
var retryDelay = []time.Duration{250 * time.Millisecond, 1 * time.Second}

// NewReader returns a Reader with defaults applied (zero fields get the
// documented defaults so callers can pass a partial value).
func NewReader(client *upstream.Client, command *upstream.CommandClient, accts *accounts.Registry) *Reader {
	return &Reader{
		Client:   client,
		Command:  command,
		Accounts: accts,
		Timeout:  DefaultVisionTimeout,
		MaxRetry: DefaultVisionMaxRetries,
		HTTP:     &http.Client{Timeout: DefaultVisionTimeout},
		maxBytes: DefaultVisionMaxResponse,
	}
}

// readResult is one attempt's outcome.
type readResult struct {
	text   string
	tokens store.Tokens
}

// ReadUsage is one vision-engine read's usage outcome (R6.3 / §4.8): model,
// account, status, latency, tokens and the engine that served it. The proxy
// uses it to append a synthetic request record so bridged reads appear in the
// request log + dashboard like any other account usage.
type ReadUsage struct {
	// Model is the engine's model id.
	Model string
	// AccountID is the engine's account id ("" for local engines).
	AccountID string
	// Status is the HTTP-ish outcome (200 on success, 502 on error).
	Status int
	// LatencyMS is the read duration.
	LatencyMS int64
	// Tokens is the parsed usage tokens (estimator data).
	Tokens store.Tokens
	// Error is the read error message ("" on success).
	Error string
	// Engine is the provider kind of the engine account ("opencode" |
	// "commandcode"; "" for local).
	Engine string
}

// readerCtxKey carries the per-read usage recorder through the context.
type readerCtxKey struct{}

// WithReadRecorder attaches a per-turn usage callback to the context. The
// bridge sets it before reading so each engine call reports its outcome for
// the request log (R6.3).
func WithReadRecorder(ctx context.Context, fn func(ReadUsage)) context.Context {
	return context.WithValue(ctx, readerCtxKey{}, fn)
}

// readRecorder returns the per-turn usage callback attached to ctx (nil when
// the caller never wired one).
func readRecorder(ctx context.Context) func(ReadUsage) {
	if fn, ok := ctx.Value(readerCtxKey{}).(func(ReadUsage)); ok {
		return fn
	}
	return nil
}

// Read sends one vision-engine call for a single image and returns the
// description text. Retries are transient-only (408/425/429/5xx/transport),
// never on 401/403/404 and never on timeout — the per-read budget is the
// budget. The response is capped at 8 MB. The optional onRead callback fires
// once with the outcome (success or failure) so bridged reads can be recorded
// as their own request records (R6.3).
func (r *Reader) Read(ctx context.Context, e Engine, prompt, imageURL string, onRead func(ReadUsage)) (string, error) {
	if r == nil {
		return "", fmt.Errorf("vision reader is nil")
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultVisionTimeout
	}
	attempts := r.MaxRetry + 1
	if attempts < 1 {
		attempts = 1
	}
	start := time.Now()
	var lastErr error
	for i := 0; i < attempts; i++ {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		res, err := r.readOnce(attemptCtx, e, prompt, imageURL)
		cancel()
		if err == nil {
			if onRead != nil {
				onRead(r.usageFor(e, start, http.StatusOK, res.tokens, ""))
			}
			return res.text, nil
		}
		lastErr = err
		// A nonRetryableErr (401/403/404, parse failure) or a timeout is
		// never retried — the per-read budget is the budget.
		var nre *nonRetryableErr
		if errors.As(err, &nre) || errors.Is(err, context.DeadlineExceeded) {
			if onRead != nil {
				onRead(r.usageFor(e, start, http.StatusBadGateway, store.Tokens{}, err.Error()))
			}
			return "", lastErr
		}
		ladder := r.RetryBackoff
		if ladder == nil {
			ladder = retryDelay
		}
		if i < attempts-1 && i < len(ladder) {
			select {
			case <-ctx.Done():
				if onRead != nil {
					onRead(r.usageFor(e, start, http.StatusBadGateway, store.Tokens{}, ctx.Err().Error()))
				}
				return "", ctx.Err()
			case <-time.After(ladder[i]):
			}
		}
	}
	if onRead != nil {
		onRead(r.usageFor(e, start, http.StatusBadGateway, store.Tokens{}, lastErr.Error()))
	}
	return "", lastErr
}

// usageFor renders the ReadUsage outcome for one read.
func (r *Reader) usageFor(e Engine, start time.Time, status int, tokens store.Tokens, errMsg string) ReadUsage {
	u := ReadUsage{
		Model:     e.Model,
		AccountID: e.AccountID,
		Status:    status,
		LatencyMS: time.Since(start).Milliseconds(),
		Tokens:    tokens,
		Error:     errMsg,
	}
	if e.LocalBase == "" && e.AccountID != "" && r.Accounts != nil {
		if a, ok := r.Accounts.Get(e.AccountID); ok {
			u.Engine = string(a.Provider)
		}
	}
	return u
}

// readOnce performs a single attempt. It returns (result, nil) on success,
// (result, err) on retryable failure, and (result, nonRetryable) for
// 401/403/404/timeout where res.err is set.
func (r *Reader) readOnce(ctx context.Context, e Engine, prompt, imageURL string) (readResult, error) {
	body := buildReadBody(e.Model, prompt, imageURL)
	if e.LocalBase != "" {
		return r.readLocal(ctx, e, body)
	}
	if e.AccountID == "" {
		return readResult{}, fmt.Errorf("vision engine has no account and no local endpoint")
	}
	if r.Accounts == nil {
		return readResult{}, fmt.Errorf("accounts registry is nil")
	}
	acct, ok := r.Accounts.Get(e.AccountID)
	if !ok {
		return readResult{}, fmt.Errorf("vision engine account %q not found", e.AccountID)
	}
	switch acct.Provider {
	case "commandcode":
		return r.readCommand(ctx, e, body, acct.Key)
	default:
		return r.readOpenCode(ctx, e, body, acct.Key)
	}
}

// buildReadBody renders the chat.completions body for one image read.
func buildReadBody(model, prompt, imageURL string) []byte {
	msg := map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": prompt},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": imageURL}},
		},
	}
	b, _ := json.Marshal(map[string]any{
		"model":    model,
		"messages": []any{msg},
		"stream":   false,
	})
	return b
}

// readOpenCode calls the OpenCode client (stream:false) and extracts
// choices[0].message.content.
func (r *Reader) readOpenCode(ctx context.Context, e Engine, body []byte, key string) (readResult, error) {
	if r.Client == nil {
		return readResult{}, fmt.Errorf("opencode client is nil")
	}
	req, err := r.Client.NewInferenceRequest(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body), key, upstream.AuthBearer)
	if err != nil {
		return readResult{}, err
	}
	resp, err := r.Client.Do(req)
	if err != nil {
		return readResult{}, err // transport → retryable
	}
	defer func() { _ = resp.Body.Close() }()
	return r.extractOpenAIBody(resp)
}

// readLocal POSTs to the local endpoint (no auth) and extracts the same shape.
func (r *Reader) readLocal(ctx context.Context, e Engine, body []byte) (readResult, error) {
	if r.HTTP == nil {
		return readResult{}, fmt.Errorf("local http client is nil")
	}
	url := strings.TrimRight(e.LocalBase, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return readResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return readResult{}, err // transport → retryable
	}
	defer func() { _ = resp.Body.Close() }()
	return r.extractOpenAIBody(resp)
}

// extractOpenAIBody reads the (capped) JSON response and pulls the assistant
// text. Retryable vs non-retryable status mapping per §4.5.
func (r *Reader) extractOpenAIBody(resp *http.Response) (readResult, error) {
	cap := r.maxBytes
	if cap <= 0 {
		cap = DefaultVisionMaxResponse
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, cap+1))
	if err != nil {
		return readResult{}, err
	}
	if int64(len(data)) > cap {
		return readResult{}, fmt.Errorf("vision response exceeds %d bytes", cap)
	}
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			// Identical refusal — never retry.
			return readResult{}, nonRetryable(fmt.Errorf("vision engine returned %d", resp.StatusCode))
		case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
			// Transient — retryable.
			return readResult{}, fmt.Errorf("vision engine returned %d", resp.StatusCode)
		default:
			if resp.StatusCode >= 500 {
				return readResult{}, fmt.Errorf("vision engine returned %d", resp.StatusCode)
			}
			return readResult{}, nonRetryable(fmt.Errorf("vision engine returned %d", resp.StatusCode))
		}
	}
	var doc struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return readResult{}, nonRetryable(fmt.Errorf("vision response parse: %w", err))
	}
	if len(doc.Choices) == 0 {
		return readResult{}, nonRetryable(fmt.Errorf("vision response has no choices"))
	}
	text := contentString(doc.Choices[0].Message.Content)
	if text == "" {
		return readResult{}, fmt.Errorf("vision response has empty content")
	}
	var toks store.Tokens
	if doc.Usage != nil {
		toks = store.Tokens{
			Input:  doc.Usage.PromptTokens,
			Output: doc.Usage.CompletionTokens,
			Total:  doc.Usage.TotalTokens,
		}
	}
	return readResult{text: text, tokens: toks}, nil
}

// readCommand calls the Command Code gateway (/alpha/generate is stream-only)
// and drains the NDJSON, concatenating text-delta payloads.
func (r *Reader) readCommand(ctx context.Context, e Engine, body []byte, key string) (readResult, error) {
	if r.Command == nil {
		return readResult{}, fmt.Errorf("command client is nil")
	}
	req, err := r.Command.NewGenerateRequest(ctx, body, key)
	if err != nil {
		return readResult{}, err
	}
	resp, err := r.Command.Do(req)
	if err != nil {
		return readResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if retryableStatus(resp.StatusCode) {
			return readResult{}, fmt.Errorf("vision engine returned %d", resp.StatusCode)
		}
		return readResult{}, nonRetryable(fmt.Errorf("vision engine returned %d", resp.StatusCode))
	}
	cap := r.maxBytes
	if cap <= 0 {
		cap = DefaultVisionMaxResponse
	}
	var sb strings.Builder
	var toks store.Tokens
	sc := newLineReader(resp.Body)
	for {
		line, err := sc.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return readResult{}, err // transport → retryable
		}
		line = strings.TrimSpace(line)
		if line == "" || line == "[DONE]" {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimSpace(line[len("data:"):])
		}
		var ev map[string]any
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev["type"] {
		case "text-delta":
			sb.WriteString(strAny(ev["text"]))
			if int64(sb.Len()) > cap {
				return readResult{}, fmt.Errorf("vision response exceeds %d bytes", cap)
			}
		case "error":
			return readResult{}, nonRetryable(fmt.Errorf("vision engine: %s", strAny(ev["message"])))
		case "finish":
			// end of the description stream; totalUsage carries the tokens.
			if tu, ok := ev["totalUsage"].(map[string]any); ok {
				toks = store.Tokens{
					Input:  intAny(tu["inputTokens"]),
					Output: intAny(tu["outputTokens"]),
					Total:  intAny(tu["totalTokens"]),
				}
				if det, ok := tu["inputTokenDetails"].(map[string]any); ok {
					toks.Cached = intAny(det["cacheReadTokens"])
				}
			}
		}
	}
	if sb.Len() == 0 {
		return readResult{}, fmt.Errorf("vision engine returned empty description")
	}
	return readResult{text: sb.String(), tokens: toks}, nil
}

// nonRetryable wraps an error so Read knows not to retry.
type nonRetryableErr struct{ err error }

func (e *nonRetryableErr) Error() string { return e.err.Error() }
func (e *nonRetryableErr) Unwrap() error { return e.err }

func nonRetryable(err error) error { return &nonRetryableErr{err: err} }

// retryableStatus reports whether an engine HTTP status is transient: request
// timeout, too early, rate limit, or any 5xx. Every other 4xx (including 400
// for a malformed request, which repeats identically) is not retried.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return code >= 500
}

// contentString flattens an OpenAI content value (string or part list).
func contentString(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		var b strings.Builder
		for _, p := range v {
			if m, ok := p.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "text" {
					if s, _ := m["text"].(string); s != "" {
						b.WriteString(s)
					}
				}
			}
		}
		return b.String()
	default:
		return ""
	}
}

// strAny coerces an any to string (mirrors upstream.strAny).
func strAny(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// intAny coerces an any to int (0 for non-numeric).
func intAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return int(n)
		}
	default:
		return 0
	}
	return 0
}

// lineReader splits an io.Reader into lines, carrying partial lines across
// reads (incremental — never assumes whole lines per chunk). A single line is
// bounded by maxLineBytes so a hostile/buggy engine stream (one huge line, or
// no newlines) cannot grow memory without limit.
type lineReader struct {
	r    io.Reader
	buf  []byte
	done bool
}

const maxLineBytes = 8 << 20 // matches the vision response cap

func newLineReader(r io.Reader) *lineReader { return &lineReader{r: r} }

// Next returns the next line (without the trailing \n) or io.EOF.
func (s *lineReader) Next() (string, error) {
	chunk := make([]byte, 4096)
	for {
		if i := bytes.IndexByte(s.buf, '\n'); i >= 0 {
			line := string(s.buf[:i])
			s.buf = s.buf[i+1:]
			return line, nil
		}
		if s.done {
			if len(s.buf) == 0 {
				return "", io.EOF
			}
			line := string(s.buf)
			s.buf = nil
			return line, nil
		}
		if len(s.buf) > maxLineBytes {
			return "", errors.New("vision: engine stream line exceeds limit")
		}
		n, err := s.r.Read(chunk)
		s.buf = append(s.buf, chunk[:n]...)
		if err == io.EOF {
			s.done = true
		} else if err != nil {
			return "", err
		}
	}
}
