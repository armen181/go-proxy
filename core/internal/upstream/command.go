// Package upstream implements the client for the OpenCode Go Zen API
// (https://opencode.ai/zen/go) and the Command Code gateway
// (https://api.commandcode.ai). The CommandCode client converts the OpenAI
// chat.completions wire format to the gateway's proprietary /alpha/generate
// envelope (see convert.go) and maps the gateway's billing/credits usage
// shape onto the quota model.
package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/quota"
)

// CommandBaseURL is the Command Code gateway base URL.
const CommandBaseURL = "https://api.commandcode.ai"

// CommandVersion is the x-command-code-version header value the gateway
// requires (any value >= 0.18.10 works; below that it returns
// upgrade_required). Kept in lockstep with the installed Command Code CLI.
const CommandVersion = "1.74.0"

// commandModelsCacheTTL is how long the probed model catalog is cached.
const commandModelsCacheTTL = 4 * time.Hour

// CommandClient talks to one Command Code gateway base URL.
type CommandClient struct {
	baseURL   string
	transport *http.Transport
	http      *http.Client
	// infer sends inference requests, each on its own connection.
	infer *http.Client
	// modelsMu guards modelsByKey: probed catalogs keyed by key fingerprint
	// (never the key itself). Empty results are never stored.
	modelsMu    sync.RWMutex
	modelsByKey map[string]cmdModelsEntry
	// plan is the per-key entitlement (plan) memory (command_plan.go):
	// SHA-256 key fingerprints → remembered /provider/v1 entitlement.
	plan *planCache
}

// NewCommandClient builds a client with default settings (TLS, no overall
// request timeout for streaming, 120s response-header timeout).
func NewCommandClient(baseURL string) *CommandClient {
	return NewCommandClientWithDialContext(baseURL, nil)
}

// NewCommandClientWithDialContext builds a client whose transport dials via
// dialFn when non-nil (per-provider NetNS VPN — host network untouched).
func NewCommandClientWithDialContext(baseURL string, dialFn func(ctx context.Context, network, addr string) (net.Conn, error)) *CommandClient {
	if baseURL == "" {
		baseURL = CommandBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	tr := NewTransport()
	if dialFn != nil {
		tr.DialContext = dialFn
	}
	hc := &http.Client{Transport: tr}
	return &CommandClient{
		baseURL:   baseURL,
		transport: tr,
		http:      hc,
		infer:     inferenceClient(hc, tr),
		plan:      newPlanCache(),
	}
}

// Transport returns the underlying http.Transport (for VPN per-provider cloning).
func (c *CommandClient) Transport() *http.Transport { return c.transport }

// SetDial swaps the transport's DialContext in-place (see Client.SetDial).
func (c *CommandClient) SetDial(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	if c.transport != nil {
		c.transport.DialContext = fn
	}
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// BaseURL returns the configured base URL.
func (c *CommandClient) BaseURL() string { return c.baseURL }

// commandCredits is the live shape of GET /alpha/billing/credits (verified
// against the gateway). The fiveHour/weekly windows are dollar-denominated
// caps; credits holds the remaining monthly balance.
// Exceeded fields tolerate bool or string ("true"/"false") from the gateway.
type commandCredits struct {
	Credits struct {
		BelowThreshold   bool    `json:"belowThreshold"`
		CreditThreshold  float64 `json:"creditThreshold"`
		MonthlyCredits   float64 `json:"monthlyCredits"`
		PurchasedCredits float64 `json:"purchasedCredits"`
		FreeCredits      float64 `json:"freeCredits"`
	} `json:"credits"`
	WindowLimits struct {
		Limited  *flexBool `json:"limited"`
		Exceeded *flexBool `json:"exceeded"`
		FiveHour struct {
			Used     float64  `json:"used"`
			Cap      float64  `json:"cap"`
			Exceeded flexBool `json:"exceeded"`
			ResetAt  int64    `json:"resetAt"` // epoch milliseconds
		} `json:"fiveHour"`
		Weekly struct {
			Used     float64  `json:"used"`
			Cap      float64  `json:"cap"`
			Exceeded flexBool `json:"exceeded"`
			ResetAt  int64    `json:"resetAt"` // epoch milliseconds
		} `json:"weekly"`
	} `json:"windowLimits"`
}

// flexBool tolerates bool or string ("true"/"false", "1"/"0") for gateway compatibility.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		switch s {
		case "true", "True", "TRUE", "1":
			*b = true
		case "false", "False", "FALSE", "0", "":
			*b = false
		default:
			*b = false
		}
		return nil
	}
	var v bool
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*b = flexBool(v)
	return nil
}

