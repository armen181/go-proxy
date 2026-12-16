package config

import (
	"fmt"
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
	Label       string `json:"label,omitempty"` // e.g. "192.168.5.20" or a PC name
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
	}
	if utf8.RuneCountInString(o.WorkspaceName) > maxOpencodeWorkspaceName {
		return fmt.Errorf("opencode.workspaceName is longer than %d characters", maxOpencodeWorkspaceName)
	}
	if len(o.Models) > maxOpencodeModels {
		return fmt.Errorf("opencode.models has more than %d ids", maxOpencodeModels)
	}
	return nil
}
