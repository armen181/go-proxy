//go:build !windows

package admin

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/console"
)

// The Models section of a PC: every model once, with who serves it, what is
// on, and the default; saving stores the choice and writes the default on
// the PC.
func TestMachineModels(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	f.models = []console.Model{
		{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Context: 1000000, Efforts: []string{"low", "max"}, Providers: []string{"OpenCode Go", "Open-Design"}, Aliases: []string{"open-design/deepseek-v4.1-flash"}},
		{ID: "commandcode/z/glm", Name: "GLM", Providers: []string{"Command Code"}},
		{ID: "kimi-k3", Name: "Kimi K3"},
	}
	path := "/api/machines/" + id + "/models"
	get := func(token string) (on []string, def string, set any) {
		t.Helper()
		code, out := f.call(t, http.MethodGet, path, token, nil)
		if code != http.StatusOK {
			t.Fatalf("GET = %d %v", code, out)
		}
		rows, _ := out["models"].([]any)
		if len(rows) != 3 {
			t.Fatalf("rows = %v", rows)
		}
		for _, r := range rows {
			m := r.(map[string]any)
			if m["on"] == true {
				on = append(on, m["id"].(string))
			}
			if m["id"] == "deepseek-v4.1-flash" && (m["name"] != "DeepSeek V4.1 Flash" || len(m["providers"].([]any)) != 2) {
				t.Errorf("row = %v", m)
			}
		}
		def, _ = out["default"].(string)
		return on, def, out["set"]
	}
	if on, _, set := get(testToken); len(on) != 3 || set != false {
		t.Fatalf("before a choice: on %v, set %v; want all", on, set)
	}
	_, phone := createAPIToken(t, f.ts.URL, "phone")
	get(phone)
	body := map[string]any{"models": []string{"open-design/deepseek-v4.1-flash", "kimi-k3"}, "default": "deepseek-v4.1-flash"}
	if code, _ := f.call(t, http.MethodPut, path, phone, body); code != http.StatusForbidden {
		t.Fatalf("phone PUT = %d, want 403", code)
	}
	for _, bad := range []map[string]any{
		{"models": []string{}, "default": ""},
		{"models": []string{"kimi-k3"}, "default": "deepseek-v4.1-flash"},
		{"models": []string{"nope"}, "default": "nope"},
	} {
		if code, out := f.call(t, http.MethodPut, path, testToken, bad); code != http.StatusBadRequest {
			t.Errorf("PUT %v = %d %v, want 400", bad, code, out)
		}
	}
	code, out := f.call(t, http.MethodPut, path, testToken, body)
	if code != http.StatusAccepted {
		t.Fatalf("PUT = %d %v", code, out)
	}
	if job := f.waitJob(t, id, out["jobId"].(string)); job["ok"] != true {
		t.Fatalf("job = %v", job)
	}
	if on, def, set := get(testToken); !slices.Equal(on, []string{"deepseek-v4.1-flash", "kimi-k3"}) || def != "deepseek-v4.1-flash" || set != true {
		t.Fatalf("after saving: on %v, default %q, set %v", on, def, set)
	}
	raw, _ := os.ReadFile(filepath.Join(f.ssh.Home, ".config", "opencode", "opencode.json"))
	if !strings.Contains(string(raw), `"goproxy/deepseek-v4.1-flash"`) {
		t.Fatalf("opencode.json = %s", raw)
	}
	if code, _ := f.call(t, http.MethodPost, "/api/machines/"+id+"/actions/setup", testToken, map[string]any{"password": "long enough 1", "defaultModel": "nope"}); code != http.StatusBadRequest {
		t.Errorf("setup with an unknown default = %d, want 400", code)
	}
}

func (f *termFixture) listModels(context.Context) []console.Model { return f.models }