func (b flexBool) Bool() bool { return bool(b) }

// commandWindow converts a dollar window (used/cap) to a quota.Window with a
// percent 0–100, the reset time (epoch ms → time.Time) and the USD cap as the
// display allowance.
func commandWindow(used, cap float64, exceeded bool, resetMs int64) quota.Window {
	w := quota.Window{Status: "ok", Allowance: cap}
	if cap > 0 {
		w.Percent = clampPercent(used / cap * 100)
	}
	if exceeded || w.Percent >= 100 {
		w.Status = "rate-limited"
		w.Percent = 100
	}
	if resetMs > 0 {
		w.ResetsAt = time.UnixMilli(resetMs)
	}
	return w
}

// commandSubscriptionData is the live shape of GET
// /alpha/billing/subscriptions: the active plan and its billing period.
type commandSubscriptionData struct {
	Status           string `json:"status"`
	PlanID           string `json:"planId"`
	CurrentPeriodEnd string `json:"currentPeriodEnd"`
}

// commandSubscription wraps the subscriptions payload ({"success":true,
// "data":{...}}).
type commandSubscription struct {
	Data *commandSubscriptionData `json:"data"`
}

// commandPlanMonthlyCredits maps a plan id to the plan's monthly credit
// allowance, mirroring the CLI's plan table (dist/cli.mjs: Xn).
var commandPlanMonthlyCredits = map[string]float64{
	"individual-go":       10,
	"individual-goat":     70,
	"individual-pro":      30,
	"individual-pro-v1":   80,
	"individual-provider": 15,
	"individual-max":      150,
	"individual-ultra":    300,
	"teams-pro":           40,
}

// planMonthlyCredits resolves a plan id to its monthly credit allowance the way
// the CLI does: lowercase, underscores → dashes, then longest matching prefix
// (so "individual-pro-v1" wins over "individual-pro").
func planMonthlyCredits(planID string) (float64, bool) {
	id := strings.ToLower(strings.ReplaceAll(planID, "_", "-"))
	best := ""
	for plan := range commandPlanMonthlyCredits {
		if strings.HasPrefix(id, plan) && len(plan) > len(best) {
			best = plan
		}
	}
	if best == "" {
		return 0, false
	}
	return commandPlanMonthlyCredits[best], true
}

