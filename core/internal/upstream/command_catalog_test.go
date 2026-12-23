package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
)

// commandListFake serves Command Code's model list and counts what is asked.
// Any request to /alpha/generate is a real, paid one.
type commandListFake struct {
	mu       sync.Mutex
	body     string
	status   int
	lists    int
	generate []string // the model of every /alpha/generate request
}

func (f *commandListFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/alpha/generate" {
		var gb struct {
			Params struct {
				Model string `json:"model"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&gb)
		f.generate = append(f.generate, gb.Params.Model)
		_, _ = w.Write([]byte(`{"type":"start"}` + "\n" + `{"type":"finish","finishReason":"end_turn"}` + "\n"))
		return
	}
	f.lists++
	if f.status != 0 {
		w.WriteHeader(f.status)
	}
	_, _ = w.Write([]byte(f.body))
}

const commandListBody = `{"object":"list","data":[
	{"id":"deepseek/deepseek-v4.1-flash","supported_endpoints":["/v1/chat/completions"]},
	{"id":"zai-org/GLM-5.4","name":"zai glm 5.4","context_length":1000000,"supported_endpoints":["/v1/chat/completions"]},
	{"id":"acme/brand-new-1","name":"Brand New 1","context_length":123000},
	{"id":"typesafe/jev"},
	{"id":"acme/decider-9","supported_endpoints":["/v1/systemone"]}]}`

func newCommandList(t *testing.T) (*commandListFake, *CommandClient) {
	t.Helper()
	f := &commandListFake{body: commandListBody}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		config.SetLiveFacts(config.ProviderCommandCode, nil)
		pricing.SetLiveCatalog(config.ProviderCommandCode, nil)
	})
	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	c.SetCatalogDir(t.TempDir())
	return f, c
}

func commandEntry(c *CommandClient, slug string) *CommandCatalogEntry {
	for _, e := range c.CommandCatalog() {
		if e.Slug == slug {
			return &e
		}
	}
	return nil
}

// Command Code's own list says what the account can use, and costs nothing.
// The published plan table adds the prices.
func TestCommandCatalogIsTheLiveList(t *testing.T) {
	f, c := newCommandList(t)
	if commandEntry(c, "tencent/hy3") == nil {
		t.Fatal("no list yet: the known models are missing")
	}
	if commandEntry(c, "xiaomi/mimo-v2.5") != nil {
		t.Error("no list yet: a model that left the plan is offered")
	}
	if e := commandEntry(c, "glm-5.4"); e != nil {
		t.Fatalf("no list yet: %+v is offered under an id nobody confirmed", e)
	}
	models, err := c.ModelsForce(context.Background(), "sk-test-a")
	if err != nil || len(models) != 5 {
		t.Fatalf("ModelsForce = %d models, %v", len(models), err)
	}
	if len(f.generate) != 0 {
		t.Fatalf("%d paid requests to read a list", len(f.generate))
	}
	if e := commandEntry(c, "tencent/hy3"); e != nil {
		t.Error("a model the account's list does not have is still offered")
	}
	if e := commandEntry(c, "zai-org/GLM-5.4"); e == nil || e.Name != "GLM-5.4" || e.Input != 1.40 || e.Output != 4.40 || e.Monthly != 15 || e.ContextWindow != 1000000 {
		t.Errorf("GLM-5.4 = %+v", e)
	}
	if e := commandEntry(c, "deepseek/deepseek-v4.1-flash"); e == nil || e.Monthly != 100 || e.PeakInput != 0.30 || !e.Vision || e.ContextWindow != 1000000 {
		t.Errorf("V4.1 Flash = %+v", e)
	}
	if e := commandEntry(c, "acme/brand-new-1"); e == nil || e.Name != "Brand New 1" || e.ContextWindow != 123000 || e.Input != 0 || !e.Unpriced {
		t.Errorf("a model without a published price = %+v", e)
	}
	for _, id := range []string{"typesafe/jev", "acme/decider-9"} { // by the table, by the list
		if e := commandEntry(c, id); e != nil {
			t.Errorf("a decision model cannot answer a chat, but is offered: %+v", e)
		}
		if !config.FactsFor(config.ProviderCommandCode, id).Unsupported {
			t.Errorf("%s is not marked as unsupported", id)
		}
	}
	if p, ok := pricing.SheetFor(config.ProviderCommandCode, "zai/glm-5.2", nil); !ok || p.In != 1.40 {
		t.Errorf("a request to zai/glm-5.2 is billed at %+v, %v", p, ok)
	}
	for in, want := range map[string]string{"glm-5.4": "zai-org/GLM-5.4", "brand-new-1": "acme/brand-new-1", "hy3": "tencent/hy3"} {
		if got := c.MapModelToSlug(in); got != want {
			t.Errorf("MapModelToSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// A failed or empty answer never takes the list away, and a restart starts
// with the last good one.
func TestCommandCatalogKeepsTheLastList(t *testing.T) {
	f, c := newCommandList(t)
	dir := t.TempDir()
	c.SetCatalogDir(dir)
	if _, err := c.ModelsForce(context.Background(), "sk-test-a"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		status int
		body   string
	}{{http.StatusBadGateway, "down"}, {http.StatusForbidden, `{"error":{"type":"upgrade_required"}}`}, {0, `{"data":[]}`}, {0, `not json`}} {
		f.status, f.body = bad.status, bad.body
		if _, err := c.ModelsForce(context.Background(), "sk-test-a"); err == nil {
			t.Errorf("%+v: no error", bad)
		}
		if commandEntry(c, "zai-org/GLM-5.4") == nil {
			t.Fatalf("%+v: the list is gone", bad)
		}
	}
	again := NewCommandClientWithClient("http://127.0.0.1:1", &http.Client{})
	again.SetCatalogDir(dir)
	if commandEntry(again, "zai-org/GLM-5.4") == nil {
		t.Error("the list is not kept over a restart")
	}
}

// Every key is asked itself: an account without API access does not hide the
// list of one that has it.
func TestRefreshCatalogTriesEveryKey(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer sk-test-goat" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(commandListBody))
	}))
	defer srv.Close()
	t.Cleanup(func() { config.SetLiveFacts(config.ProviderCommandCode, nil) })
	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	if err := c.RefreshCatalog(context.Background(), []string{"sk-test-go", "sk-test-goat", "sk-test-other"}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 2 || commandEntry(c, "zai-org/GLM-5.4") == nil {
		t.Errorf("asked %v", asked)
	}
	if !c.CatalogFresh() {
		t.Error("the list was just read but is not fresh")
	}
	if err := c.RefreshCatalog(context.Background(), nil); err == nil {
		t.Error("no key: no error")
	}
}

// Testing an account sends one tiny request, not one per model.
func TestCommandPingSendsOneRequest(t *testing.T) {
	f, c := newCommandList(t)
	if err := c.Ping(context.Background(), "sk-test-a"); err != nil || len(f.generate) != 1 {
		t.Fatalf("Ping: %v after %d requests", err, len(f.generate))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer srv.Close()
	if err := NewCommandClientWithClient(srv.URL, &http.Client{}).Ping(context.Background(), "sk-test-a"); err == nil {
		t.Error("a gateway that is down passes the test")
	}
	torn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"type":"start"}` + "\n")) }))
	defer torn.Close()
	if err := NewCommandClientWithClient(torn.URL, &http.Client{}).Ping(context.Background(), "sk-test-a"); err == nil {
		t.Error("an answer that breaks off passes the test")
	}
}

