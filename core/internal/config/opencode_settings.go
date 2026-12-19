package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"
)

// ConsoleToken is one opencode sign-in credential issued to an API user. Only
// SHA-256 hex digests are stored; the plaintext is shown to opencode once.
type ConsoleToken struct {
	AccessHash  string `json:"accessHash"`
	RefreshHash string `json:"refreshHash"`
	CreatedAt   string `json:"createdAt"`       // RFC 3339 UTC
	Label       string `json:"label,omitempty"` // e.g. "192.168.1.20" or a PC name
}

// OpencodeSettings tunes how opencode sees GoProxy as its provider. Empty
// fields take the defaults returned by Resolved.
type OpencodeSettings struct {
	// PublicURL is the "http://host:port" opencode uses to reach GoProxy (no
	// path). Empty = derived from the request Host.
	PublicURL string `json:"publicURL,omitempty"`
	// ProviderID is the provider name opencode shows (default "goproxy").
	ProviderID string `json:"providerID,omitempty"`
	// WorkspaceName is the workspace name shown by opencode (default "GoProxy").
	WorkspaceName string `json:"workspaceName,omitempty"`
	// Models lists the model ids marked "Show in opencode".
	Models []string `json:"models,omitempty"`
	// ModelsSet is true once Models was chosen (even when empty).
	ModelsSet bool `json:"modelsSet,omitempty"`
	// HeaderTimeoutSec is how long opencode waits for the first answer
	// (response headers) before it gives up. 0 means DefaultHeaderTimeoutSec.
	HeaderTimeoutSec int `json:"headerTimeoutSec,omitempty"`
}

const (
	// DefaultHeaderTimeoutSec is the wait for the first answer when nothing
	// is chosen.
	DefaultHeaderTimeoutSec = 600
	// MinHeaderTimeoutSec and MaxHeaderTimeoutSec bound a non-zero wait.
	MinHeaderTimeoutSec = 60
	MaxHeaderTimeoutSec = 3600
)

// EffectiveHeaderTimeoutSec is the general wait in seconds (0 = the default).
func (o OpencodeSettings) EffectiveHeaderTimeoutSec() int {
	if o.HeaderTimeoutSec == 0 {
		return DefaultHeaderTimeoutSec
	}
	return o.HeaderTimeoutSec
}

// PCHeaderTimeoutSec is the wait in seconds for opencode on one PC: its own
// value, or the general one when the PC has none (0).
func PCHeaderTimeoutSec(general OpencodeSettings, m Machine) int {
	if m.HeaderTimeoutSec != 0 {
		return m.HeaderTimeoutSec
	}
	return general.EffectiveHeaderTimeoutSec()
}

// UserHeaderTimeoutSec is the wait in seconds for opencode when it signs in as
// userID: the value of the PC whose console user it is, else the general one.
func UserHeaderTimeoutSec(general OpencodeSettings, machines []Machine, userID string) int {
	if userID != "" {
		for _, m := range machines {
			if m.ConsoleUserID == userID || m.DSHUserID == userID {
				return PCHeaderTimeoutSec(general, m)
			}
		}
	}
	return general.EffectiveHeaderTimeoutSec()
}

// validHeaderTimeout accepts 0 (the general value) or a wait within the bounds.
func validHeaderTimeout(sec int) error {
	if sec != 0 && (sec < MinHeaderTimeoutSec || sec > MaxHeaderTimeoutSec) {
		return fmt.Errorf("headerTimeoutSec %d must be 0 (the default) or %d to %d", sec, MinHeaderTimeoutSec, MaxHeaderTimeoutSec)
	}
	return nil
}

const (
	defaultOpencodeProviderID    = "goproxy"
	defaultOpencodeWorkspaceName = "GoProxy"
	maxOpencodeWorkspaceName     = 64
	maxOpencodeModels            = 500
)

var opencodeProviderIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Resolved returns the settings with defaults filled in and a trailing slash
// stripped from PublicURL.
func (o OpencodeSettings) Resolved() OpencodeSettings {
	out := o
	out.PublicURL = strings.TrimSuffix(strings.TrimSpace(o.PublicURL), "/")
	if out.ProviderID == "" {
		out.ProviderID = defaultOpencodeProviderID
	}
	if out.WorkspaceName == "" {
		out.WorkspaceName = defaultOpencodeWorkspaceName
	}
	return out
}

// validate checks the opencode settings. Empty fields are valid.
func (o OpencodeSettings) validate() error {
	if o.ProviderID != "" {
		if !opencodeProviderIDRe.MatchString(o.ProviderID) {
			return fmt.Errorf("opencode.providerID %q must match ^[a-z0-9][a-z0-9-]{0,31}$", o.ProviderID)
		}
		if o.ProviderID == "opencode" || o.ProviderID == "opencode-go" {
			return fmt.Errorf("opencode.providerID %q is reserved", o.ProviderID)
		}
	}
	if pu := strings.TrimSuffix(o.PublicURL, "/"); pu != "" {
		u, err := url.Parse(pu)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("opencode.publicURL %q must be an http or https URL with a host", o.PublicURL)
		}
		if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("opencode.publicURL %q must not have a path", o.PublicURL)
		}
		// opencode sends its key and every prompt there.
		if !localHost(u.Hostname()) {
			return fmt.Errorf("opencode.publicURL %q must be an address on your local network (an IP such as 192.168.1.10, or a name such as mypc or mypc.lan)", o.PublicURL)
		}
	}
	if utf8.RuneCountInString(o.WorkspaceName) > maxOpencodeWorkspaceName {
		return fmt.Errorf("opencode.workspaceName is longer than %d characters", maxOpencodeWorkspaceName)
	}
	if len(o.Models) > maxOpencodeModels {
		return fmt.Errorf("opencode.models has more than %d ids", maxOpencodeModels)
	}
	if err := validHeaderTimeout(o.HeaderTimeoutSec); err != nil {
		return fmt.Errorf("opencode.%w", err)
	}
	return nil
}

// localHost reports whether host names something on the local network: a
// loopback, private or link-local IP, a single-label name, or a name under a
// suffix home routers use.
func localHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" {
		return false
	}
	if !strings.Contains(h, ".") {
		return true
	}
	for _, suf := range []string{".local", ".lan", ".home", ".internal", ".localdomain", ".home.arpa"} {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}
