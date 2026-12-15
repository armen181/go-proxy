package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Open-Design issues the control key (vela_ctrl_…) — the only credential that
// can read the Coding Plan allowance — through the same CLI device
// authorization the Vela CLI (`vela login`) and scripts/open-design-login.sh
// use: start an authorization, the user approves it on an Open-Design page,
// then the token endpoint hands out the keys.

// DeviceAuthCLIVersion is the CLI version announced when starting a device
// authorization (matches scripts/open-design-login.sh).
const DeviceAuthCLIVersion = "0.1.4"

// Device authorization states reported by PollDeviceToken.
const (
	DeviceAuthPending  = "pending"
	DeviceAuthApproved = "approved"
	DeviceAuthDenied   = "denied"
	DeviceAuthExpired  = "expired"
)

// DeviceAuthorization is a started sign-in. DeviceSecret must stay server-side.
type DeviceAuthorization struct {
	DeviceID      string
	DeviceSecret  string
	UserCode      string
	ActivationURL string
	// PollInterval is the vendor's requested poll interval; 0 when it gave
	// none (the caller applies its own default).
	PollInterval time.Duration
	ExpiresAt    time.Time
}

// DeviceToken is one poll result. ControlKey is set only when approved.
type DeviceToken struct {
	Status     string
	ControlKey string
	RuntimeKey string
}

// StartDeviceAuthorization begins a CLI sign-in for host (shown to the user
// on the approval page). The activation URL is verified to be an https
// Open-Design page before it is returned: it is opened in the user's browser.
func (c *OpenDesignControlClient) StartDeviceAuthorization(ctx context.Context, host string) (*DeviceAuthorization, error) {
	body, _ := json.Marshal(map[string]string{"cliVersion": DeviceAuthCLIVersion, "host": host, "profile": "prod"})
	raw, err := c.postJSON(ctx, c.apiURL("/api/v1/cli/device-authorizations"), body)
	if err != nil {
		return nil, fmt.Errorf("start device authorization: %w", err)
	}
	var doc struct {
		DeviceID            string          `json:"deviceId"`
		DeviceSecret        string          `json:"deviceSecret"`
		UserCode            string          `json:"userCode"`
		ActivationURL       string          `json:"activationUrl"`
		PollIntervalSeconds json.RawMessage `json:"pollIntervalSeconds"`
		ExpiresAt           string          `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("start device authorization: decode: %w", err)
	}
	if doc.DeviceID == "" || doc.DeviceSecret == "" {
		return nil, fmt.Errorf("start device authorization: response has no deviceId/deviceSecret")
	}
	if err := checkActivationURL(doc.ActivationURL); err != nil {
		return nil, err
	}
	da := &DeviceAuthorization{
		DeviceID:      doc.DeviceID,
		DeviceSecret:  doc.DeviceSecret,
		UserCode:      doc.UserCode,
		ActivationURL: doc.ActivationURL,
	}
	var secs float64
	if json.Unmarshal(doc.PollIntervalSeconds, &secs) == nil && secs > 0 {
		da.PollInterval = time.Duration(secs * float64(time.Second))
	}
	if t, err := time.Parse(time.RFC3339Nano, doc.ExpiresAt); err == nil {
		da.ExpiresAt = t
	}
	return da, nil
}

// PollDeviceToken asks whether the user approved the sign-in. Transport or
// decode failures are returned as errors (the caller keeps polling); an
// unknown or missing status means still pending.
func (c *OpenDesignControlClient) PollDeviceToken(ctx context.Context, deviceID, deviceSecret string) (*DeviceToken, error) {
	body, _ := json.Marshal(map[string]string{"deviceSecret": deviceSecret})
	raw, err := c.postJSON(ctx, c.apiURL("/api/v1/cli/device-authorizations/"+url.PathEscape(deviceID)+"/token"), body)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Status     string `json:"status"`
		ControlKey string `json:"controlKey"`
		RuntimeKey string `json:"runtimeKey"`
		User       *struct {
			ControlKey string `json:"controlKey"`
			RuntimeKey string `json:"runtimeKey"`
		} `json:"user"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("device token: decode: %w", err)
	}
	tok := &DeviceToken{ControlKey: doc.ControlKey, RuntimeKey: doc.RuntimeKey}
	if doc.User != nil {
		if tok.ControlKey == "" {
			tok.ControlKey = doc.User.ControlKey
		}
		if tok.RuntimeKey == "" {
			tok.RuntimeKey = doc.User.RuntimeKey
		}
	}
	if tok.ControlKey != "" {
		tok.Status = DeviceAuthApproved
		return tok, nil
	}
	switch strings.ToLower(strings.TrimSpace(doc.Status)) {
	case "expired":
		tok.Status = DeviceAuthExpired
	case "denied", "rejected", "canceled", "cancelled":
		tok.Status = DeviceAuthDenied
	default:
		tok.Status = DeviceAuthPending
	}
	return tok, nil
}

// postJSON POSTs body and returns the response body. A non-2xx answer is an
// error unless it carries a JSON body: the token endpoint may answer pending
// or terminal states with a 4xx, which PollDeviceToken decodes.
func (c *OpenDesignControlClient) postJSON(ctx context.Context, u string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && json.Valid(raw) && strings.Contains(string(raw), `"status"`) {
		return raw, nil
	}
	return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
}

// checkActivationURL accepts only https pages on open-design.ai (or a
// subdomain): the URL is opened in the operator's browser.
func checkActivationURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return fmt.Errorf("untrusted activation URL %q", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host != "open-design.ai" && !strings.HasSuffix(host, ".open-design.ai") {
		return fmt.Errorf("untrusted activation URL %q", raw)
	}
	return nil
}