// monthlyWindow derives the monthly window the way the CLI does
// (projectUsageView in dist/cli.mjs). When the subscription is active and the
// plan is known the pool is plan-anchored: max(plan monthly credits, remaining
// monthly credits) + purchased + free, and the percent is
// (pool − remaining) / pool — the gateway's monthlyCredits is the REMAINING
// balance, not the allowance, so anchoring on it alone understates the pool
// whenever spend history is unavailable. Otherwise it falls back to the usage
// summary (billing-period spend + remaining).
func (c *CommandClient) monthlyWindow(ctx context.Context, key string, credits *commandCredits) quota.Window {
	remaining := credits.Credits.MonthlyCredits + credits.Credits.PurchasedCredits + credits.Credits.FreeCredits

	if sub, err := c.fetchSubscription(ctx, key); err == nil && sub != nil {
		planCredits, known := planMonthlyCredits(sub.PlanID)
		if known && strings.EqualFold(sub.Status, "active") {
			pool := planCredits
			if credits.Credits.MonthlyCredits > pool {
				// A balance above the plan's allowance (top-up credits) is the
				// real pool, matching the CLI's max(planCredits, remaining).
				pool = credits.Credits.MonthlyCredits
			}
			pool += credits.Credits.PurchasedCredits + credits.Credits.FreeCredits
			w := quota.Window{Status: "ok", Allowance: pool}
			switch {
			case remaining <= 0:
				w.Status = "rate-limited"
				w.Percent = 100
			case remaining >= pool:
				// Balance at or above the pool: nothing spent yet.
				w.Percent = 0
			default:
				w.Percent = (pool - remaining) / pool * 100
			}
			if end, err := time.Parse(time.RFC3339, sub.CurrentPeriodEnd); err == nil {
				w.ResetsAt = end
			}
			return w
		}
	}

	// No active, recognized subscription: billing-period spend from the usage
	// summary against the remaining balance. Best-effort — if the summary fails
	// the balance alone is all we can report.
	spent, summaryErr := c.fetchMonthlySpend(ctx, key)
	if remaining <= 0 {
		return quota.Window{Status: "rate-limited", Percent: 100, Allowance: remaining}
	}
	w := quota.Window{Status: "ok", Allowance: remaining}
	if summaryErr == nil {
		w.Percent = clampPercent(spent / (spent + remaining) * 100)
		w.Allowance = spent + remaining
	}
	return w
}

// clampPercent bounds a usage percent to [0, 100]; NaN and -Inf become 0,
// +Inf becomes 100.
func clampPercent(p float64) float64 {
	switch {
	case math.IsNaN(p):
		return 0
	case p < 0:
		return 0
	case p > 100:
		return 100
	}
	return p
}

// Usage fetches the quota view for a key from GET /alpha/billing/credits,
// GET /alpha/billing/subscriptions and (as a fallback) GET /alpha/usage/summary.
// Mapping (documented in ARCHITECTURE.md §2.2-equivalent):
//
//	rolling → fiveHour window (used/cap, reset at resetAt)
//	weekly  → weekly window (used/cap, reset at resetAt)
//	monthly → plan-anchored pool when the subscription is active (see
//	          monthlyWindow), else billing-period spend + remaining balance.
//
// The fiveHour/weekly windows carry the real routing signal; the monthly
// window reflects the billing-period spend against the plan allowance.
func (c *CommandClient) Usage(ctx context.Context, key string) (quota.Usage, error) {
	credits, err := c.fetchCredits(ctx, key)
	if err != nil {
		return quota.Usage{}, err
	}

	return quota.Usage{
		Rolling: commandWindow(
			credits.WindowLimits.FiveHour.Used,
			credits.WindowLimits.FiveHour.Cap,
			credits.WindowLimits.FiveHour.Exceeded.Bool(),
			credits.WindowLimits.FiveHour.ResetAt,
		),
		Weekly: commandWindow(
			credits.WindowLimits.Weekly.Used,
			credits.WindowLimits.Weekly.Cap,
			credits.WindowLimits.Weekly.Exceeded.Bool(),
			credits.WindowLimits.Weekly.ResetAt,
		),
		Monthly: c.monthlyWindow(ctx, key, credits),
	}, nil
}

// fetchSubscription returns GET /alpha/billing/subscriptions. Best-effort: the
// monthly window falls back to the usage summary when it fails.
func (c *CommandClient) fetchSubscription(ctx context.Context, key string) (*commandSubscriptionData, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/alpha/billing/subscriptions", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, ParseCommandError(resp, body)
	}
	var payload commandSubscription
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode commandcode subscription: %w", err)
	}
	if payload.Data == nil {
		return nil, errors.New("commandcode subscription: no data")
	}
	return payload.Data, nil
}

// commandUsageSummary is the live shape of GET /alpha/usage/summary.
type commandUsageSummary struct {
	TotalCost float64 `json:"totalCost"`
}

