package proxy

import (
	"net/url"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestVPNDownAccountFailsOverWithoutDirectEgress: account "a" has a VPN whose
// tunnel is down. The request must move to "b" (no VPN), and "a" must see no
// request at all, not even a direct one.
func TestVPNDownAccountFailsOverWithoutDirectEgress(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 200, Body: okChat},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	dead := closedProxyURL(t)
	a := odAccount("a")
	a.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}
	h := newFailoverHarness(t, []config.Account{a, odAccount("b")}, func(o *Options) {
		odWire(fake.URL)(o)
		o.VPNProxy = func(id string) (*url.URL, bool) {
			if id == "a" {
				return dead, true
			}
			return nil, false
		}
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if hits("sk-test-a") != 0 || hits("sk-test-b") != 1 {
		t.Fatalf("hits a=%d b=%d, want 0 and 1", hits("sk-test-a"), hits("sk-test-b"))
	}
}

// TestAllVPNsDownReturnsEgressError: when every candidate needs a tunnel that is
// down, the client gets a 502 that says why, and no upstream is contacted.
func TestAllVPNsDownReturnsEgressError(t *testing.T) {
	fake, hits, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-a": {Status: 200, Body: okChat},
		"sk-test-b": {Status: 200, Body: okChat},
	})
	dead := closedProxyURL(t)
	a, b := odAccount("a"), odAccount("b")
	a.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}
	b.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}
	h := newFailoverHarness(t, []config.Account{a, b}, func(o *Options) {
		odWire(fake.URL)(o)
		o.VPNProxy = func(string) (*url.URL, bool) { return dead, true }
	})
	status, body, _ := h.post(t, "/open-design/v1/chat/completions", chatReq)
	if status != 502 || !strings.Contains(body, "egress unavailable") {
		t.Fatalf("status=%d body=%s, want 502 naming egress", status, body)
	}
	if hits("sk-test-a") != 0 || hits("sk-test-b") != 0 {
		t.Fatalf("upstream reached: a=%d b=%d", hits("sk-test-a"), hits("sk-test-b"))
	}
}
