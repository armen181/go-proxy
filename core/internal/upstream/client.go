// Package upstream implements the client for the OpenCode Go Zen API
// (https://opencode.ai/zen/go): the public model catalog, per-key usage, and
// the three inference endpoints (OpenAI Responses, OpenAI Chat Completions,
// Anthropic Messages) with the correct authentication style for each.
//
// The inference path is intentionally low-level: it returns the raw
// *http.Response so the proxy can stream bodies through unchanged and decide
// retries based on the structured error type.
package upstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/quota"
)

// DefaultBaseURL is the OpenCode Go Zen API base.
const DefaultBaseURL = "https://opencode.ai/zen/go"

// AuthStyle selects how an account key is presented to the upstream API.
type AuthStyle string

const (
	// AuthBearer uses `Authorization: Bearer <key>` (Responses, Chat,
	// models, usage).
	AuthBearer AuthStyle = "bearer"
	// AuthXAPIKey uses `x-api-key: <key>` + `anthropic-version` (Messages).
	AuthXAPIKey AuthStyle = "x-api-key"
)

// Model is one entry of the OpenAI-style model catalog.
type Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created,omitempty"`
	OwnedBy string `json:"owned_by,omitempty"`
	// Vision is true when the model accepts image input. Parsed from
	// /v1/models when present (the upstream may expose inputModalities or a
	// dedicated vision flag); the docs/catalog path does not populate it.
	Vision bool `json:"vision,omitempty"`
}

// UnmarshalJSON supports multiple upstream shapes for the vision flag:
// - {"vision": true}
// - {"input_modalities": ["text","image"]} / {"inputModalities": [...]}
// - {"modalities": ["image"]} as a fallback.
// When none are present Vision stays false; the caller (admin
// providerVisionModels) applies a per-provider fallback list.
func (m *Model) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID               string   `json:"id"`
		Object           string   `json:"object"`
		Created          int64    `json:"created"`
		OwnedBy          string   `json:"owned_by"`
		VisionRaw        *bool    `json:"vision"`
		InputModalities  []string `json:"input_modalities"`
		InputModalities2 []string `json:"inputModalities"`
		Modalities       []string `json:"modalities"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.ID = raw.ID
	m.Object = raw.Object
	m.Created = raw.Created
	m.OwnedBy = raw.OwnedBy
	if raw.VisionRaw != nil {
		m.Vision = *raw.VisionRaw
	}
	if m.Vision {
		return nil
	}
	for _, v := range append(append(raw.InputModalities, raw.InputModalities2...), raw.Modalities...) {
		if strings.EqualFold(v, "image") || strings.EqualFold(v, "vision") {
			m.Vision = true
			break
		}
	}
	return nil
}

// modelsCacheTTL is how long the public catalog is cached (Section 5.1: 24h).
const modelsCacheTTL = 24 * time.Hour

// Client talks to one Zen base URL.
type Client struct {
	baseURL   string
	transport *http.Transport
	http      *http.Client
	modelsMu  sync.RWMutex
	models    []Model
	modelsAt  time.Time
}

// Transport returns the underlying http.Transport (for VPN per-provider cloning).
func (c *Client) Transport() *http.Transport { return c.transport }

// SetDial swaps the transport's DialContext in-place and closes idle conns so
// the next dial uses the new per-provider VPN (or direct when fn is nil).
func (c *Client) SetDial(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	if c.transport != nil {
		c.transport.DialContext = fn
	}
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// New builds a client with default settings: TLS, no overall request timeout
// (streaming), and a 120s response-header timeout.
func New(baseURL string) *Client {
	return NewWithDialContext(baseURL, nil)
}

// NewWithDialContext builds a client whose transport dials via dialFn when
// non-nil (used for per-provider NetNS VPN — host network untouched).
func NewWithDialContext(baseURL string, dialFn func(ctx context.Context, network, addr string) (net.Conn, error)) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 120 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if dialFn != nil {
		tr.DialContext = dialFn
	}
	return &Client{
		baseURL:   baseURL,
		transport: tr,
		http: &http.Client{
			Transport: tr,
		},
	}
}

// NewWithClient builds a client with a custom *http.Client (used by tests).
func NewWithClient(baseURL string, hc *http.Client) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	var tr *http.Transport
	if ht, ok := hc.Transport.(*http.Transport); ok {
		tr = ht
	}
	return &Client{baseURL: baseURL, transport: tr, http: hc}
}

// BaseURL returns the configured base URL.
func (c *Client) BaseURL() string { return c.baseURL }

// Models returns the cached model catalog, refreshing it from the public
// endpoint when the cache is older than 24h (or on demand via ModelsForce).
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	c.modelsMu.RLock()
	cached, fresh := c.models, time.Since(c.modelsAt) < modelsCacheTTL && c.modelsAt.After(time.Time{})
	c.modelsMu.RUnlock()
	if fresh {
		return cached, nil
	}
	return c.ModelsForce(ctx)
}

// ModelsForce fetches the catalog unconditionally and replaces the cache.
func (c *Client) ModelsForce(ctx context.Context) ([]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, &Error{StatusCode: resp.StatusCode, Type: "HTTPError", Message: string(body)}
	}
	var list struct {
		Data []Model `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode models: %w", err)
	}
	c.modelsMu.Lock()
	c.models = list.Data
	c.modelsAt = time.Now()
	c.modelsMu.Unlock()
	return list.Data, nil
}

// AuthHeaders returns the header set for the given auth style. It is used by
// both the proxy (inference forwarding) and tests.
func AuthHeaders(key string, style AuthStyle) map[string]string {
	h := map[string]string{}
	switch style {
	case AuthXAPIKey:
		h["x-api-key"] = key
		h["anthropic-version"] = "2023-06-01"
	default:
		h["Authorization"] = "Bearer " + key
	}
	return h
}

// Usage fetches the quota windows for a key (GET /v1/usage). The OpenCode
// response carries percent/resetsAt but not the dollar allowance; the
// documented caps (§2.2: $12 rolling / $30 weekly / $60 monthly) are filled in
// as display-only allowances.
func (c *Client) Usage(ctx context.Context, key string) (quota.Usage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/usage", nil)
	if err != nil {
		return quota.Usage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return quota.Usage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return quota.Usage{}, ParseError(resp, body)
	}
	var payload struct {
		Usage quota.Usage `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return quota.Usage{}, fmt.Errorf("decode usage: %w", err)
	}
	u := payload.Usage
	if u.Rolling.Allowance == 0 {
		u.Rolling.Allowance = 12
	}
	if u.Weekly.Allowance == 0 {
		u.Weekly.Allowance = 30
	}
	if u.Monthly.Allowance == 0 {
		u.Monthly.Allowance = 60
	}
	return u, nil
}

// NewInferenceRequest builds an outbound request for the given path (e.g.
// "/v1/chat/completions") using method and body. The account key is applied
// with the auth style. The request context has no timeout — callers decide
// when to cancel (streaming).
func (c *Client) NewInferenceRequest(ctx context.Context, method, path string, body io.Reader, key string, style AuthStyle) (*http.Request, error) {
	u := c.baseURL + path
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, v := range AuthHeaders(key, style) {
		req.Header.Set(k, v)
	}
	return req, nil
}

// Do executes a prepared request (used by the proxy's inference path).
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	return c.http.Do(req)
}

// URL joins a path onto the base URL (for pass-through routing).
func (c *Client) URL(path string) (*url.URL, error) {
	return url.Parse(c.baseURL + path)
}
