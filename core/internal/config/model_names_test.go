package config

import "testing"

func TestModelIDOn(t *testing.T) {
	t.Cleanup(func() {
		SetModelNames(ProviderOpenCode, nil)
		SetModelNames(ProviderCommandCode, nil)
		SetModelNames(ProviderOpenDesign, nil)
	})
	SetModelNames(ProviderOpenCode, []ModelName{
		{ID: "deepseek-v4.1-flash", Canonical: "deepseek/deepseek-v4.1-flash-1214"},
		{ID: "glm-5.2", Canonical: "zai/glm-5.2"},
		{ID: "kimi-k2-0905"}, {ID: "kimi-k2-1105"}, {ID: "qwen3-2507"},
		{ID: "glm-latest", Canonical: "zai/glm-5.9"}, {ID: "r1"}, {ID: "r1-0528"},
	})
	SetModelNames(ProviderCommandCode, []ModelName{{ID: "deepseek/deepseek-v4.1-flash"}, {ID: "zai-org/GLM-5.4"}})
	for _, tc := range []struct {
		p              ProviderKind
		model, id      string
		has, knownList bool
	}{
		{ProviderOpenCode, "glm-5.2", "glm-5.2", true, true},
		{ProviderOpenCode, "opencode-go/glm-5.2", "glm-5.2", true, true},
		{ProviderOpenCode, "zai-org/GLM-5.2", "glm-5.2", true, true},
		// The provider says which build its plain id is.
		{ProviderOpenCode, "deepseek-v4.1-flash-1214", "deepseek-v4.1-flash", true, true},
		{ProviderOpenCode, "deepseek-v4.1-flash", "deepseek-v4.1-flash", true, true},
		// Another build of the same model is better than none: the newest.
		{ProviderOpenCode, "kimi-k2", "kimi-k2-1105", true, true},
		{ProviderOpenCode, "kimi-k2-0905", "kimi-k2-0905", true, true},
		{ProviderOpenCode, "glm-5.9", "glm-latest", true, true},
		{ProviderOpenCode, "r1-1101", "r1", true, true}, // the plain id is the current build
		{ProviderCommandCode, "deepseek-v4.1-flash-1214", "deepseek/deepseek-v4.1-flash", true, true},
		{ProviderCommandCode, "glm-5.4", "zai-org/GLM-5.4", true, true},
		// 2507 is no month and day, so it is part of the name.
		{ProviderOpenCode, "qwen3", "", false, true},
		{ProviderOpenCode, "glm-5.4", "", false, true},
		{ProviderOpenCode, "glm-5.2-air", "", false, true},
		{ProviderOpenCode, "", "", false, true},
		// The list was not read: nothing is known.
		{ProviderOpenDesign, "glm-5.2", "", false, false},
	} {
		if id, has, known := ModelIDOn(tc.p, tc.model); id != tc.id || has != tc.has || known != tc.knownList {
			t.Errorf("ModelIDOn(%s, %q) = %q, %v, %v; want %q, %v, %v", tc.p, tc.model, id, has, known, tc.id, tc.has, tc.knownList)
		}
	}
}

func TestPlainModelName(t *testing.T) {
	for in, want := range map[string]string{
		"deepseek-v4.1-flash-1214": "deepseek-v4.1-flash", "glm-5.2": "glm-5.2", "qwen3-2507": "qwen3-2507", "m-1300": "m-1300", "m-0132": "m-0132",
	} {
		if got := PlainModelName(in); got != want {
			t.Errorf("PlainModelName(%q) = %q, want %q", in, got, want)
		}
	}
}
