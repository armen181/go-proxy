package upstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// openDesignModelsCacheTTL is how long the Open-Design catalog is cached.
const openDesignModelsCacheTTL = 4 * time.Hour

// openDesignKeyValidTTL is how long a successful per-key validation is trusted
// before the account's own key is checked again.
const openDesignKeyValidTTL = 15 * time.Minute

// openDesignKeyFingerprint identifies a key in the validation cache without
// keeping the key itself: the first 8 bytes of its SHA-256, hex-encoded.
func openDesignKeyFingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// OpenDesignClient talks to the Open-Design AMR link API
// (https://amr-link.open-design.ai/v1), which is OpenAI-compatible:
// GET /v1/models and POST /v1/chat/completions with `Authorization: Bearer`.
// The base URL already carries the /v1 version segment, so API paths are
// appended after it (no duplicated /v1).
//
// The link API exposes no usage endpoint; the Coding Plan allowance is read
// from the separate control plane (amr-api.open-design.ai) with the account's
// control key by UsageFor. Without a control key the quota is reported
// unsupported (the dashboard shows the local tracked usage instead of a
// fabricated percent).
type OpenDesignClient struct {
	baseURL string
	// defaultKey is the operator-provided link token (--open-design-api-key /
	// OD_API_TOKEN) used when a request carries no per-account key.
	defaultKey string
	// control reads the Coding Plan allowance on the separate control plane.
	// Nil means open-design usage is reported unsupported (no request made).
	control   *OpenDesignControlClient
	transport *http.Transport
	http      *http.Client
	// infer sends inference requests, each on its own connection.
	infer   *http.Client
	catalog *CatalogStore
	prices  openDesignPriceStore
	// validMu guards valid: key fingerprint -> time the key last passed a
	// live check. Per key, so one account's catalog never vouches for another.
	validMu sync.Mutex
	valid   map[string]time.Time
}

// newOpenDesignCatalog builds the Open-Design model store (no persistence until
// SetCatalogDir).
func newOpenDesignCatalog() *CatalogStore {
	return NewCatalogStore(config.ProviderOpenDesign, openDesignModelsCacheTTL, "", nil)
}

// NewOpenDesignClient builds a client with default settings (TLS, no overall
// request timeout for streaming, 120s response-header timeout).
func NewOpenDesignClient(baseURL, defaultKey string) *OpenDesignClient {
	return NewOpenDesignClientWithDialContext(baseURL, defaultKey, nil)
}

// NewOpenDesignClientWithDialContext builds a client whose transport dials via
// dialFn when non-nil (per-provider NetNS VPN — host network untouched).
func NewOpenDesignClientWithDialContext(baseURL, defaultKey string, dialFn func(ctx context.Context, network, addr string) (net.Conn, error)) *OpenDesignClient {
	if baseURL == "" {
		baseURL = "https://amr-link.open-design.ai/v1"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	tr := NewTransport()
	if dialFn != nil {
		tr.DialContext = dialFn
	}
	hc := &http.Client{Transport: tr}
	return &OpenDesignClient{
		baseURL:    baseURL,
		defaultKey: strings.TrimSpace(defaultKey),
		transport:  tr,
		http:       hc,
		infer:      inferenceClient(hc, tr),
		catalog:    newOpenDesignCatalog(),
	}
}

// Transport returns the underlying http.Transport (for VPN per-provider cloning).
func (c *OpenDesignClient) Transport() *http.Transport { return c.transport }

// SetDial swaps the transport's DialContext in-place (see Client.SetDial).
func (c *OpenDesignClient) SetDial(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	if c.transport != nil {
		c.transport.DialContext = fn
	}
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// BaseURL returns the configured base URL.
func (c *OpenDesignClient) BaseURL() string { return c.baseURL }

// DefaultKey returns the operator-provided fallback token ("" when unset).
func (c *OpenDesignClient) DefaultKey() string { return c.defaultKey }

// apiURL joins an API path onto the base URL. When the base already ends in
// the /v1 version segment a leading /v1 in the path is not duplicated.
func (c *OpenDesignClient) apiURL(path string) string {
	p := path
	if strings.HasSuffix(c.baseURL, "/v1") && strings.HasPrefix(p, "/v1/") {
		p = strings.TrimPrefix(p, "/v1")
	}
	return c.baseURL + p
}

// keyFor resolves the bearer token for one request: the account key wins; the
// operator default applies when no key was supplied.
func (c *OpenDesignClient) keyFor(key string) string {
	if key != "" {
		return key
	}
	return c.defaultKey
}

// SetCatalogDir persists the catalog under dir/catalog/open-design.json and
// loads the boot copy from there, and the same for the public price list. Call
// once at startup, before first use.
func (c *OpenDesignClient) SetCatalogDir(dir string) {
	c.prices.load(openDesignPricesFile(dir))
	c.catalog = NewCatalogStore(config.ProviderOpenDesign, openDesignModelsCacheTTL, filepath.Join(dir, "catalog", string(config.ProviderOpenDesign)+".json"), setLiveFactsSink(config.ProviderOpenDesign))
}

// Catalog returns the list held now, or nil. It is shared: do not change it.
func (c *OpenDesignClient) Catalog() *Catalog {
	cat, _ := c.catalog.Peek()
	return cat
}

// Models returns the cached model catalog (a projection of CatalogStore.Get),
// refreshing it when expired. key may be empty — the client's default token is
// used then.
func (c *OpenDesignClient) Models(ctx context.Context, key string) ([]Model, error) {
	cat, err := c.catalog.Get(ctx, c.fetchModels(key))
	if err != nil {
		return nil, err
	}
	return modelsFromCatalog(cat), nil
}

// ModelsForce fetches the catalog unconditionally. An empty upstream list never
// replaces a non-empty cache.
func (c *OpenDesignClient) ModelsForce(ctx context.Context, key string) ([]Model, error) {
	cat, err := c.catalog.Refresh(ctx, c.fetchModels(key))
	if errors.Is(err, errEmptyCatalog) && cat != nil {
		return modelsFromCatalog(cat), nil
	}
	if err != nil {
		return nil, err
	}
	return modelsFromCatalog(cat), nil
}

// fetchModels returns the fetch function for the raw /v1/models body with the
// Bearer token for key (or the default token).
func (c *OpenDesignClient) fetchModels(key string) func(context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL("/v1/models"), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.keyFor(key))
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return nil, ParseError(resp, body)
		}
		return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	}
}

