package console

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func TestFilterModels(t *testing.T) {
	all := []Model{{ID: "a"}, {ID: "b"}, {ID: "c"}}

	if got := FilterModels(config.OpencodeSettings{}, all); len(got) != 3 {
		t.Fatalf("ModelsSet false: got %d models, want all 3", len(got))
	}
	if got := FilterModels(config.OpencodeSettings{ModelsSet: true}, all); len(got) != 0 {
		t.Fatalf("ModelsSet true and empty: got %d models, want 0", len(got))
	}
	got := FilterModels(config.OpencodeSettings{ModelsSet: true, Models: []string{"c", "a"}}, all)
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "c" {
		t.Fatalf("selected = %v, want catalog order [a c]", got)
	}
}

func goldenModels() []Model {
	return []Model{
		{
			ID: "model-a", Name: "Model A", Context: 200000, Output: 8000,
			InputUSD: 0.5, OutputUSD: 2, CacheReadUSD: 0.1, CacheWriteUSD: 0.625,
			Tools: true, Efforts: []string{"low", "high"},
		},
		{
			ID: "model-b", Name: "Model B", Context: 128000,
			Vision: true,
		},
	}
}

// normalize round-trips a value through JSON so that Go types (for example
// []string) compare equal to what decoding the golden file produces.
func normalize(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConfigDocumentGolden(t *testing.T) {
	got := ConfigDocument(config.OpencodeSettings{}.Resolved(), "http://gp.test:4880", goldenModels(), config.DefaultHeaderTimeoutSec)

	raw, err := os.ReadFile("testdata/config_document.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("golden file: %v", err)
	}
	if g := normalize(t, got); !reflect.DeepEqual(g, want) {
		gb, _ := json.MarshalIndent(g, "", "  ")
		t.Fatalf("config document differs from golden file; got:\n%s", gb)
	}
}

func TestConfigDocumentOmitsZeroFields(t *testing.T) {
	doc := normalize(t, ConfigDocument(config.OpencodeSettings{}.Resolved(), "http://gp.test", []Model{{ID: "free", Name: "Free"}}, config.DefaultHeaderTimeoutSec))
	model := doc.(map[string]any)["providers"].(map[string]any)["goproxy"].(map[string]any)["models"].(map[string]any)["free"].(map[string]any)
	for _, key := range []string{"limit", "cost", "variants"} {
		if _, ok := model[key]; ok {
			t.Fatalf("model has %q, want it omitted: %v", key, model)
		}
	}
}

func TestConfigDocumentHeaderTimeoutMilliseconds(t *testing.T) {
	doc := normalize(t, ConfigDocument(config.OpencodeSettings{}.Resolved(), "http://gp.test", nil, 1200))
	settings := doc.(map[string]any)["providers"].(map[string]any)["goproxy"].(map[string]any)["settings"].(map[string]any)
	if got := settings["headerTimeout"]; got != float64(1200000) {
		t.Fatalf("headerTimeout = %v, want 1200000 (ms)", got)
	}
	if got := settings["baseURL"]; got != "http://gp.test/v1" {
		t.Fatalf("baseURL = %v: other settings must stay", got)
	}
}

func TestConfigDocumentCompactionThresholdLowersInputWindow(t *testing.T) {
	models := []Model{{ID: "big", Context: 1000000}}
	doc := ConfigDocumentWithCompaction(config.OpencodeSettings{}.Resolved(), "http://gp.test", models, 60,
		func(m Model) int { return 600000 })
	ms := doc["providers"].(map[string]any)["goproxy"].(map[string]any)["models"].(map[string]any)
	limit := ms["big"].(map[string]any)["limit"].(map[string]any)
	if limit["context"] != 1000000 {
		t.Fatalf("context = %v, want 1000000", limit["context"])
	}
	w, _ := limit["input"].(int)
	if w == 0 || w >= 1000000 {
		t.Fatalf("input window = %v, want synthetic window below 1M", limit["input"])
	}
	// The synthetic window must make opencode compact at about 600k:
	// window - max(15% window, 16k) should be within a small rounding margin.
	start := w - opencodeCompactionBuffer(w)
	if start < 599000 || start > 601000 {
		t.Fatalf("compaction starts at %d, want ~600000", start)
	}
	// A threshold above the client's default does not change the document.
	plain := ConfigDocumentWithCompaction(config.OpencodeSettings{}.Resolved(), "http://gp.test", models, 60,
		func(m Model) int { return 999999 })
	if _, ok := plain["providers"].(map[string]any)["goproxy"].(map[string]any)["models"].(map[string]any)["big"].(map[string]any)["limit"].(map[string]any)["input"]; ok {
		t.Fatal("input limit changed for a later-than-default threshold")
	}
}

// Compaction starts at the requested point for small thresholds too. start is
// opencode 2.5.1's own rule: 15% of the window stay free, and at least 16000
// tokens in a window of 32000 or more.
func TestOpencodeCompactionWindowStartsWhereAsked(t *testing.T) {
	start := func(window int) int {
		free := window * 15 / 100
		if window >= 32000 && free < 16000 {
			free = 16000
		}
		return window - free
	}
	for _, context := range []int{24000, 40000, 128000, 200000, 1000000} {
		for _, at := range []int{1000, 10000, 20000, 27199, 27200, 27201, 50000, 90000, 90667, 91000, 150000, 600000} {
			w := opencodeCompactionWindow(context, at)
			if at >= start(context) {
				if w != 0 {
					t.Errorf("window %d, at %d: input %d, want opencode's default", context, at, w)
				}
				continue
			}
			if w == 0 || w >= context || start(w) < at || start(w) > at+1 {
				t.Errorf("window %d, at %d: input %d starts at %d", context, at, w, start(w))
			}
		}
	}
}
