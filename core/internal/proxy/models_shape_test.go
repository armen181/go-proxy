package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestHandleModelsSurvivesShapeDrift: the live OpenCode catalog uses the
// object form of modalities. One odd entry must not turn /v1/models into a
// 502; the whole catalog must still be served with its vision facts.
func TestHandleModelsSurvivesShapeDrift(t *testing.T) {
	z := newZenMock(t)
	z.modelsFixture = "models_v2.json"
	srv, _, _, _ := buildProxy(t, z, nil, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	resp, err := http.Get(ts.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body = %.200s", resp.StatusCode, body)
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rows := map[string]map[string]any{}
	for _, row := range out.Data {
		if id, ok := row["id"].(string); ok {
			rows[id] = row
		}
	}
	if len(rows) < 30 {
		t.Fatalf("rows = %d, want the full OpenCode catalog (>= 30)", len(rows))
	}
	flash, ok := rows["deepseek-v4.1-flash"]
	if !ok {
		t.Fatal("deepseek-v4.1-flash missing from /v1/models")
	}
	if flash["vision"] != true {
		t.Errorf("deepseek-v4.1-flash vision = %v, want true", flash["vision"])
	}
	if pro, ok := rows["deepseek-v4-pro"]; !ok {
		t.Error("deepseek-v4-pro missing from /v1/models")
	} else if pro["vision"] == true {
		t.Error("deepseek-v4-pro is text-only but was advertised as vision")
	}
}
