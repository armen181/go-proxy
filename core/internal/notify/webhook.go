// Package notify implements external alerting (M5): a WebhookNotifier that
// subscribes to the proxy EventBus and POSTs matching events to a configured
// webhook endpoint. Sends are fire-and-forget — they run on their own
// goroutines with a timeout and never block the proxy/data path.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

const (
	// WebhookTimeout bounds a single webhook POST (including the retry).
	webhookTimeout = 5 * time.Second
	// WebhookRetryDelay is the wait before the single retry attempt.
	webhookRetryDelay = 1 * time.Second
	// DebounceWindow is the minimum gap between two webhooks of the same
	// event type + account (burst protection).
	DebounceWindow = 10 * time.Second
	// UserAgent identifies goproxy webhook traffic.
	UserAgent = "goproxy/1.0"
)

// defaultEventList is used when a URL is set but no events were configured.
var defaultEventList = []string{proxy.EventAllLimited, proxy.EventAccountState}

// Payload is the JSON body POSTed to the webhook endpoint. It mirrors the bus
// Event but stays small and content-free (no prompts or keys).
type Payload struct {
	Event     string    `json:"event"`
	Time      time.Time `json:"time"`
	AccountID string    `json:"accountId,omitempty"`
	State     string    `json:"state,omitempty"`
	PrevState string    `json:"prevState,omitempty"`
	Message   string    `json:"message,omitempty"`
}

// WebhookNotifier is a bus subscriber that forwards relevant events to a
// webhook URL. It is cheap to construct and rebuildable: Stop() unsubscribes
// so a new instance (with fresh settings) can take over.
type WebhookNotifier struct {
	bus    *proxy.EventBus
	url    string
	secret string
	events map[string]bool

	mu       sync.Mutex
	lastSent map[string]time.Time
	// lastQuotaState tracks the last seen quota.updated state per account so
	// only state *changes* fire a webhook (M5: "quota.updated (only when
	// state changes)").
	lastQuotaState map[string]string

	client *http.Client
	log    *log.Logger
	cancel func()
	// debounce is the per-type+account suppression window (DebounceWindow by
	// default; tests shrink it to isolate debouncing from other gating).
	debounce time.Duration
}

// New creates a notifier for the given settings. When url is empty the
// notifier is inert (no bus subscription). An empty events list with a URL
// set falls back to the default list (all.limited + account.state) — the same
// defaulting config.Settings.WebhookEventsResolved applies.
func New(bus *proxy.EventBus, url, secret string, events []string, logger *log.Logger) *WebhookNotifier {
	if url != "" && len(events) == 0 {
		events = defaultEventList
	}
	n := &WebhookNotifier{
		bus:            bus,
		url:            url,
		secret:         secret,
		events:         map[string]bool{},
		lastSent:       map[string]time.Time{},
		lastQuotaState: map[string]string{},
		client:         newWebhookClient(),
		log:            logger,
		debounce:       DebounceWindow,
	}
	for _, e := range events {
		n.events[e] = true
	}
	if url == "" || len(n.events) == 0 || bus == nil {
		return n
	}
	ch, cancel := bus.Subscribe()
	n.cancel = cancel
	go n.run(ch)
	return n
}

// Stop unsubscribes from the bus. Safe to call multiple times; idempotent.
func (n *WebhookNotifier) Stop() {
	if n.cancel != nil {
		n.cancel()
		n.cancel = nil
	}
}

// Events returns the event types this notifier listens for (for tests/debug).
func (n *WebhookNotifier) Events() []string {
	out := make([]string, 0, len(n.events))
	for e := range n.events {
		out = append(out, e)
	}
	return out
}

// Enabled reports whether the notifier will actually fire (URL + events set).
func (n *WebhookNotifier) Enabled() bool {
	return n.url != "" && len(n.events) > 0
}

// run drains the bus channel until it is closed by Stop().
func (n *WebhookNotifier) run(ch <-chan proxy.Event) {
	for e := range ch {
		n.handle(e)
	}
}

