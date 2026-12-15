package admin

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Item 13: the throwaway provider-probe spike is gone. The old route answered
// an Open-Design account with its "provider check is only available" 400;
// after removal the route no longer runs the probe at all.
func TestProviderProbeSpikeRouteRemoved(t *testing.T) {
	var hits int32
	link := fakeODCatalog(t, &hits)
	ts := buildODModelsAdmin(t, link, []config.Account{
		{ID: "od1", Name: "AMR", Key: odSecretKey, Enabled: true, Provider: config.ProviderOpenDesign},
	})
	resp := authReq(t, http.MethodGet, ts.URL+"/api/accounts/od1/provider-probe", testToken, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), "provider check") {
		t.Fatalf("provider-probe spike route still answers: status=%d body=%s", resp.StatusCode, body)
	}
}
