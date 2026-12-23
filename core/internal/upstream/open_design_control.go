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

// Open-Design reports the Coding Plan allowance on a SEPARATE control plane
// (https://amr-api.open-design.ai), which accepts only the control key
// (vela_ctrl_…) and rejects the runtime key (sk-amr-…) with 401. The read is
// three GETs:
//
//	GET /api/v1/workspaces/current              → activeWorkspaceId
//	GET /api/v1/workspaces/{id}/billing/preflight → codingPlan.windows[] + balanceUsd
//	GET /api/v1/billing/summary                 → membership tier + period
//
// The result is advisory: it is displayed, but it never demotes, excludes or
// dates the runtime credential. Without a control key the quota is reported
// unsupported and NO billing request is made (there is deliberately no
// fallback to the runtime key).
const (
	// ControlWindowFiveHours / ControlWindowSevenDays are the vendor's own
	// durationSeconds values for the two Coding Plan windows.
	ControlWindowFiveHours = 18000
	ControlWindowSevenDays = 604800

	// ControlPlaneTimeout bounds one control-plane read. The three calls are
	// cheap GETs, so a short timeout keeps a dead plane from stalling polls.
	ControlPlaneTimeout = 20 * time.Second
)

// OpenDesignControlClient talks to the Open-Design control plane.
type OpenDesignControlClient struct {
	baseURL string
	// defaultKey is the operator-provided control token (--open-design-control-api-key
	// / OD_CONTROL_TOKEN), used when an account carries no control key.
	defaultKey string
	transport  *http.Transport
	http       *http.Client
	// readings caches successful control-plane readings per control-key
	// fingerprint for controlReadingTTL (never the key itself).
	readingsMu sync.Mutex
	readings   map[string]controlReading
}

// controlReading is one cached successful reading.
type controlReading struct {
	usage quota.Usage
	at    time.Time
}

// controlReadingTTL is how long a control-plane reading is reused.
const controlReadingTTL = 60 * time.Second

// controlKeepReading is how long the last good reading stands in for a control
// plane that cannot be read.
const controlKeepReading = time.Hour

// NewOpenDesignControlClient builds a control-plane client.
func NewOpenDesignControlClient(baseURL, defaultKey string) *OpenDesignControlClient {
	return NewOpenDesignControlClientWithDialContext(baseURL, defaultKey, nil)
}

// NewOpenDesignControlClientWithDialContext builds a client whose transport
// dials via dialFn when non-nil (per-provider NetNS VPN).
func NewOpenDesignControlClientWithDialContext(baseURL, defaultKey string, dialFn func(ctx context.Context, network, addr string) (net.Conn, error)) *OpenDesignControlClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://amr-api.open-design.ai"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	tr := NewTransport()
	tr.ResponseHeaderTimeout = ControlPlaneTimeout
	if dialFn != nil {
		tr.DialContext = dialFn
	}
	return &OpenDesignControlClient{
		baseURL:    baseURL,
		defaultKey: strings.TrimSpace(defaultKey),
		transport:  tr,
		http:       &http.Client{Transport: tr, Timeout: ControlPlaneTimeout},
	}
}

// Transport returns the underlying http.Transport (for VPN per-provider cloning).
func (c *OpenDesignControlClient) Transport() *http.Transport { return c.transport }

// SetDial swaps the transport's DialContext in-place.
func (c *OpenDesignControlClient) SetDial(fn func(ctx context.Context, network, addr string) (net.Conn, error)) {
	if c.transport != nil {
		c.transport.DialContext = fn
	}
	if c.http != nil {
		c.http.CloseIdleConnections()
	}
}

// BaseURL returns the configured control-plane base URL.
func (c *OpenDesignControlClient) BaseURL() string { return c.baseURL }

// DefaultKey returns the operator-provided fallback control key ("" when unset).
func (c *OpenDesignControlClient) DefaultKey() string { return c.defaultKey }

// apiURL joins an /api/v1 path onto the base, avoiding a duplicated segment
// when the configured base already carries /api/v1.
func (c *OpenDesignControlClient) apiURL(path string) string {
	p := path
	if strings.HasSuffix(c.baseURL, "/api/v1") && strings.HasPrefix(p, "/api/v1/") {
		p = strings.TrimPrefix(p, "/api/v1")
	}
	return c.baseURL + p
}