// fetchCredits returns GET /alpha/billing/credits.
func (c *CommandClient) fetchCredits(ctx context.Context, key string) (*commandCredits, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/alpha/billing/credits", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, ParseCommandError(resp, body)
	}
	var payload commandCredits
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode commandcode credits: %w", err)
	}
	return &payload, nil
}

// fetchMonthlySpend returns totalCost from GET /alpha/usage/summary.
func (c *CommandClient) fetchMonthlySpend(ctx context.Context, key string) (float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/alpha/usage/summary", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return 0, ParseCommandError(resp, body)
	}
	var payload commandUsageSummary
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return 0, fmt.Errorf("decode commandcode usage summary: %w", err)
	}
	return payload.TotalCost, nil
}

// Whoami verifies a key against GET /alpha/whoami. It returns the user id on
// success.
func (c *CommandClient) Whoami(ctx context.Context, key string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/alpha/whoami", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return "", ParseCommandError(resp, body)
	}
	var doc struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return "", fmt.Errorf("decode whoami: %w", err)
	}
	return doc.User.ID, nil
}

// cmdModelsEntry is one key's probed catalog and when it was probed.
type cmdModelsEntry struct {
	models []Model
	at     time.Time
}

// ErrNoCommandModels is returned by ModelsForce when no catalog slug probed
// successfully (every probe failed, or the plan exposes none). Such a result
// is never cached, so the next call probes again.
var ErrNoCommandModels = errors.New("commandcode: no catalog model probed successfully")

// Models returns the cached probed model catalog for key, probing on demand
// when the cache is older than 4h (or on demand via ModelsForce).
func (c *CommandClient) Models(ctx context.Context, key string) ([]Model, error) {
	fp := keyFingerprint(key)
	c.modelsMu.RLock()
	e, ok := c.modelsByKey[fp]
	c.modelsMu.RUnlock()
	if ok && time.Since(e.at) < commandModelsCacheTTL {
		return e.models, nil
	}
	return c.ModelsForce(ctx, key)
}

// commandCatalog is the Command Code model catalog used for probing and for
// the app's price view. It is now GOAT-plan only (per the user's requirement)
// with official per-1M-token prices and monthly credit allowances from
// https://commandcode.ai/docs/plans/goat (see command_goat.go). The gateway
// decides availability per account/plan at probe time (403 = plan-gated or not
// recognized); only slugs that stream successfully are registered.
var commandCatalog = goatCatalog

// CommandCatalogEntry is one model of the GOAT-plan Command Code catalog:
// gateway slug, display name, per-1M-token USD prices and the embedded
// monthly credit allowance.
type CommandCatalogEntry struct {
	Slug       string  `json:"slug"`
	Name       string  `json:"name"`
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
	// Monthly is the USD credit allowance embedded per model on the GOAT plan.
	Monthly float64 `json:"monthly,omitempty"`
	// PeakInput/PeakOutput are the DeepSeek peak-hour rates (0 = none).
	PeakInput  float64 `json:"peakInput,omitempty"`
	PeakOutput float64 `json:"peakOutput,omitempty"`
	// Vision is true when the model accepts image input. Static catalog
	// metadata (see visionModels in command_goat.go); a probe can refine it
	// later.
	Vision bool `json:"vision,omitempty"`
	// ContextWindow is the upstream context window in tokens (0 = unknown);
	// verified against the live provider catalog.
	ContextWindow int `json:"contextWindow,omitempty"`
	// MaxOutput is the default max_tokens this proxy sends when the caller
	// omits one (the gateway has no default of its own).
	MaxOutput int `json:"maxOutput,omitempty"`
}

// CommandCatalog returns the full GOAT-plan Command Code model catalog (all
// slugs + display names + prices), regardless of per-account availability.
// The app uses it to show the provider's complete price table.
func (c *CommandClient) CommandCatalog() []CommandCatalogEntry {
	out := make([]CommandCatalogEntry, 0, len(commandCatalog))
	for _, m := range commandCatalog {
		out = append(out, CommandCatalogEntry{
			Slug:          m.Slug,
			Name:          m.Name,
			Input:         m.Input,
			Output:        m.Output,
			CacheRead:     m.CacheRead,
			CacheWrite:    m.CacheWrite,
			Monthly:       m.Monthly,
			PeakInput:     m.PeakInput,
			PeakOutput:    m.PeakOutput,
			Vision:        catalogVision(m.Slug),
			ContextWindow: goatContextWindows[m.Slug],
			MaxOutput:     defaultMaxOutputTokens,
		})
	}
	return out
}

