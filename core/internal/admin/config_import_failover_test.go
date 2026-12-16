package admin

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// M5: importing a config that turns crossProviderFailover off must apply to
// the live router immediately (no restart), and turning it back on must too.
func TestConfigImportAppliesCrossProviderFailover(t *testing.T) {
	srv, _ := buildAdminWithUsers(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	accts := []config.Account{
		{ID: "cc1", Name: "cc1", Key: "sk-cc-111111", Enabled: true, Provider: config.ProviderCommandCode},
		{ID: "oc1", Name: "oc1", Key: "sk-oc-222222", Enabled: true, Provider: config.ProviderOpenCode},
	}
	const pinned = "commandcode/deepseek/deepseek-v4-flash"
	hasFallback := func() bool {
		return slices.Contains(srv.opts.Router.Candidates(pinned), "oc1")
	}

	off := false
	incoming := config.New()
	incoming.Accounts = accts
	incoming.Settings.CrossProviderFailover = &off
	if resp := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, incoming); resp.StatusCode != http.StatusOK {
		t.Fatalf("import (off) status = %d", resp.StatusCode)
	}
	if hasFallback() {
		t.Fatal("crossProviderFailover=false imported, but the router still offers the other provider")
	}

	on := true
	incoming.Settings.CrossProviderFailover = &on
	if resp := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, incoming); resp.StatusCode != http.StatusOK {
		t.Fatalf("import (on) status = %d", resp.StatusCode)
	}
	if !hasFallback() {
		t.Fatal("crossProviderFailover=true imported, but the router does not offer the other provider")
	}
}