func (c *OpenDesignControlClient) keyFor(key string) string {
	if strings.TrimSpace(key) != "" {
		return strings.TrimSpace(key)
	}
	return c.defaultKey
}

// UsageFor reads the Coding Plan allowance for one account. It NEVER returns
// an error for a control-plane failure: a broken or unauthorized control plane
// must not affect the runtime account's health, so failures are reported as an
// unsupported advisory usage with a Note. The only hard requirement is a
// control key — without one, no request is made.
func (c *OpenDesignControlClient) UsageFor(ctx context.Context, acct quota.AccountRef) (quota.Usage, error) {
	key := c.keyFor(acct.ControlKey)
	if key == "" {
		return unsupportedControl("no control key configured; Coding Plan usage unavailable"), nil
	}
	shared := strings.TrimSpace(acct.ControlKey) == ""
	if u, ok := c.cachedReading(key); ok {
		return u, nil
	}
	ctx, cancel := context.WithTimeout(ctx, ControlPlaneTimeout)
	defer cancel()

	plan := &quota.ControlPlan{ReadAt: time.Now().UTC(), Shared: shared}

	// 1) workspace
	workspace, err := c.readWorkspace(ctx, key)
	if err != nil {
		return c.lastReading(key, redactControlError(err)), nil
	}
	plan.WorkspaceID = workspace

	// 2) billing preflight
	pre, err := c.readPreflight(ctx, key, workspace)
	if err != nil {
		return c.lastReading(key, redactControlError(err)), nil
	}
	plan.BalanceUSD = pre.balanceUSD
	plan.HasBalance = pre.hasBalance
	plan.Windows = pre.windows

	// 3) billing summary (optional: a refusal loses the tier, not the reading)
	if tier, start, end, err := c.readSummary(ctx, key); err == nil {
		plan.Tier = tier
		plan.PeriodStart = start
		plan.PeriodEnd = end
	} else {
		plan.Note = appendControlNote(plan.Note, "billing summary unavailable: "+redactControlError(err))
	}

	u := usageFromControlPlan(plan)
	c.storeReading(key, u)
	return u, nil
}

// lastReading is the answer when the control plane cannot be read (why says the
// reason): the last good reading for up to controlKeepReading. Without it, a
// short outage would hide a limit that is nearly reached, and the account would
// be used past the switch threshold.
func (c *OpenDesignControlClient) lastReading(key, why string) quota.Usage {
	c.readingsMu.Lock()
	r, ok := c.readings[keyFingerprint(key)]
	c.readingsMu.Unlock()
	if !ok || time.Since(r.at) >= controlKeepReading || r.usage.Control == nil {
		return unsupportedControl("control plane: " + why)
	}
	plan := *r.usage.Control
	plan.Note = appendControlNote(plan.Note, "control plane: "+why+"; this is the last reading")
	r.usage.Control = &plan
	return r.usage
}

// cachedReading returns a successful reading for key younger than
// controlReadingTTL.
func (c *OpenDesignControlClient) cachedReading(key string) (quota.Usage, bool) {
	c.readingsMu.Lock()
	defer c.readingsMu.Unlock()
	r, ok := c.readings[keyFingerprint(key)]
	if !ok || time.Since(r.at) >= controlReadingTTL {
		return quota.Usage{}, false
	}
	return r.usage, true
}

// storeReading caches a successful reading. Failed reads are not cached, so a
// transient control-plane error is retried on the next poll.
func (c *OpenDesignControlClient) storeReading(key string, u quota.Usage) {
	c.readingsMu.Lock()
	defer c.readingsMu.Unlock()
	if c.readings == nil {
		c.readings = map[string]controlReading{}
	}
	c.readings[keyFingerprint(key)] = controlReading{usage: u, at: time.Now()}
}

// Usage satisfies quota.UsageFetcher for callers that only have a runtime key.
// It deliberately makes no control-plane request: the runtime key is useless
// there. The poller prefers UsageFor via quota.AccountUsageFetcher.
func (c *OpenDesignControlClient) Usage(context.Context, string) (quota.Usage, error) {
	return unsupportedControl("control key required; Coding Plan usage unavailable"), nil
}

func unsupportedControl(note string) quota.Usage {
	return quota.Usage{
		Advisory:    true,
		Unsupported: true,
		Control:     &quota.ControlPlan{Note: note, ReadAt: time.Now().UTC()},
	}
}

