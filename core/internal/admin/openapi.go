package admin

import (
	_ "embed"
	"net/http"
)

// openAPIDocument is the OpenAPI 3.0 description of the admin API served at
// GET /api/openapi.json (used by the phone app and integrators).
//
//go:embed openapi.json
var openAPIDocument []byte

// handleOpenAPI implements GET /api/openapi.json (no auth: no secrets).
func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(openAPIDocument)
}
