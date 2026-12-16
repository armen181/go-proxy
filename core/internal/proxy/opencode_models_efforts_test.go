package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Open-Design's list does not name the thinking efforts of a model, so they
// come from the same model in the OpenCode Go list: without them opencode
// offers no "max" for the Open-Design models. And the same model can come
// from three places, so the names say which.
func TestOpencodeModelsOpenDesignEffortsAndNames(t *testing.T) {
	serve := func(body string) string {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return ts.URL
	}
	oc := serve(`{"object":"list","data":[
		{"id":"deepseek-v4.1-flash","object":"model","name":"DeepSeek V4.1 Flash","type":"chat","capabilities":{"tools":{"supported":true},"reasoning":{"supported":true,"effort":["low","high","max"]}}},
		{"id":"plain-model","object":"model"}]}`)
	od := serve(`{"object":"list","data":[
		{"id":"deepseek-v4.1-flash","object":"model","name":"DeepSeek V4.1 Flash"},
		{"id":"deepseek-v4.1-flash-1214","object":"model","name":"DeepSeek V4.1 Flash 1214"},
		{"id":"deepseek-v4.1-flash-eco","object":"model","name":"DeepSeek V4.1 Flash Eco"},
		{"id":"glm-5.3-flash","object":"model","name":"GLM-5.3 Flash"},
		{"id":"no-such-model","object":"model"}]}`)
	// What the live OpenCode Go catalog reports (it hands its facts over when
	// it is loaded; here they are set directly).
	installLiveFacts(t, config.ProviderOpenCode, literalFacts{"deepseek-v4.1-flash": {Efforts: []string{"low", "high", "max"}}})
	srv := New(Options{
		Client:     upstream.New(oc),
		Command:    upstream.NewCommandClient(""),
		OpenDesign: upstream.NewOpenDesignClient(od+"/v1", "sk-test-od"),
		Live:       config.NewLiveConfig(config.New()).Get,
		Bus:        NewEventBus(),
	})
	byID := map[string]console.Model{}
	for _, m := range srv.OpencodeModels(context.Background()) {
		byID[m.ID] = m
	}
	want := []string{"low", "high", "max"}
	for _, id := range []string{"deepseek-v4.1-flash", "open-design/deepseek-v4.1-flash", "open-design/deepseek-v4.1-flash-1214", "open-design/deepseek-v4.1-flash-eco", "open-design/glm-5.3-flash"} {
		if got := byID[id].Efforts; !slices.Equal(got, want) {
			t.Errorf("%s efforts = %v, want %v", id, got, want)
		}
	}
	if got := byID["open-design/no-such-model"].Efforts; len(got) != 0 {
		t.Errorf("unknown model got efforts %v", got)
	}
	for id, name := range map[string]string{
		"deepseek-v4.1-flash":                      "DeepSeek V4.1 Flash",
		"plain-model":                              "plain-model",
		"open-design/deepseek-v4.1-flash-1214":     "DeepSeek V4.1 Flash 1214 · Open-Design",
		"commandcode/deepseek/deepseek-v4.1-flash": "DeepSeek V4.1 Flash · Command Code",
	} {
		if got := byID[id].Name; got != name {
			t.Errorf("%s name = %q, want %q", id, got, name)
		}
	}
}
