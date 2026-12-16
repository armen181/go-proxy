package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

func TestAccountVPNPUTAndRedaction(t *testing.T) {
	srv, reg, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Seed account with VPN via registry direct (simulates stored config with secrets).
	ovpn := "client\nremote 1.2.3.4 1194\n"
	authUser := "user1"
	authPass := "pass1"
	vpnCfg := &config.AccountVPNConfig{Enabled: true, OVPN: ovpn, AuthUser: authUser, AuthPass: authPass}
	vp := vpnCfg
	vpp := &vp
	if _, err := reg.Update("a1", accounts.UpdatePatch{VPN: vpp}); err != nil {
		t.Fatalf("seed VPN Update: %v", err)
	}

	// GET /api/accounts/{id} must not leak OVPN
	resp := authReq(t, http.MethodGet, ts.URL+"/api/accounts/a1", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET account = %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(body, "1.2.3.4") || strings.Contains(body, authPass) {
		t.Fatalf("GET account leaked VPN secrets: %s", body)
	}
	var view AccountView
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	if view.VPN == nil || !view.VPN.Enabled || !view.VPN.OVPNSet {
		t.Fatalf("GET account VPN view missing/incorrect: %+v", view.VPN)
	}

	// PUT with redacted (empty ovpn/auth) must preserve stored secrets.
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/accounts", testToken, map[string]any{
		"id":  "a1",
		"vpn": map[string]any{"enabled": true, "ovpn": "", "authUser": "", "authPass": ""},
	})
	body2 := bodyOf(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("PUT account redacted = %d: %s", resp2.StatusCode, body2)
	}
	// Underlying registry must still have OVPN.
	acct, _ := reg.Get("a1")
	if acct.VPN == nil || acct.VPN.OVPN != ovpn || acct.VPN.AuthPass != authPass {
		t.Fatalf("PUT redacted merge lost secrets: %+v", acct.VPN)
	}

	// PUT with new ovpn must replace
	newOVPN := "client\nremote 5.6.7.8 1194\n"
	resp3 := authReq(t, http.MethodPut, ts.URL+"/api/accounts", testToken, map[string]any{
		"id":  "a1",
		"vpn": map[string]any{"enabled": true, "ovpn": newOVPN, "authUser": "u2", "authPass": "p2"},
	})
	body3 := bodyOf(t, resp3)
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("PUT account new ovpn = %d: %s", resp3.StatusCode, body3)
	}
	acct2, _ := reg.Get("a1")
	if acct2.VPN.OVPN != newOVPN || acct2.VPN.AuthUser != "u2" {
		t.Fatalf("PUT new ovpn not applied: %+v", acct2.VPN)
	}
	// GET again still not leak
	resp4 := authReq(t, http.MethodGet, ts.URL+"/api/accounts/a1", testToken, nil)
	body4 := bodyOf(t, resp4)
	if strings.Contains(body4, newOVPN) {
		t.Fatalf("GET leaked new ovpn: %s", body4)
	}

	// State accounts list also redacted
	resp5 := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body5 := bodyOf(t, resp5)
	if strings.Contains(body5, newOVPN) || strings.Contains(body5, "p2") {
		t.Fatalf("GET /api/state leaked account VPN secrets")
	}
	// But state should have VPN view flags
	var state map[string]any
	if err := json.Unmarshal([]byte(body5), &state); err != nil {
		t.Fatalf("unmarshal state: %v", err)
	}
	accs := state["accounts"].([]any)
	first := accs[0].(map[string]any)
	if first["vpn"] == nil {
		t.Fatalf("state accounts[0] missing vpn view: %v", first)
	}
	m := first["vpn"].(map[string]any)
	if m["enabled"] != true || m["ovpnSet"] != true {
		t.Fatalf("state vpn view wrong: %v", m)
	}
}

func TestVPNStatusMergesProviderAndAccount(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	mgr := vpn.NewManager(t.TempDir(), nil)
	srv.opts.VPN = mgr
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	ovpn := "client\nremote 1.2.3.4 1194\n"
	acctID := "acct-abc12345"
	if err := mgr.SyncAccounts([]vpn.VPNAccountRef{
		{ID: acctID, Provider: config.ProviderCommandCode, VPN: &config.AccountVPNConfig{Enabled: true, OVPN: ovpn}, Enabled: true, State: "ok"},
	}); err != nil {
		t.Fatal(err)
	}

	resp := authReq(t, http.MethodGet, ts.URL+"/api/vpn/status", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/vpn/status = %d: %s", resp.StatusCode, body)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	vpnMap, _ := out["vpn"].(map[string]any)
	if _, ok := vpnMap[acctID]; !ok {
		t.Fatalf("vpn status missing account entry %q: %v", acctID, vpnMap)
	}

	resp2 := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	body2 := bodyOf(t, resp2)
	var state map[string]any
	_ = json.Unmarshal([]byte(body2), &state)
	vpn2, _ := state["vpn"].(map[string]any)
	if _, ok := vpn2[acctID]; !ok {
		t.Fatalf("state vpn missing account entry %q: %v", acctID, vpn2)
	}
}
