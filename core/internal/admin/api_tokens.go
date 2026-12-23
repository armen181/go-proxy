package admin

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// apiTokenPrefix marks device tokens so they are recognizable in logs and
// config files (secret scanners can key on it).
const apiTokenPrefix = "gpx_"

// maxAPITokenName bounds the user-supplied device name.
const maxAPITokenName = 64

// newAPIToken returns a fresh "gpx_" + base64url(32 random bytes) secret.
func newAPIToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return apiTokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// newAPITokenID returns a random 8-byte hex id.
func newAPITokenID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// handleTokens implements GET /api/tokens (list, no secrets) and
// POST /api/tokens (create; the plaintext token is returned once).
func (s *Server) handleTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		tokens := s.opts.Live.Get().APITokens
		out := make([]map[string]any, 0, len(tokens))
		for _, t := range tokens {
			out = append(out, apiTokenJSON(t))
		}
		writeJSON(w, http.StatusOK, out)
	case http.MethodPost:
		var body struct {
			Name     string `json:"name"`
			ReadOnly bool   `json:"readOnly"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" || len(name) > maxAPITokenName {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "name is required (max 64 characters)"})
			return
		}
		tok, err := newAPIToken()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not generate token"})
			return
		}
		id, err := newAPITokenID()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not generate token id"})
			return
		}
		now := time.Now().UTC()
		entry := config.APIToken{
			ID: id, Name: name, Prefix: tok[:8], Hash: config.HashAPIToken(tok), CreatedAt: now,
			ReadOnly: body.ReadOnly,
		}
		if _, err := s.opts.Live.Update(func(c *config.Config) error {
			c.APITokens = append(c.APITokens, entry)
			return nil
		}); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			s.log.Printf("admin: persist config: %v", err)
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"id": id, "name": name, "token": tok, "createdAt": now, "readOnly": body.ReadOnly,
		})
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleTokenItem implements DELETE /api/tokens/{id} (revoke).
func (s *Server) handleTokenItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/tokens/")
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	found := false
	if _, err := s.opts.Live.Update(func(c *config.Config) error {
		kept := make([]config.APIToken, 0, len(c.APITokens))
		for _, t := range c.APITokens {
			if t.ID == id {
				found = true
				continue
			}
			kept = append(kept, t)
		}
		c.APITokens = kept
		return nil
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown token"})
		return
	}
	if err := s.persistConfig(); err != nil {
		s.log.Printf("admin: persist config: %v", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// apiTokenJSON is the list shape: never the secret or its hash.
func apiTokenJSON(t config.APIToken) map[string]any {
	var lastUsed any
	if !t.LastUsedAt.IsZero() {
		lastUsed = t.LastUsedAt
	}
	return map[string]any{
		"id": t.ID, "name": t.Name, "createdAt": t.CreatedAt,
		"lastUsedAt": lastUsed, "prefix": t.Prefix, "readOnly": t.ReadOnly,
	}
}
