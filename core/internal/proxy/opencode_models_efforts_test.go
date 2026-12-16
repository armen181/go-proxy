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

// The same model can come from three providers. opencode shows it once, under
// the plain id that GoProxy routes through groups and failover; Open-Design's
// list names no thinking efforts, so those come from the OpenCode Go list.
func TestOpencodeModelsOneEntryPerModel(t *testing.T) {
	serve := func(body string) string {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		return ts.URL
	}
	oc := serve(`{"object":"list","data":[
		{"id":"deepseek-v4.1-flash","object":"model","name":"DeepSeek V4.1 Flash"},
		{"id":"plain-model","object":"model"}]}`)
	od := serve(`{"object":"list","data":[
		{"id":"deepseek-v4.1-flash","object":"model","name":"DeepSeek V4.1 Flash"},
		{"id":"deepseek-v4.1-flash-1214","object":"model","name":"DeepSeek V4.1 Flash 1214"},
		{"id":"deepseek-v4.1-flash-eco","object":"model","name":"DeepSeek V4.1 Flash Eco"},
		{"id":"only-here-0901","object":"model","name":"Only Here 0901"}]}`)
	installLiveFacts(t, config.ProviderOpenCode, literalFacts{"deepseek-v4.1-flash": {Efforts: []string{"low", "high", "max"}}})
	srv := New(Options{
		Client:     upstream.New(oc),
		Command:    upstream.NewCommandClient(""),
		OpenDesign: upstream.NewOpenDesignClient(od+"/v1", "sk-test-od"),
		Live:       config.NewLiveConfig(config.New()).Get,
		Bus:        NewEventBus(),
	})
	byID := map[string]console.Model{}
	names := map[string]string{}
	for _, m := range srv.OpencodeModels(context.Background()) {
		byID[m.ID] = m
		if other, dup := names[m.Name]; dup {
			t.Errorf("%s and %s are both called %q", other, m.ID, m.Name)
		}
		names[m.Name] = m.ID
	}
	ds := byID["deepseek-v4.1-flash"]
	if ds.Name != "DeepSeek V4.1 Flash" || !slices.Equal(ds.Efforts, []string{"low", "high", "max"}) {
		t.Errorf("merged entry = %+v", ds)
	}
	if !slices.Equal(ds.Providers, []string{"OpenCode Go", "Command Code", "Open-Design"}) {
		t.Errorf("providers = %v", ds.Providers)
	}
	for _, gone := range []string{"commandcode/deepseek/deepseek-v4.1-flash", "open-design/deepseek-v4.1-flash", "open-design/deepseek-v4.1-flash-1214"} {
		if _, ok := byID[gone]; ok {
			t.Errorf("%s still listed next to deepseek-v4.1-flash", gone)
		}
		if !slices.Contains(ds.Aliases, gone) {
			t.Errorf("aliases %v lack %s: an older choice of it would be lost", ds.Aliases, gone)
		}
	}
	// The economy tier is another product, and a dated model without a plain
	// twin stays as it is.
	if eco := byID["open-design/deepseek-v4.1-flash-eco"]; eco.Name != "DeepSeek V4.1 Flash Eco" || len(eco.Efforts) != 3 {
		t.Errorf("eco = %+v", eco)
	}
	if _, ok := byID["open-design/only-here-0901"]; !ok {
		t.Error("open-design/only-here-0901 is missing")
	}
	if byID["plain-model"].Name != "plain-model" {
		t.Errorf("plain-model = %+v", byID["plain-model"])
	}
}
