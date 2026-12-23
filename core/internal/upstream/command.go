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
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// CommandBaseURL is the Command Code gateway base URL.
const CommandBaseURL = "https://api.commandcode.ai"

// CommandVersion is the x-command-code-version header value the gateway
// requires (any value >= 0.18.10 works; below that it returns
// upgrade_required). Kept in lockstep with the installed Command Code CLI.
const CommandVersion = "1.74.0"

// CommandClient talks to one Command Code gateway base URL.
type CommandClient struct {
	baseURL   string
	transport *http.Transport
	http      *http.Client
	// infer sends inference requests, each on its own connection.
	infer *http.Client
	// catalog is the account's own model list; models is what it makes
	// GoProxy offer (nil: the built-in list).
	catalog *CatalogStore
	models  atomic.Pointer[commandList]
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
	return newCommandClient(baseURL, tr, hc)
}

func newCommandClient(baseURL string, tr *http.Transport, hc *http.Client) *CommandClient {
	c := &CommandClient{baseURL: baseURL, transport: tr, http: hc, infer: inferenceClient(hc, tr), plan: newPlanCache()}
	c.catalog = NewCatalogStore(config.ProviderCommandCode, commandCatalogTTL, "", func(cat *Catalog) {
		c.models.Store(liveCommandList(cat))
	})
	return c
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
	return newCommandClient(baseURL, tr, hc)
}
