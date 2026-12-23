package proxy

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Every provider gets the model under its own name, whatever name the client
// used, and in particular when the request moves on to another provider.
func TestWireModelIsTheProvidersOwnName(t *testing.T) {
	names := func(p config.ProviderKind, list ...config.ModelName) {
		config.SetModelNames(p, list)
		t.Cleanup(func() { config.SetModelNames(p, nil) })
	}
	modelOf := func(p config.ProviderKind, model string) string {
		t.Helper()
		env, err := parseEnvelope(backendFor(p).WireBody([]byte(`{"model":"` + model + `","seed":12345678901234567}`)))
		if err != nil {
			t.Fatal(err)
		}
		return env.Model
	}
	check := func(p config.ProviderKind, model, want string) {
		t.Helper()
		if got := modelOf(p, model); got != want {
			t.Errorf("%s gets %q for %q, want %q", p, got, model, want)
		}
	}
	oc, od := config.ProviderOpenCode, config.ProviderOpenDesign
	// No list yet: the bare name, and the build known to replace the plain id.
	check(oc, "deepseek/deepseek-v4.1-flash", "deepseek-v4.1-flash")
	check(oc, "deepseek-v4.1-flash-1214", "deepseek-v4.1-flash-1214")
	check(od, "zai/glm-5.2", "glm-5.2")
	check(od, "deepseek/deepseek-v4.1-flash", "deepseek-v4.1-flash-1214")

	names(oc, config.ModelName{ID: "deepseek-v4.1-flash", Canonical: "deepseek/deepseek-v4.1-flash-1214"}, config.ModelName{ID: "glm-5.2"})
	names(od, config.ModelName{ID: "deepseek-v4.1-flash"}, config.ModelName{ID: "deepseek-v4.1-flash-1214"}, config.ModelName{ID: "GLM-5.2"})
	check(oc, "deepseek-v4.1-flash-1214", "deepseek-v4.1-flash")
	check(oc, "open-design/deepseek-v4.1-flash-1214", "deepseek-v4.1-flash")
	check(oc, "not-listed", "not-listed")
	check(od, "zai/glm-5.2", "GLM-5.2")
	check(od, "deepseek-v4.1-flash", "deepseek-v4.1-flash-1214")
	// The provider no longer has that build: its plain id is all there is.
	names(od, config.ModelName{ID: "deepseek-v4.1-flash"})
	check(od, "deepseek-v4.1-flash", "deepseek-v4.1-flash")
	check(od, "deepseek-v4.1-flash-1214", "deepseek-v4.1-flash")

	cmd := upstream.NewCommandClient("")
	for in, want := range map[string]string{
		"deepseek-v4.1-flash-1214": "deepseek/deepseek-v4.1-flash", "glm-5.2": "zai/glm-5.2", "unknown-9": "unknown-9",
	} {
		body := mapModelToCommandSlug(cmd, []byte(`{"model":"`+in+`","seed":12345678901234567}`))
		env, err := parseEnvelope(body)
		if err != nil || env.Model != want || string(env.fields["seed"]) != "12345678901234567" {
			t.Errorf("Command Code gets %s for %q (%v)", body, in, err)
		}
	}
}
