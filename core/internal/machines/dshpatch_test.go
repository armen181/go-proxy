package machines

import (
	"fmt"
	"slices"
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

// GoProxy's policies come and go; the owner's stay, also those for GoProxy's
// own models.
func TestEditDSHCompactionKeepsTheOwnersPolicies(t *testing.T) {
	src := []byte(`# my settings
- id: compaction-basic
  config:
    thresholdRatio: 0.7
    modelPolicies:
      - provider: other
        model: m1
        thresholdRatio: 0.5
      - provider: goproxy
        model: mine
        thresholdRatio: 0.4
`)
	policy := func(model string) dshCompactionPolicy {
		return dshCompactionPolicy{Provider: dshProviderID, Model: model, ThresholdRatio: 0.6, RetainRatio: 0.12}
	}
	models := func(patch []byte) (out []string) {
		t.Helper()
		var doc []struct {
			ID     string
			Config struct {
				ThresholdRatio float64          `yaml:"thresholdRatio"`
				ModelPolicies  []map[string]any `yaml:"modelPolicies"`
			}
		}
		if err := yaml.Unmarshal(patch, &doc); err != nil || len(doc) != 1 || doc[0].ID != "compaction-basic" || doc[0].Config.ThresholdRatio != 0.7 {
			t.Fatalf("%v, %+v in\n%s", err, doc, patch)
		}
		for _, p := range doc[0].Config.ModelPolicies {
			out = append(out, fmt.Sprint(p["model"], " ", p["thresholdRatio"], " ", p["retainRatio"]))
		}
		return out
	}
	own := []string{"m1 0.5 <nil>", "mine 0.4 <nil>"}

	out, err := editDSHCompaction(src, []dshCompactionPolicy{policy("big"), policy("mine")})
	if err != nil {
		t.Fatal(err)
	}
	// dsh refuses two policies for one model, so "mine" stays the owner's.
	if got := models(out); !slices.Equal(got, append(slices.Clone(own), "big 0.6 0.12")) {
		t.Fatalf("policies = %v", got)
	}
	// Writing again replaces GoProxy's policy.
	out, err = editDSHCompaction(out, []dshCompactionPolicy{policy("big2")})
	if err != nil {
		t.Fatal(err)
	}
	if got := models(out); !slices.Equal(got, append(slices.Clone(own), "big2 0.6 0.12")) {
		t.Fatalf("policies after the second write = %v", got)
	}
	// Turning the setting off and Disconnect leave the owner's file as it was.
	off, err := editDSHCompaction(out, nil)
	if err != nil || !slices.Equal(models(off), own) {
		t.Fatalf("setting off: %v, %v", err, models(off))
	}
	gone, changed, err := removeDSHPatch(out)
	if err != nil || !changed || !slices.Equal(models(gone), own) {
		t.Fatalf("disconnect: changed %v, %v, %v", changed, err, models(gone))
	}
	// Without policies of GoProxy's nothing is touched.
	for _, f := range []func() ([]byte, error){
		func() ([]byte, error) { return editDSHCompaction(src, nil) },
		func() ([]byte, error) { b, _, err := removeDSHPatch(src); return b, err },
	} {
		if same, err := f(); err != nil || string(same) != string(src) {
			t.Fatalf("a file without GoProxy's policies was changed (%v):\n%s", err, same)
		}
	}
}

// An entry that held only GoProxy's policies goes with them.
func TestEditDSHCompactionLeavesNoEmptyEntry(t *testing.T) {
	src := []byte("- id: theme\n  config:\n    dark: true\n")
	out, err := editDSHCompaction(src, []dshCompactionPolicy{{Provider: dshProviderID, Model: "big", ThresholdRatio: 0.6, RetainRatio: 0.12}})
	if err != nil || !strings.Contains(string(out), "id: compaction-basic\n") {
		t.Fatalf("%v\n%s", err, out)
	}
	if off, err := editDSHCompaction(out, nil); err != nil || string(off) != string(src) {
		t.Errorf("setting off (%v):\n%s", err, off)
	}
	if gone, changed, err := removeDSHPatch(out); err != nil || !changed || string(gone) != string(src) {
		t.Errorf("disconnect (%v):\n%s", err, gone)
	}
	bad := []byte("- id: compaction-basic\n  config:\n    modelPolicies: later\n")
	if _, err := editDSHCompaction(bad, []dshCompactionPolicy{{Provider: dshProviderID, Model: "big"}}); err == nil {
		t.Error("the owner's modelPolicies value was replaced")
	}
}

func TestDSHCompactionPoliciesThreshold(t *testing.T) {
	models := []console.Model{{ID: "big", Context: 1000000, Output: 64000}}
	for _, tc := range []struct {
		at                int
		threshold, retain float64 // 0 = no policy
	}{
		{900000, 0, 0},
		{600000, 0.6, 0.12},
		{200000, 0.2, 0.04},
		{160000, 0.16, 0.032},
		{150000, 0.15, 0.03}, // dsh's own 0.16 is above this
		{10000, 0.01, 0.002},
		{1000, 0.01, 0.002},
	} {
		got := dshCompactionPolicies(config.Settings{CompactAtTokens: tc.at}, config.Machine{}, models)
		if tc.threshold == 0 {
			if len(got) != 0 {
				t.Errorf("%d tokens: late threshold produced policies: %+v", tc.at, got)
			}
			continue
		}
		want := dshCompactionPolicy{Provider: dshProviderID, Model: "big", ThresholdRatio: tc.threshold, RetainRatio: tc.retain}
		if len(got) != 1 || got[0] != want {
			t.Errorf("%d tokens: policies = %+v, want %+v", tc.at, got, want)
		}
	}
}
