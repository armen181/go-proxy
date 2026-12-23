package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// A save that leaves globalVpn.country out (the on/off switch) keeps it; an
// explicit "" goes back to NordVPN's recommendation.
func TestSettingsPatchKeepsVPNCountry(t *testing.T) {
	cur := config.DefaultSettings()
	cur.GlobalVPN = &config.GlobalVPNConfig{Enabled: true, AuthUser: "u", AuthPass: "p", Country: "DE"}
	next, _, err := applySettingsPatch(cur, parsePatch(t, `{"globalVpn":{"enabled":false,"authUser":"u"}}`))
	if err != nil || next.GlobalVPN.Country != "DE" || next.GlobalVPN.Enabled {
		t.Fatalf("without country: %+v, %v", next.GlobalVPN, err)
	}
	next, _, err = applySettingsPatch(cur, parsePatch(t, `{"globalVpn":{"enabled":true,"authUser":"u","country":"US"}}`))
	if err != nil || next.GlobalVPN.Country != "US" {
		t.Fatalf("country US: %+v, %v", next.GlobalVPN, err)
	}
	next, _, err = applySettingsPatch(cur, parsePatch(t, `{"globalVpn":{"enabled":true,"authUser":"u","country":""}}`))
	if err != nil || next.GlobalVPN.Country != "" {
		t.Fatalf("country cleared: %+v, %v", next.GlobalVPN, err)
	}
}

// GET /api/vpn/countries lists NordVPN's countries; the state shows the
// chosen one.
func TestVPNCountriesAndState(t *testing.T) {
	old := vpn.NordCountriesFunc
	t.Cleanup(func() { vpn.NordCountriesFunc = old })
	fail := false
	vpn.NordCountriesFunc = func(context.Context) ([]vpn.NordCountry, error) {
		if fail {
			return nil, errors.New("nord api 503")
		}
		return []vpn.NordCountry{{ID: 81, Code: "DE", Name: "Germany", Servers: 281}}, nil
	}
	srv, _, _, _, _, _ := buildAdmin(t)
	if _, err := srv.opts.Live.Update(func(c *config.Config) error {
		c.Settings.GlobalVPN = &config.GlobalVPNConfig{AuthUser: "u", AuthPass: "p", Country: "DE"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodGet, ts.URL+"/api/vpn/countries", testToken, nil)
	body := bodyOf(t, resp)
	var out struct {
		Countries []map[string]any `json:"countries"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || len(out.Countries) != 1 ||
		out.Countries[0]["code"] != "DE" || out.Countries[0]["name"] != "Germany" || out.Countries[0]["servers"] != float64(281) {
		t.Fatalf("countries = %d %s", resp.StatusCode, body)
	}
	if _, ok := out.Countries[0]["ID"]; ok {
		t.Fatal("NordVPN's internal id is shown")
	}
	if resp := authReq(t, http.MethodGet, ts.URL+"/api/vpn/countries", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a token = %d", resp.StatusCode)
	}
	fail = true
	if resp := authReq(t, http.MethodGet, ts.URL+"/api/vpn/countries", testToken, nil); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("NordVPN down = %d, want 502", resp.StatusCode)
	}

	resp = authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	var st struct {
		Settings struct {
			GlobalVPN map[string]any `json:"globalVpn"`
		} `json:"settings"`
	}
	if err := json.Unmarshal([]byte(bodyOf(t, resp)), &st); err != nil || st.Settings.GlobalVPN["country"] != "DE" {
		t.Fatalf("state globalVpn = %v, %v", st.Settings.GlobalVPN, err)
	}
}

// The Global VPN card has the exit country list, loaded from
// /api/vpn/countries and saved as globalVpn.country.
func TestWebUIVPNCountryMarkers(t *testing.T) {
	_, ts := buildWebUITestServer(t)
	_, js := webUIReq(t, ts, http.MethodGet, "/app.js", nil, "")
	for _, m := range []string{
		"set-globalvpn-country",
		"Exit country",
		"Any (NordVPN recommends)",
		"'/api/vpn/countries'",
		"country: value",
		"country: country ? country.value",
		"exit in ",
	} {
		if !strings.Contains(js, m) {
			t.Errorf("app.js lacks %q", m)
		}
	}
}
