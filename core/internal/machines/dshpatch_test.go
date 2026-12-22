package machines

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
)

func testDSHProvider() dshProvider {
	return dshProvider{
		DisplayName: "GoProxy",
		API:         "openai-completions",
		BaseURL:     "http://192.168.1.10:4880/v1",
		APIKeyEnv:   dshKeyEnv,
		Models: []dshModel{
			{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", ContextWindow: 1000000,
				Input: []string{"text", "image"}, ReasoningEfforts: map[string]string{"high": "high", "max": "max"}},
			{ID: "glm-5.1", Input: []string{"text"}},
		},
	}
}

// patchEntries decodes a home patch into its entries.
func patchEntries(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	if err := yaml.Unmarshal(data, &out); err != nil {
		t.Fatalf("patch is not a YAML list: %v\n%s", err, data)
	}
	return out
}

func entryByID(entries []map[string]any, id string) map[string]any {
	var last map[string]any
	for _, e := range entries {
		if e["id"] == id {
			last = e
		}
	}
	return last
}

func dig(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[k]
	}
	return cur
}

// A PC without a home patch gets one with GoProxy's provider and default.
func TestDSHPatchFromNothing(t *testing.T) {
	out, err := editDSHPatch(nil, testDSHProvider(), &dshDefault{Model: "deepseek-v4.1-flash", ReasoningEffort: "max"})
	if err != nil {
		t.Fatal(err)
	}
	es := patchEntries(t, out)
	gp := dig(entryByID(es, "llm-pi-ai"), "config", "providers", "goproxy")
	if dig(gp.(map[string]any), "baseURL") != "http://192.168.1.10:4880/v1" || dig(gp.(map[string]any), "apiKeyEnv") != dshKeyEnv {
		t.Fatalf("provider: %v", gp)
	}
	def := dig(entryByID(es, "agent-default-model"), "config").(map[string]any)
	if def["provider"] != dshProviderID || def["model"] != "deepseek-v4.1-flash" || def["reasoningEffort"] != "max" {
		t.Fatalf("default: %v", def)
	}
	if strings.Contains(string(out), "maxTokens") {
		t.Fatal("maxTokens must not be written: dsh sends it as a per-request cap")
	}
}