// Validate performs a live key check (a forced catalog fetch, bypassing the
// shared cache) so an invalid key can never pass account validation because
// another account refreshed the catalog recently.
func (c *OpenDesignClient) Validate(ctx context.Context, key string) error {
	_, err := c.ModelsForce(ctx, key)
	return err
}

// Usage performs one key-validity check (the cached catalog fetch) and reports
// an empty quota: the Open-Design link API exposes no usage/quota endpoint, so
// there is nothing server-side to report. It satisfies quota.UsageFetcher so
// open-design accounts are polled (and never flagged stale) like the others.
//
// When a control client is wired, the poller uses UsageFor instead (the Coding
// Plan allowance lives on the control plane and needs a second credential).
func (c *OpenDesignClient) Usage(ctx context.Context, key string) (quota.Usage, error) {
	if _, err := c.Models(ctx, key); err != nil {
		return quota.Usage{}, err
	}
	return quota.Usage{}, nil
}

// SetControlClient wires the control-plane client used by UsageFor. It is
// additive and nil-safe: without it, Open-Design usage is reported unsupported
// and no billing request is made.
func (c *OpenDesignClient) SetControlClient(control *OpenDesignControlClient) {
	c.control = control
}

// Control returns the wired control client (nil when not configured).
func (c *OpenDesignClient) Control() *OpenDesignControlClient { return c.control }

// UsageFor implements quota.AccountUsageFetcher: it validates the runtime key
// against the link catalog (so account health still comes from the model
// credential) and reads the Coding Plan allowance with the account's control
// key. The returned usage is advisory (display-only) and never errors for a
// control-plane failure — the runtime account must not be demoted by a plane
// the requests never touch.
func (c *OpenDesignClient) UsageFor(ctx context.Context, acct quota.AccountRef) (quota.Usage, error) {
	asked, err := c.checkKey(ctx, acct.Key)
	if err != nil {
		// A rejected runtime key is a real account failure.
		return quota.Usage{}, err
	}
	u := quota.Usage{Advisory: true, Unsupported: true}
	if c.control != nil {
		u, err = c.control.UsageFor(ctx, acct)
	}
	u.KeyWorks = asked
	return u, err
}

// checkKey checks one account's own key against GET /v1/models, cached per key
// for openDesignKeyValidTTL; asked tells whether the provider was asked now. It
// never reads the shared catalog cache: a revoked key must not pass because
// another key warmed that cache.
func (c *OpenDesignClient) checkKey(ctx context.Context, key string) (asked bool, err error) {
	token := c.keyFor(key)
	fp := openDesignKeyFingerprint(token)
	c.validMu.Lock()
	at, ok := c.valid[fp]
	c.validMu.Unlock()
	if ok && time.Since(at) < openDesignKeyValidTTL {
		return false, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL("/v1/models"), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return true, ParseError(resp, body)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<20))
	c.validMu.Lock()
	if c.valid == nil {
		c.valid = map[string]time.Time{}
	}
	c.valid[fp] = time.Now()
	c.validMu.Unlock()
	return true, nil
}

// NewInferenceRequest builds an outbound OpenAI-compatible request for the
// given path (e.g. "/v1/chat/completions") with the Bearer token applied.
func (c *OpenDesignClient) NewInferenceRequest(ctx context.Context, method, path string, body io.Reader, key string, _ AuthStyle) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.apiURL(path), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.keyFor(key))
	return req, nil
}

// Do executes a prepared request (used by the proxy's inference path).
func (c *OpenDesignClient) Do(req *http.Request) (*http.Response, error) {
	return inferenceDo(c.infer, c.http, req)
}

// NewOpenDesignClientWithClient builds a client with a custom *http.Client
// (used by tests).
func NewOpenDesignClientWithClient(baseURL, defaultKey string, hc *http.Client) *OpenDesignClient {
	if baseURL == "" {
		baseURL = "https://amr-link.open-design.ai/v1"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	var tr *http.Transport
	if ht, ok := hc.Transport.(*http.Transport); ok {
		tr = ht
	}
	return &OpenDesignClient{baseURL: baseURL, defaultKey: strings.TrimSpace(defaultKey), transport: tr, http: hc, infer: inferenceClient(hc, tr), catalog: newOpenDesignCatalog()}
}
