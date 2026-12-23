package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

const modelsTestCommandList = `{"object":"list","data":[
	{"id":"deepseek/deepseek-v4.1-flash","context_length":1048576},{"id":"zai-org/GLM-5.4"},{"id":"typesafe/jev"},{"id":"xiaomi/mimo-v2.6-pro"},{"id":"acme/Brand-New-1"}]}`

// modelsServer has the three providers' recorded lists and one account of
// each: OpenCode Go "oc", Command Code "cc" and Open-Design "od" (turned off).
func modelsServer(t *testing.T) (*Server, *httptest.Server, *store.Store) {
	t.Helper()
	recorded := func(name string) []byte {
		b, err := os.ReadFile("../../testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	serve := func(body []byte) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
		t.Cleanup(s.Close)
		return s.URL
	}
	client := upstream.New(serve(recorded("models_v2.json")))
	client.SetCatalogDir(t.TempDir())
	command := upstream.NewCommandClient(serve([]byte(modelsTestCommandList)))
	command.SetCatalogDir(t.TempDir())
	od := upstream.NewOpenDesignClientWithClient(serve(bytes.Replace(recorded("opendesign_models.json"),
		[]byte(`"data":[`), []byte(`"data":[{"id":"deepseek-v4.1-flash","name":"DeepSeek V4.1 Flash"},`), 1)), "", &http.Client{})
	od.SetCatalogDir(t.TempDir())
	t.Cleanup(func() {
		for _, p := range []config.ProviderKind{config.ProviderOpenCode, config.ProviderCommandCode, config.ProviderOpenDesign} {
			config.SetLiveFacts(p, nil)
			config.SetModelNames(p, nil)
			pricing.SetLiveCatalog(p, nil)
		}
	})
	ctx := context.Background()
	if _, err := client.ModelsForce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := command.ModelsForce(ctx, "sk-test-cc"); err != nil {
		t.Fatal(err)
	}
	if _, err := od.ModelsForce(ctx, "sk-test-od"); err != nil {
		t.Fatal(err)
	}

	cfg := config.New()
	seedTestAdminAuth(t, cfg)
	cfg.Accounts = []config.Account{
		{ID: "oc", Name: "Work", Key: "sk-test-oc", Enabled: true, Provider: config.ProviderOpenCode},
		{ID: "cc", Name: "Goat", Key: "sk-test-cc", Enabled: true, Provider: config.ProviderCommandCode},
		{ID: "od", Name: "Design", Key: "sk-test-od", Provider: config.ProviderOpenDesign},
	}
	live := config.NewLiveConfig(cfg)
	reg := accounts.NewRegistry(client, command)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, nil, 0.98)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := New(Options{Token: testToken, Registry: reg, Router: rtr, Client: client, Command: command, OpenDesign: od,
		Store: st, Bus: proxy.NewEventBus(), Live: live, Version: "test"})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, st
}

func getModels(t *testing.T, ts *httptest.Server, query string) (out modelsReply) {
	t.Helper()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/models"+query, testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/models = %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r modelsReply) model(key string) *modelView {
	for _, f := range r.Families {
		for i := range f.Models {
			if f.Models[i].Key == key {
				return &f.Models[i]
			}
		}
	}
	return nil
}

