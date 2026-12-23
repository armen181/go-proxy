package proxy

import (
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// TestCommandModelRows: the GOAT catalog is exported under provider-scoped ids
// with display name, vision flag and pricing hints so OpenAI-compatible clients
// can auto-configure against /v1/models.
func TestCommandModelRows(t *testing.T) {
	rows := commandModelRows(upstream.NewCommandClient(""))
	if len(rows) == 0 {
		t.Fatal("commandModelRows returned nothing")
	}
	var v41 map[string]any
	for _, row := range rows {
		id, _ := row["id"].(string)
		if len(id) < 12 || id[:12] != "commandcode/" {
			t.Fatalf("unscoped id %q", id)
		}
		if row["owned_by"] != "commandcode" {
			t.Fatalf("owned_by = %v", row["owned_by"])
		}
		if row["id"] == "commandcode/deepseek/deepseek-v4.1-flash" {
			v41 = row
		}
	}
	if v41 == nil {
		t.Fatal("deepseek/deepseek-v4.1-flash missing")
	}
	if v41["name"] != "DeepSeek V4.1 Flash" || v41["vision"] != true {
		t.Fatalf("v4.1 row = %v", v41)
	}
	if v41["context_length"] != 1000000 || v41["max_output_tokens"] != 64000 {
		t.Fatalf("v4.1 config facts = %v", v41)
	}
	pricing, _ := v41["pricing"].(map[string]any)
	if pricing == nil || pricing["input"] != 0.15 || pricing["output"] != 0.60 ||
		pricing["monthly_credits"] != float64(100) {
		t.Fatalf("v4.1 pricing = %v", pricing)
	}
}

// TestEnrichOpenModelRows: upstream OpenCode rows gain context_length from the
// shared facts table and vision from either the upstream flag or the table.
func TestEnrichOpenModelRows(t *testing.T) {
	rows := enrichOpenModelRows([]upstream.Model{
		{ID: "deepseek-v4-flash", Object: "model", OwnedBy: "opencode"},
		{ID: "kimi-k3", Object: "model"},
		{ID: "unknown-model", Object: "model"},
	})
	if len(rows) != 3 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0]["context_length"] != 1000000 {
		t.Fatalf("deepseek context_length = %v", rows[0]["context_length"])
	}
	if _, has := rows[0]["vision"]; has {
		t.Fatalf("deepseek-v4-flash must stay text-only: %v", rows[0])
	}
	if rows[1]["context_length"] != 1000000 || rows[1]["vision"] != true {
		t.Fatalf("kimi-k3 row = %v", rows[1])
	}
	if _, has := rows[2]["context_length"]; has {
		t.Fatalf("unknown model must not invent a window: %v", rows[2])
	}
}

func TestCommandModelRowsNilClient(t *testing.T) {
	if rows := commandModelRows(nil); rows != nil {
		t.Fatalf("nil client rows = %v", rows)
	}
}

// TestCommandModelRowsForBaseURL: the /commandcode/v1 list uses BARE slugs
// (the base URL pins the provider) while keeping the config facts.
func TestCommandModelRowsForBaseURL(t *testing.T) {
	rows := commandModelRowsForBaseURL(upstream.NewCommandClient(""))
	var v41 map[string]any
	for _, row := range rows {
		id, _ := row["id"].(string)
		if strings.HasPrefix(id, "commandcode/") {
			t.Fatalf("base-url list must use bare ids: %q", id)
		}
		if id == "deepseek/deepseek-v4.1-flash" {
			v41 = row
		}
	}
	if v41 == nil {
		t.Fatal("deepseek/deepseek-v4.1-flash missing")
	}
	if v41["context_length"] != 1000000 || v41["max_output_tokens"] != 64000 || v41["vision"] != true {
		t.Fatalf("base-url row facts = %v", v41)
	}
}
