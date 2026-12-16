package proxy

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

// authResult is the identity an inference or model-list request was admitted
// under. UserID is empty for anonymous (auth not required) or proxyToken
// requests.
type authResult struct {
	UserID        string
	UserName      string
	ViaProxyToken bool
}

// inboundToken returns the API key the client presented: Authorization:
// Bearer (case-insensitive scheme) first, then x-api-key. Both are used by
// opencode depending on the provider.
func inboundToken(r *http.Request) string {
	if t := bearerToken(r); t != "" {
		return t
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// authRequired reports whether anonymous requests must be refused: a proxy
// token is set, an API user is enabled, or the listener is reachable beyond
// loopback.
func (s *Server) authRequired() bool {
	if s.proxyToken() != "" {
		return true
	}
	if s.opts.Users != nil && s.opts.Users.HasEnabled() {
		return true
	}
	return !isLoopbackListen(s.opts.ProxyBind)
}

// authorize decides whether a request may proceed. A key equal to the proxy
// token (compared as SHA-256 digests in constant time) or the key of an
// enabled API user is accepted; with auth required nothing else is. The
// caller writes the 401 (writeAuthError) on a false result. It must run
// before the body is read.
func (s *Server) authorize(r *http.Request) (authResult, bool) {
	var res authResult
	tok := inboundToken(r)
	if pt := s.proxyToken(); pt != "" && tok != "" && sameSecret(tok, pt) {
		res.ViaProxyToken = true
		return res, true
	}
	// An MCP key is good for /mcp only, never for inference or model lists,
	// even when auth is not required.
	if strings.HasPrefix(tok, mcpKeyPrefix) {
		return res, false
	}
	if s.opts.Users != nil && tok != "" {
		if uid := s.opts.Users.ByToken(tok); uid != "" {
			res.UserID = uid
			if u, ok := s.opts.Users.Get(uid); ok {
				res.UserName = u.Name
			}
			return res, true
		}
	}
	if s.authRequired() {
		return res, false
	}
	return res, true
}

// mcpKeyPrefix marks MCP keys (see internal/admin/mcp.go).
const mcpKeyPrefix = "gpm_"

// sameSecret compares two secrets via their SHA-256 digests in constant time,
// so neither the length nor a prefix leaks through timing.
func sameSecret(a, b string) bool {
	da := sha256.Sum256([]byte(a))
	db := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(da[:], db[:]) == 1
}

// isLoopbackListen reports whether a listen address stays on this machine.
// An empty address means the default (loopback).
func isLoopbackListen(bind string) bool {
	b := strings.TrimSpace(bind)
	if b == "" || b == "localhost" {
		return true
	}
	ip := net.ParseIP(b)
	return ip != nil && ip.IsLoopback()
}

// allowedHosts returns the live settings' extra Host/Origin names.
func (s *Server) allowedHosts() []string {
	if s.opts.Live == nil {
		return nil
	}
	return s.opts.Live().Settings.AllowedHosts
}
