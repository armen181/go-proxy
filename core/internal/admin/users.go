package admin

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/users"
)

// userList returns the managed users as admin views (no tokens), or nil when
// user management is disabled.
func (s *Server) userList() []userView {
	if s.opts.Users == nil {
		return nil
	}
	list := s.opts.Users.List()
	out := make([]userView, 0, len(list))
	for _, u := range list {
		out = append(out, s.userView(u, ""))
	}
	return out
}

// userView is the admin wire shape of one user. The token is only present on
// create/regenerate responses (the plaintext is shown exactly once).
type userView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"createdAt"`
	LastSeen  time.Time `json:"lastSeen,omitempty"`
	Token     string    `json:"token,omitempty"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	MonthlyBudget float64 `json:"monthlyBudget"`
	// RPM is the user's requests-per-minute cap (0 = unlimited).
	RPM int `json:"rpm"`
	// TPM is the user's tokens-per-minute cap (0 = unlimited).
	TPM int `json:"tpm"`
	// AllowedModels restricts the user to these models (empty = all allowed).
	AllowedModels []string `json:"allowedModels,omitempty"`
	// DeniedModels blocks these models regardless of AllowedModels.
	DeniedModels []string `json:"deniedModels,omitempty"`
	// ConsoleSignins counts the opencode sign-ins (credential pairs) the user
	// holds.
	ConsoleSignins int `json:"consoleSignins"`
}

func (s *Server) userView(u users.User, withToken string) userView {
	v := userView{
		ID: u.ID, Name: u.Name, Enabled: u.Enabled,
		CreatedAt: u.CreatedAt, LastSeen: u.LastSeen,
		MonthlyBudget: u.MonthlyBudget,
		RPM:           u.RPM,
		TPM:           u.TPM,
		AllowedModels: append([]string(nil), u.AllowedModels...),
		DeniedModels:  append([]string(nil), u.DeniedModels...),
	}
	if withToken != "" {
		v.Token = withToken
	}
	if s.opts.Users != nil {
		v.ConsoleSignins = s.opts.Users.ConsoleTokenCount(u.ID)
	}
	return v
}

// handleUsers implements GET (list) / POST (create).
func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if s.opts.Users == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "user management disabled"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		list := s.opts.Users.List()
		out := make([]userView, 0, len(list))
		for _, u := range list {
			out = append(out, s.userView(u, ""))
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": out})
	case http.MethodPost:
		var body struct {
			Name          string    `json:"name"`
			Enabled       *bool     `json:"enabled"`
			MonthlyBudget *float64  `json:"monthlyBudget"`
			RPM           *int      `json:"rpm"`
			TPM           *int      `json:"tpm"`
			AllowedModels *[]string `json:"allowedModels"`
			DeniedModels  *[]string `json:"deniedModels"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		enabled := true
		if body.Enabled != nil {
			enabled = *body.Enabled
		}
		budget := 0.0
		if body.MonthlyBudget != nil && *body.MonthlyBudget > 0 {
			budget = *body.MonthlyBudget
		}
		rpm, tpm := 0, 0
		if body.RPM != nil {
			rpm = *body.RPM
		}
		if body.TPM != nil {
			tpm = *body.TPM
		}
		u, token, err := s.opts.Users.Create(body.Name, enabled, budget, rpm, tpm, body.AllowedModels, body.DeniedModels)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := s.persistConfig(); err != nil {
			_ = s.opts.Users.Delete(u.ID)
			s.saveFailed(w, err, "the user was not created")
			return
		}
		s.publish(proxy.EventConfigChanged, u.ID, "user created")
		writeJSON(w, http.StatusCreated, s.userView(u, token))
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleUserItem implements GET /api/users/{id}, PATCH, DELETE, and
// POST /api/users/{id}/regenerate-token.
func (s *Server) handleUserItem(w http.ResponseWriter, r *http.Request) {
	if s.opts.Users == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "user management disabled"})
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/users/")
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 2 && parts[1] == "regenerate-token" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		token, err := s.opts.Users.RegenerateToken(id)
		if err != nil {
			if errors.Is(err, users.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		saveErr := s.persistConfig()
		s.publish(proxy.EventConfigChanged, id, "user token regenerated")
		if saveErr != nil {
			s.saveFailed(w, saveErr, "the old token stopped working, but the new one is not saved. Fix the cause and make a new one")
			return
		}
		u, _ := s.opts.Users.Get(id)
		writeJSON(w, http.StatusOK, s.userView(u, token))
		return
	}
	switch r.Method {
	case http.MethodGet:
		u, ok := s.opts.Users.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, s.userView(u, ""))
	case http.MethodPatch, http.MethodPut:
		var body struct {
			Name          *string   `json:"name"`
			Enabled       *bool     `json:"enabled"`
			MonthlyBudget *float64  `json:"monthlyBudget"`
			RPM           *int      `json:"rpm"`
			TPM           *int      `json:"tpm"`
			AllowedModels *[]string `json:"allowedModels"`
			DeniedModels  *[]string `json:"deniedModels"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		u, err := s.opts.Users.Update(id, body.Name, body.Enabled, body.MonthlyBudget, body.RPM, body.TPM, body.AllowedModels, body.DeniedModels)
		if err != nil {
			if errors.Is(err, users.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		saveErr := s.persistConfig()
		s.publish(proxy.EventConfigChanged, id, "user updated")
		if saveErr != nil {
			s.saveFailed(w, saveErr, "the user was changed, but only until GoProxy restarts")
			return
		}
		writeJSON(w, http.StatusOK, s.userView(u, ""))
	case http.MethodDelete:
		if err := s.opts.Users.Delete(id); err != nil {
			if errors.Is(err, users.ErrNotFound) {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		saveErr := s.persistConfig()
		s.publish(proxy.EventConfigChanged, id, "user deleted")
		if saveErr != nil {
			s.saveFailed(w, saveErr, "the user was deleted, but only until GoProxy restarts")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		w.Header().Set("Allow", "GET, PATCH, DELETE, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