// usageFromControlPlan mirrors the vendor's windows into the generic gauges:
// durationSeconds 18000 → rolling (5h), 604800 → weekly (7d). Any other span
// is kept in Control.Windows but does not populate a gauge. The used share is
// clamped at 100: the vendor can report 150218 used against a 150000 limit.
func usageFromControlPlan(plan *quota.ControlPlan) quota.Usage {
	u := quota.Usage{Advisory: true, Control: plan}
	for i := range plan.Windows {
		w := &plan.Windows[i]
		percent := 0.0
		if w.LimitCredits > 0 {
			percent = w.UsedCredits / w.LimitCredits * 100
		}
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
		w.Percent = percent
		status := "ok"
		if percent >= 100 || !w.Eligible {
			status = "rate-limited"
		}
		qw := quota.Window{Status: status, Percent: percent, ResetsAt: w.ResetsAt}
		switch w.DurationSeconds {
		case ControlWindowFiveHours:
			u.Rolling = qw
		case ControlWindowSevenDays:
			u.Weekly = qw
		default:
			if plan.Note == "" {
				plan.Note = fmt.Sprintf("window with durationSeconds=%d is not mapped to a gauge", w.DurationSeconds)
			}
		}
	}
	return u
}

type controlPreflight struct {
	windows    []quota.ControlWindow
	balanceUSD float64
	hasBalance bool
}

