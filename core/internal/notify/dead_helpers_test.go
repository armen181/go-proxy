// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package notify

import (
	"fmt"
	"net"
	"net/url"
)

// Enabled reports whether the notifier will actually fire (URL + events set).
func (n *WebhookNotifier) Enabled() bool {
	return n.url != "" && len(n.events) > 0
}

// Events returns the event types this notifier listens for (for tests/debug).
func (n *WebhookNotifier) Events() []string {
	out := make([]string, 0, len(n.events))
	for e := range n.events {
		out = append(out, e)
	}
	return out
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
