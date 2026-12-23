package admin

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The two choices of the Routing page: the account order counts exactly, and
// what happens when the accounts of an exception are out.
func TestRoutingOptions(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	incoming := config.New()
	for _, id := range []string{"oc1", "oc2", "oc3"} {
		incoming.Accounts = append(incoming.Accounts, config.Account{ID: id, Name: id, Key: "sk-test-" + id, Enabled: true, Provider: config.ProviderOpenCode})
	}
	incoming.Settings.ExactAccountOrder = true
	incoming.Routing = []config.RoutingRule{{Model: "m", Chain: []string{"oc3", "oc2"}, UseOthers: true}}
	call := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		resp := authReq(t, method, ts.URL+path, testToken, body)
		if resp.StatusCode != want {
			t.Fatalf("%s %s = %d, want %d", method, path, resp.StatusCode, want)
		}
		return decodeBody(t, resp)
	}
	because := func() string {
		s, _ := call(http.MethodGet, "/api/routing/preview?model=other", nil, 200)["because"].(string)
		return s
	}
	call(http.MethodPost, "/api/import/config", incoming, 200)
	if got := because(); got != "it is the first account in your order that can serve" {
		t.Errorf("after the import: %q", got)
	}
	call(http.MethodPut, "/api/settings", map[string]any{"exactAccountOrder": false}, 200)
	if got := because(); got == "it is the first account in your order that can serve" {
		t.Errorf("after it was turned off: %q", got)
	}
	call(http.MethodPut, "/api/settings", map[string]any{"exactAccountOrder": true}, 200)
	if st := call(http.MethodGet, "/api/settings", nil, 200); st["exactAccountOrder"] != true || because() != "it is the first account in your order that can serve" {
		t.Errorf("turned on: %v, %q", st["exactAccountOrder"], because())
	}

	// The Routing page reads both choices from the state.
	inState := func() map[string]any {
		return call(http.MethodGet, "/api/state", nil, 200)["settings"].(map[string]any)
	}
	if st := inState(); st["exactAccountOrder"] != true || st["crossProviderFailover"] != true {
		t.Errorf("state = %v, %v, want both true", st["exactAccountOrder"], st["crossProviderFailover"])
	}
	call(http.MethodPut, "/api/settings", map[string]any{"crossProviderFailover": false}, 200)
	if st := inState(); st["crossProviderFailover"] != false {
		t.Error("the state does not show that other providers may not help out")
	}

	order := func() []string { return srv.opts.Router.Candidates("m") }
	if want := []string{"oc3", "oc2", "oc1"}; !slices.Equal(order(), want) {
		t.Errorf("order = %v, want %v", order(), want)
	}
	// A client that does not know the choice (an older phone app) sends the
	// rules back without it: the choice stays.
	old := []map[string]any{{"model": "m", "chain": []string{"oc3", "oc2"}}}
	call(http.MethodPut, "/api/routing", map[string]any{"rules": old, "preferred": "oc1"}, 200)
	if len(order()) != 3 {
		t.Errorf("the choice was lost: %v", order())
	}
	old[0]["useOthers"] = false
	call(http.MethodPut, "/api/routing", map[string]any{"rules": old}, 200)
	if len(order()) != 2 {
		t.Errorf("the choice was not changed: %v", order())
	}
	// Nothing is changed when a part of the request is wrong.
	resp := authReq(t, http.MethodPut, ts.URL+"/api/routing", testToken, map[string]any{"rules": []any{}, "preferred": "nobody"})
	if b, _ := decodeBody(t, resp)["error"].(string); resp.StatusCode != 400 || !strings.Contains(b, "preferred account not found") || len(srv.opts.Live.Get().Routing) != 1 {
		t.Errorf("wrong preferred account: %d %s, rules %v", resp.StatusCode, b, srv.opts.Live.Get().Routing)
	}
	// The preview has every account with a reason.
	p := call(http.MethodGet, "/api/routing/preview?model=m", nil, 200)
	if accts, _ := p["accounts"].([]any); len(accts) != 3 || accts[2].(map[string]any)["because"] != "not in your exception for m" {
		t.Errorf("preview = %v", p["accounts"])
	}
}
