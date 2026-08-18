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
	maxBytes int64         // response cap (default 8 MB)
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
	text string
}

// Read sends one vision-engine call for a single image and returns the
// description text. Retries are transient-only (408/425/429/5xx/transport),
// never on 401/403/404 and never on timeout — the per-read budget is the
// budget. The response is capped at 8 MB.
func (r *Reader) Read(ctx context.Context, e Engine, prompt, imageURL string) (string, error) {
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
	var lastErr error
	for i := 0; i < attempts; i++ {
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		res, err := r.readOnce(attemptCtx, e, prompt, imageURL)
		cancel()
		if err == nil {
			return res.text, nil
		}
		lastErr = err
		// A nonRetryableErr (401/403/404, parse failure) or a timeout is
		// never retried — the per-read budget is the budget.
		var nre *nonRetryableErr
		if errors.As(err, &nre) || errors.Is(err, context.DeadlineExceeded) {
			return "", lastErr
		}
		if i < attempts-1 && i < len(retryDelay) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(retryDelay[i]):
			}
		}
	}
	return "", lastErr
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
	defer resp.Body.Close()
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
	defer resp.Body.Close()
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
	return readResult{text: text}, nil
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
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return readResult{}, nonRetryable(fmt.Errorf("vision engine returned %d", resp.StatusCode))
		default:
			return readResult{}, fmt.Errorf("vision engine returned %d", resp.StatusCode) // retryable (429/5xx)
		}
	}
	cap := r.maxBytes
	if cap <= 0 {
		cap = DefaultVisionMaxResponse
	}
	var sb strings.Builder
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
			// end of the description stream
		}
	}
	if sb.Len() == 0 {
		return readResult{}, fmt.Errorf("vision engine returned empty description")
	}
	return readResult{text: sb.String()}, nil
}

// nonRetryable wraps an error so Read knows not to retry.
type nonRetryableErr struct{ err error }

func (e *nonRetryableErr) Error() string { return e.err.Error() }
func (e *nonRetryableErr) Unwrap() error { return e.err }

func nonRetryable(err error) error { return &nonRetryableErr{err: err} }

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

// lineReader splits an io.Reader into lines, carrying partial lines across
// reads (incremental — never assumes whole lines per chunk).
type lineReader struct {
	r    io.Reader
	buf  []byte
	done bool
}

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
		n, err := s.r.Read(chunk)
		s.buf = append(s.buf, chunk[:n]...)
		if err == io.EOF {
			s.done = true
		} else if err != nil {
			return "", err
		}
	}
}