// MapModelToSlug maps a bare model id ("deepseek-v4-flash") to the matching
// Command Code gateway slug ("deepseek/deepseek-v4-flash") by normalized name
// (vendor prefix stripped, lowercase, non-alphanumerics removed). It returns
// the model unchanged when no GOAT catalog entry matches.
func (c *CommandClient) MapModelToSlug(model string) string {
	target := NormalizeModelName(model)
	for _, m := range commandCatalog {
		if NormalizeModelName(m.Slug) == target {
			return m.Slug
		}
	}
	return model
}

// NormalizeModelName canonicalizes a model id for cross-provider matching:
// strips any vendor prefix (after the last "/"), lowercases and removes
// non-alphanumerics, so "deepseek-v4-flash" matches
// "deepseek/deepseek-v4-flash". Exported so the admin API can key the
// vision-models map by the same normalized id the app uses.
func NormalizeModelName(s string) string {
	// Strip vendor prefix: keep only the part after the last "/".
	idx := -1
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			idx = i
			break
		}
	}
	if idx >= 0 {
		s = s[idx+1:]
	}
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b = append(b, c)
		}
	}
	return string(b)
}

// ModelsForce probes every catalog slug via /alpha/generate (max_tokens: 1,
// stream) and returns the slugs whose stream completed with a finish event.
// This mirrors the opencode plugin's availability probe: 200-with-finish means
// the account's plan can use the model. When no probe succeeds it returns
// ErrNoCommandModels and caches nothing.
func (c *CommandClient) ModelsForce(ctx context.Context, key string) ([]Model, error) {
	var mu sync.Mutex
	available := make([]Model, 0, len(commandCatalog))

	var wg sync.WaitGroup
	sem := make(chan struct{}, 10) // 10 concurrent probes, like the plugin
	for _, entry := range commandCatalog {
		wg.Add(1)
		go func(slug string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			if c.probeModel(ctx, key, slug) {
				mu.Lock()
				available = append(available, Model{ID: slug})
				mu.Unlock()
			}
		}(entry.Slug)
	}
	wg.Wait()

	// Sort for determinism.
	// (commandCatalogSlugs is already ordered; concurrent appends need a sort.)
	for i := 1; i < len(available); i++ {
		for j := i; j > 0 && available[j-1].ID > available[j].ID; j-- {
			available[j-1], available[j] = available[j], available[j-1]
		}
	}

	if len(available) == 0 {
		return nil, ErrNoCommandModels
	}
	c.modelsMu.Lock()
	if c.modelsByKey == nil {
		c.modelsByKey = map[string]cmdModelsEntry{}
	}
	c.modelsByKey[keyFingerprint(key)] = cmdModelsEntry{models: available, at: time.Now()}
	c.modelsMu.Unlock()
	return available, nil
}

// probeModel sends one /alpha/generate probe and reports whether the model
// streamed a finish event.
func (c *CommandClient) probeModel(ctx context.Context, key, slug string) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	openAIBody := []byte(fmt.Sprintf(
		`{"model":%q,"messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":true}`, slug,
	))
	req, err := c.NewGenerateRequest(ctx, openAIBody, key)
	if err != nil {
		return false
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	// A model is available only when the stream contains a finish event
	// (filters out 200-with-error streams).
	conv := &CommandStreamConverter{}
	_, _ = ScanLines(resp.Body, func(line string) bool {
		conv.FeedLine(line)
		return conv.Finished()
	})
	return conv.Finished()
}