// readWorkspace performs GET /api/v1/workspaces/current.
func (c *OpenDesignControlClient) readWorkspace(ctx context.Context, key string) (string, error) {
	body, err := c.getJSON(ctx, c.apiURL("/api/v1/workspaces/current"), key)
	if err != nil {
		return "", err
	}
	if id := firstString(body, "activeWorkspaceId", "active_workspace_id"); id != "" {
		return id, nil
	}
	if w, ok := body["workspace"].(map[string]any); ok {
		if id := firstString(w, "id", "workspaceId", "activeWorkspaceId"); id != "" {
			return id, nil
		}
	}
	if data, ok := body["data"].(map[string]any); ok {
		if id := firstString(data, "activeWorkspaceId", "active_workspace_id"); id != "" {
			return id, nil
		}
		if w, ok := data["workspace"].(map[string]any); ok {
			if id := firstString(w, "id", "workspaceId", "activeWorkspaceId"); id != "" {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("workspaces/current returned no active workspace id")
}

// readPreflight performs GET /api/v1/workspaces/{id}/billing/preflight.
func (c *OpenDesignControlClient) readPreflight(ctx context.Context, key, workspaceID string) (controlPreflight, error) {
	// The workspace id is one path segment: escape it so it cannot add segments.
	endpoint := c.apiURL("/api/v1/workspaces/" + url.PathEscape(workspaceID) + "/billing/preflight")
	body, err := c.getJSON(ctx, endpoint, key)
	if err != nil {
		return controlPreflight{}, err
	}
	// Tolerate an envelope (`data.codingPlan`) or a bare `codingPlan`.
	plan := digMap(body, "codingPlan")
	if plan == nil {
		if data := digMap(body, "data"); data != nil {
			plan = digMap(data, "codingPlan")
		}
	}
	if plan == nil {
		return controlPreflight{}, fmt.Errorf("billing/preflight returned no codingPlan")
	}
	rawWindows, _ := plan["windows"].([]any)
	out := controlPreflight{}
	for _, rw := range rawWindows {
		m, ok := rw.(map[string]any)
		if !ok {
			continue
		}
		w := quota.ControlWindow{
			Name:            firstString(m, "name", "label"),
			UsedCredits:     firstFloat(m, "usedCredits", "used_credits", "used"),
			LimitCredits:    firstFloat(m, "limitCredits", "limit_credits", "limit"),
			DurationSeconds: int(firstFloat(m, "durationSeconds", "duration_seconds", "duration")),
			Eligible:        true,
			ResetsAt:        firstTime(m, "resetsAt", "resets_at", "resetAt", "reset_at"),
		}
		// eligible defaults to true: an omitted flag is not a disqualification.
		if v, ok := firstBoolOK(m, "eligible", "isEligible", "is_eligible"); ok {
			w.Eligible = v
		}
		if w.Name == "" {
			switch w.DurationSeconds {
			case ControlWindowFiveHours:
				w.Name = "5 hours"
			case ControlWindowSevenDays:
				w.Name = "7 days"
			}
		}
		out.windows = append(out.windows, w)
	}
	if len(out.windows) == 0 {
		return controlPreflight{}, fmt.Errorf("billing/preflight returned codingPlan with no windows")
	}
	if v, ok := firstFloatOK(body, "balanceUsd", "balance_usd", "balance"); ok {
		out.balanceUSD = v
		out.hasBalance = true
	} else if data := digMap(body, "data"); data != nil {
		if v, ok := firstFloatOK(data, "balanceUsd", "balance_usd", "balance"); ok {
			out.balanceUSD = v
			out.hasBalance = true
		}
	}
	return out, nil
}

// readSummary performs GET /api/v1/billing/summary and extracts the membership
// tier + subscription period. Its schema is the least documented of the three,
// so parsing is deliberately tolerant.
func (c *OpenDesignControlClient) readSummary(ctx context.Context, key string) (string, time.Time, time.Time, error) {
	body, err := c.getJSON(ctx, c.apiURL("/api/v1/billing/summary"), key)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	tier := firstString(body, "tier", "plan", "planName", "plan_name", "membershipTier", "membership_tier")
	membership := digMap(body, "membership")
	if tier == "" && membership != nil {
		tier = firstString(membership, "tier", "plan", "name")
	}
	sub := digMap(body, "subscription")
	if tier == "" && sub != nil {
		tier = firstString(sub, "tier", "plan", "planName", "plan_name")
	}
	if data := digMap(body, "data"); data != nil && tier == "" {
		tier = firstString(data, "tier", "plan", "planName", "plan_name")
	}

	var start, end time.Time
	if sub != nil {
		start = firstTime(sub, "periodStart", "period_start", "currentPeriodStart", "current_period_start", "start")
		end = firstTime(sub, "periodEnd", "period_end", "currentPeriodEnd", "current_period_end", "end")
	}
	if start.IsZero() && end.IsZero() {
		period := digMap(body, "period")
		if period != nil {
			start = firstTime(period, "start", "startAt", "start_at")
			end = firstTime(period, "end", "endAt", "end_at")
		}
	}
	return tier, start, end, nil
}

// getJSON performs one authorized GET and decodes a JSON object. The caller
// has already resolved the control key; Authorization is ALWAYS Bearer (never
// x-api-key).
func (c *OpenDesignControlClient) getJSON(ctx context.Context, url, key string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if ue := ParseError(resp, body); ue != nil {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, ue.Message)
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

// --- tolerant JSON helpers ---

func digMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func firstFloat(m map[string]any, keys ...string) float64 {
	v, _ := firstFloatOK(m, keys...)
	return v
}

func firstFloatOK(m map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch n := v.(type) {
		case float64:
			return n, true
		case json.Number:
			f, err := n.Float64()
			if err == nil {
				return f, true
			}
		case string:
			var f float64
			if _, err := fmt.Sscanf(n, "%f", &f); err == nil {
				return f, true
			}
		}
	}
	return 0, false
}

func firstBoolOK(m map[string]any, keys ...string) (bool, bool) {
	for _, k := range keys {
		if v, ok := m[k].(bool); ok {
			return v, true
		}
	}
	return false, false
}

func firstTime(m map[string]any, keys ...string) time.Time {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

func appendControlNote(note, add string) string {
	if note == "" {
		return add
	}
	return note + "; " + add
}

// redactControlError scrubs both Open-Design credential shapes from an error
// string before it can reach a log or the admin panel.
func redactControlError(err error) string {
	s := err.Error()
	for _, prefix := range []string{"vela_ctrl_", "sk-amr-"} {
		for {
			i := strings.Index(s, prefix)
			if i < 0 {
				break
			}
			j := i + len(prefix)
			for j < len(s) && (isKeyChar(s[j])) {
				j++
			}
			s = s[:i] + "[REDACTED]" + s[j:]
		}
	}
	return s
}

func isKeyChar(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-' || b == '.'
}

// NewOpenDesignControlClientWithClient builds a client with a custom
// *http.Client (used by tests).
func NewOpenDesignControlClientWithClient(baseURL, defaultKey string, hc *http.Client) *OpenDesignControlClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = "https://amr-api.open-design.ai"
	}
	baseURL = strings.TrimRight(baseURL, "/")
	var tr *http.Transport
	if ht, ok := hc.Transport.(*http.Transport); ok {
		tr = ht
	}
	return &OpenDesignControlClient{baseURL: baseURL, defaultKey: strings.TrimSpace(defaultKey), transport: tr, http: hc}
}