// The owner's own entries, other providers and comments stay; GoProxy's
// provider is replaced, not duplicated.
func TestDSHPatchKeepsOwnerEntries(t *testing.T) {
	src := []byte(`# my settings
- id: llm-pi-ai
  config:
    providers:
      my-gateway:
        api: openai-completions
        baseURL: https://gateway.example/v1
        apiKeyEnv: GATEWAY_API_KEY
      goproxy:
        baseURL: http://old:4880/v1
- id: ui-theme
  config:
    theme: dark
- insert:
    - id: web-search-acme
      name: '@example/dsh-web-search-acme'
`)
	out, err := editDSHPatch(src, testDSHProvider(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "# my settings") {
		t.Fatalf("comment lost:\n%s", s)
	}
	es := patchEntries(t, out)
	if len(es) != 3 {
		t.Fatalf("%d entries, want 3 (nothing added, nothing lost):\n%s", len(es), s)
	}
	llm := entryByID(es, "llm-pi-ai")
	if dig(llm, "config", "providers", "my-gateway", "apiKeyEnv") != "GATEWAY_API_KEY" {
		t.Fatalf("owner's provider lost:\n%s", s)
	}
	if dig(llm, "config", "providers", "goproxy", "baseURL") != "http://192.168.1.10:4880/v1" {
		t.Fatalf("goproxy not replaced:\n%s", s)
	}
	if dig(entryByID(es, "ui-theme"), "config", "theme") != "dark" || entryByID(es, "agent-default-model") != nil {
		t.Fatalf("other entries changed or a default was added without being asked:\n%s", s)
	}
}

// Setting the default keeps other fields of the owner's entry.
func TestDSHPatchDefaultKeepsOtherFields(t *testing.T) {
	src := []byte("- id: agent-default-model\n  config:\n    provider: deepseek-official\n    model: deepseek-flash\n    extra: keep\n")
	out, err := editDSHPatch(src, testDSHProvider(), &dshDefault{Model: "glm-5.1"})
	if err != nil {
		t.Fatal(err)
	}
	def := dig(entryByID(patchEntries(t, out), "agent-default-model"), "config").(map[string]any)
	if def["provider"] != dshProviderID || def["model"] != "glm-5.1" || def["extra"] != "keep" {
		t.Fatalf("default: %v", def)
	}
	if _, ok := def["reasoningEffort"]; ok {
		t.Fatalf("a model without reasoning levels keeps no reasoningEffort: %v", def)
	}
}

// Disconnect removes only what GoProxy owns: its provider, and the default
// when it still points at GoProxy.
func TestDSHPatchRemove(t *testing.T) {
	first, err := editDSHPatch([]byte("- id: llm-pi-ai\n  config:\n    providers:\n      mine:\n        baseURL: https://x/v1\n"),
		testDSHProvider(), &dshDefault{Model: "glm-5.1"})
	if err != nil {
		t.Fatal(err)
	}
	out, changed, err := removeDSHPatch(first)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	es := patchEntries(t, out)
	if dig(entryByID(es, "llm-pi-ai"), "config", "providers", "goproxy") != nil {
		t.Fatalf("goproxy provider left:\n%s", out)
	}
	if dig(entryByID(es, "llm-pi-ai"), "config", "providers", "mine", "baseURL") != "https://x/v1" {
		t.Fatalf("owner's provider lost:\n%s", out)
	}
	if entryByID(es, "agent-default-model") != nil {
		t.Fatalf("GoProxy's default left:\n%s", out)
	}
	// A default the owner later pointed elsewhere is not GoProxy's to remove.
	own := []byte("- id: agent-default-model\n  config:\n    provider: deepseek-official\n    model: deepseek-flash\n")
	if out, changed, _ := removeDSHPatch(own); changed || string(out) != string(own) {
		t.Fatalf("owner's default touched: changed=%v\n%s", changed, out)
	}
}

// A file that is not a YAML list is refused rather than overwritten.
func TestDSHPatchRefusesOtherShapes(t *testing.T) {
	for _, src := range []string{"theme: dark\n", "- [unbalanced\n"} {
		if _, err := editDSHPatch([]byte(src), testDSHProvider(), nil); err == nil {
			t.Fatalf("accepted %q", src)
		}
	}
	if out, err := editDSHPatch([]byte("[]\n"), testDSHProvider(), nil); err != nil || entryByID(patchEntries(t, out), "llm-pi-ai") == nil {
		t.Fatalf("empty list: %v\n%s", err, out)
	}
}

// Review 4: Disconnect takes only GoProxy's fields out of the default entry.
func TestDSHPatchRemoveKeepsOwnerDefaultFields(t *testing.T) {
	src := []byte("- id: agent-default-model\n  config:\n    provider: goproxy\n    model: glm-5.1\n    extra: keep\n")
	out, changed, err := removeDSHPatch(src)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	def := entryByID(patchEntries(t, out), "agent-default-model")
	if def == nil || dig(def, "config", "extra") != "keep" || dig(def, "config", "provider") != nil || dig(def, "config", "model") != nil {
		t.Fatalf("default after remove:\n%s", out)
	}
}

// Review 5: comments in a file without entries stay, and a file with several
// YAML documents is refused rather than cut to the first.
func TestDSHPatchKeepsCommentOnlyFileAndRefusesDocuments(t *testing.T) {
	out, err := editDSHPatch([]byte("# my notes\n# - id: ui-theme\n"), testDSHProvider(), nil)
	if err != nil || !strings.Contains(string(out), "# my notes") || entryByID(patchEntries(t, out), "llm-pi-ai") == nil {
		t.Fatalf("err %v:\n%s", err, out)
	}
	if _, err := editDSHPatch([]byte("- id: a\n---\n- id: b\n"), testDSHProvider(), nil); err == nil {
		t.Fatal("a file with two documents was accepted")
	}
}

// The quota plugin is one insert row of the home patch; the owner's own
// insert rows (other plugins) stay, also in the same insert entry.
func TestDSHPatchPluginRow(t *testing.T) {
	src := []byte("- insert:\n    - id: web-search-acme\n      name: '@example/dsh-web-search-acme'\n- id: ui-theme\n  config:\n    theme: dark\n")
	out, changed, err := editDSHPlugin(src, "/home/u/.local/share/goproxy/dsh/plugin/index.js")
	if err != nil || !changed {
		t.Fatalf("add: changed=%v err=%v", changed, err)
	}
	s := string(out)
	for _, want := range []string{"id: goproxy-dsh-quota", "name: /home/u/.local/share/goproxy/dsh/plugin/index.js", "web-search-acme", "theme: dark"} {
		if !strings.Contains(s, want) {
			t.Fatalf("after add, %q missing:\n%s", want, s)
		}
	}
	// Again with another path: replaced, not added twice.
	out, _, err = editDSHPlugin(out, "/home/v/.local/share/goproxy/dsh/plugin/index.js")
	if err != nil || strings.Count(string(out), "goproxy-dsh-quota") != 1 || !strings.Contains(string(out), "/home/v/") {
		t.Fatalf("replace: %v\n%s", err, out)
	}
	// Removed: the owner's rows stay.
	out, changed, err = editDSHPlugin(out, "")
	if err != nil || !changed || strings.Contains(string(out), "goproxy-dsh-quota") || !strings.Contains(string(out), "web-search-acme") || !strings.Contains(string(out), "theme: dark") {
		t.Fatalf("remove: changed=%v err=%v\n%s", changed, err, out)
	}
	// Our row alone in its insert entry: the entry goes with it.
	only, _, _ := editDSHPlugin(nil, "/p/index.js")
	gone, _, _ := editDSHPlugin(only, "")
	if strings.Contains(string(gone), "insert") {
		t.Fatalf("empty insert entry left:\n%s", gone)
	}
	// removeDSHPatch (Disconnect) takes it out too.
	out, changed, err = removeDSHPatch(only)
	if err != nil || !changed || strings.Contains(string(out), "goproxy-dsh-quota") {
		t.Fatalf("disconnect: changed=%v err=%v\n%s", changed, err, out)
	}
}

func TestEditDSHCompactionSetsAndRemovesGoProxyPolicies(t *testing.T) {
	src := []byte("- id: '@deepseek-ai/dsh-compaction-basic'\n  config:\n    modelPolicies:\n      - provider: other\n        model: m1\n        thresholdRatio: 0.5\n")
	out, err := editDSHCompaction(src, []dshCompactionPolicy{{Provider: dshProviderID, Model: "big", ThresholdRatio: 0.6}})
	if err != nil {
		t.Fatal(err)
	}
	var doc []map[string]any
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	cfg := doc[0]["config"].(map[string]any)
	pol := cfg["modelPolicies"].([]any)
	if len(pol) != 2 {
		t.Fatalf("policies = %v, want other + goproxy", pol)
	}
	if pol[1].(map[string]any)["provider"] != dshProviderID || pol[1].(map[string]any)["model"] != "big" {
		t.Fatalf("goproxy policy = %v", pol[1])
	}
	// Re-applying replaces GoProxy's policy instead of duplicating it.
	out, err = editDSHCompaction(out, []dshCompactionPolicy{{Provider: dshProviderID, Model: "big2", ThresholdRatio: 0.7}})
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	cfg = doc[0]["config"].(map[string]any)
	pol = cfg["modelPolicies"].([]any)
	if len(pol) != 2 {
		t.Fatalf("policies after reapply = %v, want 2", pol)
	}
	if prov := pol[1].(map[string]any)["provider"]; prov != dshProviderID {
		t.Fatalf("unexpected provider %v", prov)
	}
	// Empty policies remove GoProxy's entry but keep the owner's policy.
	out, err = editDSHCompaction(out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	cfg = doc[0]["config"].(map[string]any)
	pol = cfg["modelPolicies"].([]any)
	if len(pol) != 1 || pol[0].(map[string]any)["provider"] != "other" {
		t.Fatalf("remaining policies = %v", pol)
	}
}

func TestDSHCompactionPoliciesThreshold(t *testing.T) {
	settings := config.Settings{CompactAtTokens: 600000}
	models := []console.Model{{ID: "big", Context: 1000000, Output: 64000}}
	got := dshCompactionPolicies(settings, config.Machine{}, models)
	if len(got) != 1 || got[0].Model != "big" || got[0].ThresholdRatio < 0.59 || got[0].ThresholdRatio > 0.61 {
		t.Fatalf("policies = %+v, want big at 0.6", got)
	}
	if got := dshCompactionPolicies(config.Settings{CompactAtTokens: 900000}, config.Machine{}, models); len(got) != 0 {
		t.Fatalf("late threshold produced policies: %+v", got)
	}
}