func TestModelsJoinTheProviders(t *testing.T) {
	_, ts, _ := modelsServer(t)
	r := getModels(t, ts, "")
	m := r.model("deepseekv41flash")
	if m == nil {
		t.Fatal("DeepSeek V4.1 Flash is missing")
	}
	if m.ID != "deepseek-v4.1-flash" || m.Name != "DeepSeek V4.1 Flash" || m.Family != "DeepSeek" || m.Context != 1048576 || m.MaxOutput != 384000 || !m.Vision {
		t.Errorf("model = %+v", m)
	}
	if len(m.Offers) != 3 {
		t.Fatalf("offers = %+v", m.Offers)
	}
	oc, cc, od := m.Offers[0], m.Offers[1], m.Offers[2]
	// The same build everywhere, each under the provider's own id.
	if oc.ID != "opencode-go/deepseek-v4.1-flash" || oc.Build != "1214" || cc.ID != "commandcode/deepseek/deepseek-v4.1-flash" ||
		od.ID != "open-design/deepseek-v4.1-flash-1214" || od.Build != "1214" {
		t.Errorf("ids = %q (%q), %q, %q (%q)", oc.ID, oc.Build, cc.ID, od.ID, od.Build)
	}
	// The prices are the ones requests are billed at.
	want, _ := pricing.SheetFor(config.ProviderOpenCode, "deepseek-v4.1-flash", nil)
	if oc.Price == nil || oc.Price.Input != want.In || oc.Price.PeakOutput != want.PeakOut || want.PeakOut != 1.2 {
		t.Errorf("OpenCode's price = %+v, want %+v", oc.Price, want)
	}
	if cc.MonthlyUSD != 100 || oc.Plans["go"] == 0 || cc.Context != 1048576 || cc.MaxOutput == 64000 || oc.Context != 1000000 {
		t.Errorf("allowances = %v, %v; context %d", cc.MonthlyUSD, oc.Plans, cc.Context)
	}
	if od.PlanShare != 0.42 || od.Usable || od.Why != "your Open-Design account is turned off" || !oc.Usable || oc.Accounts != 1 {
		t.Errorf("Open-Design = %+v", od)
	}
	if m.Next == nil || m.Next.AccountID != "oc" || m.Because == "" {
		t.Errorf("next = %+v, because %q", m.Next, m.Because)
	}
	// Only Command Code has it, so its account serves it.
	if g := r.model("glm54"); g == nil || g.ID != "glm-5.4" || len(g.Offers) != 2 {
		t.Errorf("GLM-5.4 = %+v", g)
	}
	if g := r.model("mimov26pro"); g == nil || g.Next == nil {
		t.Errorf("MiMo = %+v", g)
	}
	if b := r.model("brandnew1"); b == nil || b.ID != "commandcode/acme/Brand-New-1" || b.Next == nil || b.Next.AccountID != "cc" || b.Offers[0].Price != nil {
		t.Errorf("Command Code only = %+v", b)
	}
	if g := r.model("grok47"); g == nil || !slices.Equal(g.Offers[0].Price.Long, []longPrice{{Over: 200000, Input: 4, Output: 12}}) {
		t.Errorf("Grok's price for a long context = %+v", g)
	}
	if k := r.model("kimiodtext"); k == nil || k.ID != "open-design/kimi-od-text" || k.Next == nil || len(k.Offers) != 1 {
		t.Errorf("Open-Design only = %+v", k)
	}
	// What cannot answer a conversation is no model to choose.
	for _, key := range []string{"textembedding3small", "gemini4argon", "jev", "jev114", "geminidecision1", "qwen3embedding8b"} {
		if x := r.model(key); x != nil {
			t.Errorf("%s is listed: %+v", key, x)
		}
	}
	for _, f := range r.Families {
		for _, m := range f.Models {
			if m.Family != f.Name || m.Name == "" || len(m.Offers) == 0 {
				t.Errorf("%s: %+v", f.Name, m)
			}
		}
	}
}