// What a request costs comes from the published plan table, whatever id the
// client used.
func TestCommandPrices(t *testing.T) {
	at := time.Date(2026, 12, 23, 2, 0, 0, 0, time.UTC) // Wednesday, peak
	price := CommandPrices()
	for _, tc := range []struct {
		model           string
		in, out, factor float64
	}{
		{"zai/glm-5.2", 1.40, 4.40, 1}, {"xai/grok-4.6", 2, 6, 1}, {"zai-org/GLM-5.4", 1.40, 4.40, 1},
		{"moonshotai/kimi-k2.5", 0.60, 3, 1}, {"mimo-v2.5", 0.14, 0.28, 1}, // no longer on the page: for old requests
		{"deepseek/deepseek-v4.1-flash", 0.15, 0.60, 0},    // 0: the usual peak rule
		{"deepseek/deepseek-v4-flash-fast", 0.28, 0.56, 1}, // no peak price published
		{"crux-alpha-free", 0, 0, 1},
	} {
		p, ok := price(tc.model, 1000, at)
		if !ok || p.Input.Price != tc.in || p.Output.Price != tc.out || p.Factor != tc.factor {
			t.Errorf("%s = %+v, %v", tc.model, p, ok)
		}
	}
	if _, ok := price("acme/brand-new-1", 1000, at); ok {
		t.Error("a price for a model that is not in the table")
	}
}

// The check of an account's plan reads the same list, so it is not read twice.
func TestCheckEntitlementCapturesCatalog(t *testing.T) {
	body := `{"object":"list","data":[{"id":"deepseek/deepseek-v4-flash","owned_by":"commandcode"},{"id":"zai/glm-5.2"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	if _, known := c.CheckEntitlement(context.Background(), "sk-test-cat"); !known {
		t.Fatal("entitlement not known")
	}
	if commandEntry(c, "tencent/hy3") != nil || commandEntry(c, "zai/glm-5.2") == nil {
		t.Fatal("the list of the check is not used")
	}
}
