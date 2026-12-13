package config

import "testing"

// TestModelFacts pins the shared context/vision facts the admin/UI expose.
func TestModelFacts(t *testing.T) {
	contexts := map[string]int{
		"deepseek/deepseek-v4-flash":      1000000,
		"opencode-go/deepseek-v4.1-flash": 1000000,
		"deepseek-v4-flash":               1000000,
		"glm-5.3":                         1000000,
		"gpt-5.6-luna":                    1000000,
		"grok-4.5":                        500000,
		"unknown-model":                   0,
	}
	for model, want := range contexts {
		if got := ContextWindowFor(model); got != want {
			t.Errorf("ContextWindowFor(%q) = %d, want %d", model, got, want)
		}
	}
	vision := map[string]bool{
		"deepseek/deepseek-v4.1-flash": true,
		"deepseek-v4-flash-vision-exp": true,
		"muse-spark-1.2-contributor":   true,
		"deepseek-v4-flash":            false,
		"glm-5.2":                      false,
	}
	for model, want := range vision {
		if got := ModelVision(model); got != want {
			t.Errorf("ModelVision(%q) = %v, want %v", model, got, want)
		}
	}
}