func TestModelsMostUsedFirst(t *testing.T) {
	_, ts, st := modelsServer(t)
	now := time.Now()
	add := func(model string, n int, age time.Duration) {
		for i := range n {
			if err := st.Log.Append(store.RequestRecord{Time: now.Add(-age - time.Duration(i)*time.Second), Model: model, Status: 200, Provider: "opencode"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("kimi-k3", 5, time.Hour)
	add("moonshotai/Kimi-K3", 2, time.Hour) // the same model
	add("glm-5.2", 1, time.Hour)            // no provider lists it
	add("glm-5.3", 4, 2*time.Hour)
	add("glm-5.3-flash", 9, 10*24*time.Hour)
	add("deepseek-v4.1-flash-1214", 6, time.Hour)

	r := getModels(t, ts, "?days=7")
	var order []string
	for _, f := range r.Families[:3] {
		order = append(order, f.Name)
	}
	if r.Days != 7 || !slices.Equal(order, []string{"Kimi", "DeepSeek", "GLM"}) || r.Families[0].Requests != 7 {
		t.Errorf("families = %v, first %+v", order, r.Families[0])
	}
	k := r.model("kimik3")
	if k.Requests != 7 || k.LastUsed == nil || !k.Popular || r.Families[0].Models[0].Key != "kimik3" {
		t.Errorf("Kimi K3 = %+v", k)
	}
	if m := r.model("glm53flash"); m.Requests != 0 {
		t.Errorf("10 days old, but counted: %+v", m)
	}
	r = getModels(t, ts, "")
	if m := r.model("glm53flash"); r.Days != 30 || m.Requests != 9 || r.Families[0].Name != "GLM" || r.Families[0].Models[0].Key != "glm53flash" {
		t.Errorf("30 days: %d, %+v, first %s", r.Days, m, r.Families[0].Name)
	}
	popular := 0
	for _, f := range r.Families {
		for _, m := range f.Models {
			if m.Popular {
				popular++
			}
		}
	}
	if popular < 4 || popular > maxPopular {
		t.Errorf("%d popular models", popular)
	}
	for _, q := range []string{"?days=0", "?days=x", "?days=400"} {
		resp := authReq(t, http.MethodGet, ts.URL+"/api/models"+q, testToken, nil)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s = %d", q, resp.StatusCode)
		}
	}
}

func TestModelsNothingUsedYet(t *testing.T) {
	_, ts, _ := modelsServer(t)
	r := getModels(t, ts, "")
	if r.Families[0].Name != "DeepSeek" || r.Families[1].Name != "GLM" || !r.Families[0].Models[0].Popular {
		t.Errorf("first families = %s, %s", r.Families[0].Name, r.Families[1].Name)
	}
	n := 0
	for _, f := range r.Families {
		for i, m := range f.Models {
			if m.Popular {
				n++
				if i > 0 && !f.Models[i-1].Popular {
					t.Errorf("%s: a popular model after others", f.Name)
				}
			}
		}
	}
	if n != minPopular {
		t.Errorf("%d models are shown first, want %d", n, minPopular)
	}
}

func TestPinModel(t *testing.T) {
	srv, ts, _ := modelsServer(t)
	pin := func(body map[string]any, want int) {
		t.Helper()
		resp := authReq(t, http.MethodPut, ts.URL+"/api/models/pin", testToken, body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("pin %v = %d, want %d", body, resp.StatusCode, want)
		}
	}
	pin(map[string]any{"model": "longcat-2.5", "pinned": true}, 200)
	pin(map[string]any{"model": "opencode-go/longcat-2.5", "pinned": true}, 200) // no double
	pin(map[string]any{"model": "zai-org/GLM-5.4", "pinned": true}, 200)
	if got := srv.opts.Live.Get().Settings.PinnedModels; !slices.Equal(got, []string{"longcat25", "glm54"}) {
		t.Errorf("saved = %v", got)
	}
	r := getModels(t, ts, "")
	if m := r.model("longcat25"); !m.Pinned || !m.Popular {
		t.Errorf("pinned = %+v", m)
	}
	for _, f := range r.Families {
		if f.Name == "GLM" && f.Models[0].Key != "glm54" {
			t.Errorf("the pinned model is not first of its family: %s", f.Models[0].Key)
		}
	}
	pin(map[string]any{"model": "longcat-2.5", "pinned": false}, 200)
	if m := getModels(t, ts, "").model("longcat25"); m.Pinned {
		t.Error("still pinned")
	}
	pin(map[string]any{"model": "nobody-has-this", "pinned": true}, 404)
	pin(map[string]any{"pinned": true}, 400)
}

// The order inside the list, on rows made by hand.
func TestModelOrder(t *testing.T) {
	list := []modelView{
		{Key: "a1", Name: "A 1", Family: "A", Requests: 3},
		{Key: "a2", Name: "A 2", Family: "A"},
		{Key: "a3", Name: "A 3", Family: "A", Requests: 1, Pinned: true},
		{Key: "b1", Name: "B 1", Family: "B", Requests: 9},
	}
	for i := range 15 { // more used models than are shown first
		list = append(list, modelView{Key: "c" + string(rune('a'+i)), Name: "C", Family: "C", Requests: 1})
	}
	list = append(list, modelView{Key: "cz", Name: "C 9", Family: "C", Requests: 0, Pinned: true})
	markPopular(list)
	fams := families(list)
	var got []string
	for _, f := range fams[:3] {
		got = append(got, f.Name)
	}
	if !slices.Equal(got, []string{"C", "B", "A"}) {
		t.Errorf("families = %v", got)
	}
	if a := fams[2].Models; a[0].Key != "a3" || a[1].Key != "a1" || a[2].Key != "a2" || a[2].Popular {
		t.Errorf("family A = %+v", a)
	}
	if fams[0].Models[0].Key != "cz" || !fams[0].Models[0].Popular {
		t.Errorf("the pinned model = %+v", fams[0].Models[0])
	}
	for i := 1; i < len(fams[0].Models); i++ {
		if fams[0].Models[i].Popular && !fams[0].Models[i-1].Popular {
			t.Error("a popular model after others")
		}
	}
	// A family that nobody used, with a popular filler that is not the first by name.
	fams = families([]modelView{{Key: "g1", Name: "GLM 9", Family: "GLM"}, {Key: "g2", Name: "GLM 1", Family: "GLM", Popular: true}, {Key: "z", Name: "Aa", Family: "Aa"}})
	if fams[0].Name != "GLM" || fams[0].Models[0].Key != "g2" {
		t.Errorf("unused families = %+v", fams)
	}
}

func TestCheapestOffer(t *testing.T) {
	offer := func(in float64, usable bool) modelOffer {
		return modelOffer{Usable: usable, Price: &modelPrice{Input: in, Output: in}}
	}
	for _, tc := range []struct {
		offers []modelOffer
		want   []bool
	}{
		{[]modelOffer{offer(2, true), offer(1, true)}, []bool{false, true}},
		{[]modelOffer{offer(2, true), offer(1, false), offer(3, true)}, []bool{true, false, false}},
		{[]modelOffer{offer(1, true), offer(1, true)}, []bool{false, false}}, // the same everywhere
		{[]modelOffer{offer(1, true), offer(1, true), offer(2, true)}, []bool{true, true, false}},
		{[]modelOffer{offer(1, true)}, []bool{false}},
		{[]modelOffer{{Usable: true}, offer(1, true), offer(2, true)}, []bool{false, true, false}},
	} {
		markCheapest(tc.offers)
		for i, o := range tc.offers {
			if o.Cheapest != tc.want[i] {
				t.Errorf("%+v: cheapest %d = %v", tc.offers, i, o.Cheapest)
			}
		}
	}
}

func TestModelsShownInOpencode(t *testing.T) {
	srv, ts, _ := modelsServer(t)
	if m := getModels(t, ts, "").model("kimik3"); !m.InOpencode || !slices.Equal(m.OpencodeIDs, []string{"kimi-k3"}) {
		t.Errorf("nothing chosen yet: %+v", m)
	}
	if _, err := srv.opts.Live.Update(func(c *config.Config) error {
		c.Settings.Opencode.ModelsSet = true
		c.Settings.Opencode.Models = []string{"open-design/deepseek-v4.1-flash-1214"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := getModels(t, ts, "")
	if r.model("kimik3").InOpencode || !r.model("deepseekv41flash").InOpencode {
		t.Error("the choice for opencode is not shown")
	}
}

func TestModelFamily(t *testing.T) {
	for id, want := range map[string]string{
		"deepseek-v4.1-flash": "DeepSeek", "zai-org/GLM-5.4": "GLM", "kimi-k3": "Kimi", "qwen3.8-max": "Qwen", "gpt-5.6-luna": "GPT",
		"claude-haiku-5-5": "Claude", "gemini-3.7-flash": "Gemini", "hy4-flash": "Hunyuan", "minimax-m3": "MiniMax", "mimo-v2.6-pro": "MiMo",
		"muse-ember-1.1-free": "Muse", "step-5": "Step", "acme/zebra-1": "Zebra", "grok-4.7": "Grok", "iceman-contributor-free": "Iceman",
	} {
		if got := modelFamily(id); got != want {
			t.Errorf("family of %s = %s, want %s", id, got, want)
		}
	}
}
