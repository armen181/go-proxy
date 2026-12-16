package admin

import (
	_ "embed"
	"encoding/json"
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
	_, _ = w.Write(s.openAPIBody())
}

// openAPIBody is the embedded document with info.version set to the build
// version (scripts/version.sh), so the file never carries its own number.
func (s *Server) openAPIBody() []byte {
	if s.opts.Version == "" {
		return openAPIDocument
	}
	var doc map[string]any
	if err := json.Unmarshal(openAPIDocument, &doc); err != nil {
		return openAPIDocument
	}
	info, ok := doc["info"].(map[string]any)
	if !ok {
		return openAPIDocument
	}
	info["version"] = s.opts.Version
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return openAPIDocument
	}
	return out
}