// NewGenerateRequest converts an OpenAI chat.completions body into the
// gateway wire envelope and issues POST {base}/alpha/generate with the
// CommandCode headers. The returned *http.Request is unexecuted; callers use
// Do (the response body is the gateway NDJSON stream).
func (c *CommandClient) NewGenerateRequest(ctx context.Context, body []byte, key string) (*http.Request, error) {
	gatewayBody, threadID, nameRestore, err := ConvertOpenAIRequestMapped(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/alpha/generate", bytes.NewReader(gatewayBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "cli")
	req.Header.Set("x-command-code-version", CommandVersion)
	req.Header.Set("x-cli-environment", "prod")
	// Parity with the Command Code CLI: proxied traffic must not enable
	// server-side taste learning or co-flags.
	req.Header.Set("x-taste-learning", "false")
	req.Header.Set("x-co-flag", "false")
	if threadID != "" {
		req.Header.Set("x-session-id", threadID)
		req.Header.Set("CommandCode-Session-Id", threadID)
	}
	if len(nameRestore) > 0 {
		req = req.WithContext(context.WithValue(req.Context(), toolNameRestoreKey{}, nameRestore))
	}
	return req, nil
}

type toolNameRestoreKey struct{}

// ToolNameRestore returns the wire→client tool-name map attached to a request
// built by NewGenerateRequest (nil when no tool name was bounded).
func ToolNameRestore(req *http.Request) map[string]string {
	if req == nil {
		return nil
	}
	m, _ := req.Context().Value(toolNameRestoreKey{}).(map[string]string)
	return m
}

// Do executes a prepared request (used by the proxy's inference path).
func (c *CommandClient) Do(req *http.Request) (*http.Response, error) {
	return inferenceDo(c.infer, c.http, req)
}

// MaxStreamLine caps one NDJSON line of a gateway stream. The cap is per line,
// never per stream: a stream may run for hours and carry gigabytes in total.
// 16 MiB is about 30x the largest real line seen (a tool call whose arguments
// carry a few hundred KB of file content) and bounds the memory one hostile or
// broken upstream can pin per request.
const MaxStreamLine = 16 << 20

// ErrLineTooLong is returned by ScanLines when one line exceeds MaxStreamLine.
var ErrLineTooLong = errors.New("upstream stream line exceeds 16 MiB")

// ScanLines splits r into lines and calls fn with each non-empty trimmed line
// until fn returns true (stopped). A read error or EOF in the middle of a line
// still delivers that trailing partial line to fn before returning, so a final
// record without a newline is never dropped. The returned error is the read
// error (io.EOF is reported as nil) or ErrLineTooLong.
func ScanLines(r io.Reader, fn func(line string) bool) (bool, error) {
	if r == nil {
		return false, nil
	}
	chunk := make([]byte, 4096)
	var buf []byte
	scanned := 0 // bytes of buf already known to hold no newline
	for {
		n, readErr := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for {
			idx := bytes.IndexByte(buf[scanned:], '\n')
			if idx < 0 {
				scanned = len(buf)
				break
			}
			end := scanned + idx
			line := strings.TrimSpace(string(buf[:end]))
			buf = buf[end+1:]
			scanned = 0
			if line == "" {
				continue
			}
			if fn(line) {
				return true, nil
			}
		}
		if len(buf) > MaxStreamLine {
			return false, ErrLineTooLong
		}
		if readErr != nil {
			if line := strings.TrimSpace(string(buf)); line != "" && fn(line) {
				return true, nil
			}
			if errors.Is(readErr, io.EOF) {
				return false, nil
			}
			return false, readErr
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// NewCommandClientWithClient builds a client with a custom *http.Client
// (used by tests).
func NewCommandClientWithClient(baseURL string, hc *http.Client) *CommandClient {
	if baseURL == "" {
		baseURL = CommandBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")
	var tr *http.Transport
	if ht, ok := hc.Transport.(*http.Transport); ok {
		tr = ht
	}
	return &CommandClient{baseURL: baseURL, transport: tr, http: hc, infer: inferenceClient(hc, tr), plan: newPlanCache()}
}
