package vpn

import "strings"

// ShortAccountID extracts the hex part of an account ID (after "acct-" prefix
// if present), takes the first 8 chars, lowercases and sanitizes to [a-z0-9-].
func ShortAccountID(id string) string {
	hex := id
	if strings.HasPrefix(id, "acct-") {
		hex = strings.TrimPrefix(id, "acct-")
	}
	if len(hex) > 8 {
		hex = hex[:8]
	}
	hex = strings.ToLower(hex)
	var b strings.Builder
	for _, r := range hex {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return b.String()
}

// nsNameForAccount returns the NetNS name for an account ID.
// Format: "goproxy-acct-" + first 8 chars of hex part, sanitized.
func nsNameForAccount(accountID string) string {
	return "goproxy-acct-" + ShortAccountID(accountID)
}

// shortAccountID4 returns first 4 chars of ShortAccountID for veth naming.
func shortAccountID4(id string) string {
	s := ShortAccountID(id)
	if len(s) > 4 {
		return s[:4]
	}
	return s
}