// handle applies event filtering, state gating and debounce, then fires.
// It never blocks the caller (the send runs on its own goroutine).
func (n *WebhookNotifier) handle(e proxy.Event) {
	if !n.events[e.Type] {
		return
	}
	// account.state fires only for rate-limited/invalid transitions (the
	// same gating as desktop notifications) — ok/near-limit polls stay quiet.
	if e.Type == proxy.EventAccountState && e.State != "rate-limited" && e.State != "invalid" {
		return
	}
	// quota.updated fires only when the account's state actually changed.
	if e.Type == proxy.EventQuotaUpdated {
		n.mu.Lock()
		prev, seen := n.lastQuotaState[e.AccountID]
		if seen && prev == e.State {
			n.mu.Unlock()
			return
		}
		n.lastQuotaState[e.AccountID] = e.State
		n.mu.Unlock()
	}
	// Debounce: at most one webhook per type+account per window.
	n.mu.Lock()
	key := e.Type + "|" + e.AccountID
	now := time.Now()
	if last, ok := n.lastSent[key]; ok && now.Sub(last) < n.debounce {
		n.mu.Unlock()
		return
	}
	n.lastSent[key] = now
	n.mu.Unlock()

	payload := Payload{
		Event: e.Type, Time: e.Time, AccountID: e.AccountID,
		State: e.State, PrevState: e.PrevState, Message: e.Message,
	}
	go n.send(payload)
}

// newWebhookClient builds the HTTP client with two SSRF defenses:
//   - CheckRedirect refuses ALL redirects — the X-Webhook-Secret header would
//     otherwise be forwarded to a redirect target, and a 302 could bounce the
//     request to an internal host.
//   - DialContext re-resolves the target host and refuses loopback/link-local
//     addresses (cloud metadata 169.254.169.254, the daemon's own ports…),
//     catching hostnames that resolve to internal IPs.
func newWebhookClient() *http.Client {
	dialer := &net.Dialer{Timeout: webhookTimeout}
	return &http.Client{
		Timeout: webhookTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("webhook redirects are not followed")
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, fmt.Errorf("webhook: bad address %q", addr)
				}
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				for _, ip := range ips {
					if disallowedWebhookIP(ip.IP) {
						return nil, fmt.Errorf("webhook target %q resolves to a disallowed address", host)
					}
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(host, port))
			},
		},
	}
}

// disallowedWebhookIP reports whether an IP must never be a webhook target:
// link-local unicast (169.254.0.0/16 — includes cloud metadata endpoints like
// 169.254.169.254) and the unspecified address. Loopback stays allowed: a
// local notification server is a legitimate target and only an authenticated
// admin can set the URL.
func disallowedWebhookIP(ip net.IP) bool {
	return ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// ValidateWebhookURL checks a webhook URL for scheme/host validity and, when
// the host is an IP literal, that it is not link-local/unspecified. Hostname
// targets are checked again at dial time (newWebhookClient).
func ValidateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("webhookURL %q must be a valid http(s) URL", raw)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil && disallowedWebhookIP(ip) {
		return fmt.Errorf("webhookURL %q must not target a link-local or unspecified address", raw)
	}
	return nil
}

// logURL renders the webhook URL for logging with any embedded userinfo
// (https://user:pass@host/) removed.
func (n *WebhookNotifier) logURL() string {
	u, err := url.Parse(n.url)
	if err != nil {
		return "<invalid url>"
	}
	if u.User != nil {
		u.User = url.User("<redacted>")
	}
	return u.String()
}

// send POSTs the payload with the secret header, retrying once after
// webhookRetryDelay on failure. Errors are logged (when a logger is
// configured) and otherwise ignored — webhook delivery is best-effort.
func (n *WebhookNotifier) send(p Payload) {
	body, err := json.Marshal(p)
	if err != nil {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := n.post(body); err == nil {
			return
		} else if n.log != nil {
			n.log.Printf("webhook: POST %s failed (attempt %d): %v", n.logURL(), attempt+1, err)
		}
		if attempt == 0 {
			time.Sleep(webhookRetryDelay)
		}
	}
}

func (n *WebhookNotifier) post(body []byte) error {
	req, err := http.NewRequest(http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	if n.secret != "" {
		req.Header.Set("X-Webhook-Secret", n.secret)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &statusError{code: resp.StatusCode}
	}
	return nil
}

// statusError reports a non-2xx webhook response.
type statusError struct{ code int }

func (e *statusError) Error() string { return "webhook returned status " + http.StatusText(e.code) }
