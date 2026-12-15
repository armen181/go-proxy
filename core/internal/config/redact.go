package config

import (
	"regexp"
)

// builtinRedactPatterns are the always-applied default regexes (M4): API keys
// (sk-…), Anthropic-style user ids (user_…), bearer tokens, x-api-key header
// values, email addresses and IPv4 addresses. They are compiled once per
// Redactor build and applied before any user-supplied pattern.
var builtinRedactPatterns = []string{
	// Generic sk- keys, including the hyphenated families sk-ant-… (Anthropic)
	// and sk-proj-… (OpenAI). \b keeps ordinary words such as "risk-…" intact.
	`\bsk-[A-Za-z0-9_-]{20,}`,
	// Open-Design runtime keys (sk-amr-…) and control-plane keys (vela_ctrl_…).
	`sk-amr-[A-Za-z0-9_-]{8,}`,
	`vela_ctrl_[A-Za-z0-9_-]{8,}`,
	`user_[A-Za-z0-9]{20,}`,
	// Authorization headers in any case, Basic and Bearer alike.
	`(?i)authorization:\s*(?:bearer|basic)\s+\S+`,
	// Bare bearer/basic credentials (any case).
	`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{3,}`,
	// JSON-encoded credential fields, e.g. "x-api-key": "…".
	`(?i)"(?:x-api-key|authorization|api[_-]?key)"\s*:\s*"[^"]+"`,
	`(?i)x-api-key:\s*[A-Za-z0-9_-]+`,
	`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`,
	`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`,
}

// Redactor scrubs sensitive content (API keys, emails, IPs, bearer tokens)
// from captured request bodies and stored error strings (M4). It is built from
// the live Settings so the compiled regexes change whenever the patterns or
// replacement are updated.
type Redactor struct {
	patterns    []*regexp.Regexp
	replacement string
}

// NewRedactor builds a Redactor from settings. User-supplied patterns are
// appended after the built-in defaults. When RedactEnabled is off the result
// is inert (Enabled()==false, Redact is a passthrough). The settings must
// have passed Validate (a compile failure here means an unvalidated config).
func NewRedactor(s Settings) *Redactor {
	if !s.RedactEnabled {
		return &Redactor{}
	}
	patternSrc := append(append([]string(nil), builtinRedactPatterns...), s.RedactPatterns...)
	patterns := make([]*regexp.Regexp, 0, len(patternSrc))
	for _, src := range patternSrc {
		if re, err := regexp.Compile(src); err == nil {
			patterns = append(patterns, re)
		}
	}
	replacement := s.RedactReplacement
	if replacement == "" {
		replacement = DefaultRedactReplacement
	}
	return &Redactor{patterns: patterns, replacement: replacement}
}

// Enabled reports whether this Redactor has any work to do.
func (r *Redactor) Enabled() bool {
	return r != nil && len(r.patterns) > 0
}

// Redact returns s with every compiled pattern's matches replaced by the
// configured replacement. A nil receiver is a no-op passthrough.
func (r *Redactor) Redact(s string) string {
	if r == nil || len(r.patterns) == 0 {
		return s
	}
	out := s
	for _, re := range r.patterns {
		out = re.ReplaceAllString(out, r.replacement)
	}
	return out
}
