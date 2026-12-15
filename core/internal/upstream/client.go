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
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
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
	// ContextLength and MaxOutput come from limit.context/limit.output
	// (OpenCode) or the flat context_length/max_output_tokens (Open-Design).
	ContextLength int `json:"context_length,omitempty"`
	MaxOutput     int `json:"max_output_tokens,omitempty"`
}

// UnmarshalJSON supports the upstream shapes for the vision flag:
//   - {"vision": true}
//   - {"input_modalities": ["text","image"]} / {"inputModalities": [...]}
//   - {"modalities": ["image"]} (legacy list form)
//   - {"modalities": {"input": ["text","image/png"]}} (current OpenCode form)
//
// A modalities value in any other shape yields Vision=false and no error, so
// one odd entry cannot fail the whole catalog. When none are present Vision
// stays false; the caller (admin providerVisionModels) applies a per-provider
// fallback list.
func (m *Model) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID               string          `json:"id"`
		Object           string          `json:"object"`
		Created          int64           `json:"created"`
		OwnedBy          string          `json:"owned_by"`
		VisionRaw        *bool           `json:"vision"`
		InputModalities  []string        `json:"input_modalities"`
		InputModalities2 []string        `json:"inputModalities"`
		Modalities       json.RawMessage `json:"modalities"`
		ContextFlat      int             `json:"context_length"`
		MaxOutputFlat    int             `json:"max_output_tokens"`
		Limit            *struct {
			Context int `json:"context"`
			Output  int `json:"output"`
		} `json:"limit"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.ID = raw.ID
	m.Object = raw.Object
	m.Created = raw.Created
	m.OwnedBy = raw.OwnedBy
	m.ContextLength = raw.ContextFlat
	m.MaxOutput = raw.MaxOutputFlat
	if raw.Limit != nil {
		if raw.Limit.Context > 0 {
			m.ContextLength = raw.Limit.Context
		}
		if raw.Limit.Output > 0 {
			m.MaxOutput = raw.Limit.Output
		}
	}
	if raw.VisionRaw != nil {
		m.Vision = *raw.VisionRaw
	}
	if m.Vision {
		return nil
	}
	inputs := append(append([]string{}, raw.InputModalities...), raw.InputModalities2...)
	inputs = append(inputs, modalityList(raw.Modalities)...)
	for _, v := range inputs {
		if isImageModality(v) {
			m.Vision = true
			break
		}
	}
	return nil
}

// modalityList extracts input modalities from either the object form
// {"input": [...]} or the legacy list form [...]. Any other shape yields nil.
func modalityList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var obj struct {
		Input []string `json:"input"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.Input
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	return nil
}

// isImageModality reports whether a modality name denotes image input.
func isImageModality(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "image" || v == "vision" || strings.HasPrefix(v, "image/")
}

// decodeModelList decodes an OpenAI-style {"data": [...]} envelope one entry
// at a time. Entries that are not objects, have no id, or repeat an id are
// skipped and counted; only a missing data array is an error. It logs one
// summary line with the decoded and skipped counts (never bodies).
func decodeModelList(r io.Reader, logf func(string, ...any)) ([]Model, int, error) {
	var env struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(r).Decode(&env); err != nil {
		return nil, 0, fmt.Errorf("decode models: %w", err)
	}
	if env.Data == nil {
		return nil, 0, errors.New("decode models: no data array")
	}
	seen := make(map[string]bool, len(env.Data))
	models := make([]Model, 0, len(env.Data))
	skipped := 0
	for _, item := range env.Data {
		var m Model
		if err := json.Unmarshal(item, &m); err != nil || m.ID == "" || seen[m.ID] {
			skipped++
			continue
		}
		seen[m.ID] = true
		models = append(models, m)
	}
	if logf != nil {
		logf("upstream: models decoded=%d skipped=%d", len(models), skipped)
	}
	return models, skipped, nil
}

// modelsCacheTTL is how long the public OpenCode catalog is cached (6h).
const modelsCacheTTL = 6 * time.Hour

// Client talks to one Zen base URL.
type Client struct {
	baseURL   string
	transport *http.Transport
	http      *http.Client
	catalog   *CatalogStore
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
	tr := NewTransport()
	if dialFn != nil {
		tr.DialContext = dialFn
	}
	return &Client{
		baseURL:   baseURL,
		transport: tr,
		http: &http.Client{
			Transport: tr,
		},
		catalog: NewCatalogStore(config.ProviderOpenCode, modelsCacheTTL, "", nil),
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
	return &Client{
		baseURL:   baseURL,
		transport: tr,
		http:      hc,
		catalog:   NewCatalogStore(config.ProviderOpenCode, modelsCacheTTL, "", nil),
	}
}

// BaseURL returns the configured base URL.
func (c *Client) BaseURL() string { return c.baseURL }

// SetCatalogDir persists the catalog under dir/catalog/opencode.json and loads
// the boot copy from there. Call once at startup, before first use.
func (c *Client) SetCatalogDir(dir string) {
	c.catalog = NewCatalogStore(config.ProviderOpenCode, modelsCacheTTL, filepath.Join(dir, "catalog", string(config.ProviderOpenCode)+".json"), setLiveFactsSink(config.ProviderOpenCode))
}

// Models returns the model catalog (a projection of CatalogStore.Get), refreshing
// it from the public endpoint when it is expired or failed recently.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	cat, err := c.catalog.Get(ctx, c.fetchModels)
	if err != nil {
		return nil, err
	}
	return modelsFromCatalog(cat), nil
}

// ModelsForce fetches the catalog unconditionally. An empty upstream list
// never replaces a non-empty cache.
func (c *Client) ModelsForce(ctx context.Context) ([]Model, error) {
	cat, err := c.RefreshCatalog(ctx)
	if err != nil {
		return nil, err
	}
	return modelsFromCatalog(cat), nil
}

// RefreshCatalog re-fetches the catalog now and returns it. On a failed fetch
// it returns the previous catalog (Stale=true) when one exists, together with
// the error; with no previous catalog it returns a nil catalog.
func (c *Client) RefreshCatalog(ctx context.Context) (*Catalog, error) {
	cat, err := c.catalog.Refresh(ctx, c.fetchModels)
	if errors.Is(err, errEmptyCatalog) && cat != nil {
		return cat, nil
	}
	return cat, err
}

// fetchModels GETs the raw /v1/models body.
func (c *Client) fetchModels(ctx context.Context) ([]byte, error) {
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
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// modelsFromCatalog projects a catalog onto the wire Model shape used by
// /v1/models.
func modelsFromCatalog(cat *Catalog) []Model {
	out := make([]Model, 0, len(cat.Models))
	for _, m := range cat.Models {
		out = append(out, Model{
			ID:            m.ID,
			Object:        "model",
			Created:       m.Created,
			OwnedBy:       m.OwnedBy,
			Vision:        m.Vision,
			ContextLength: m.Limit.Context,
			MaxOutput:     m.Limit.Output,
		})
	}
	return out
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
