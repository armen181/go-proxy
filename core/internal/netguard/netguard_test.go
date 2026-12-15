package netguard

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
}

func do(t *testing.T, h http.Handler, host string, hdr map[string]string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://x/v1/models", nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestGuardRejectsForeignHost(t *testing.T) {
	h := Guard(okHandler(), AllowLoopbackAnd(nil))
	if got := do(t, h, "evil.example:4880", nil); got != http.StatusMisdirectedRequest {
		t.Fatalf("foreign host status = %d, want 421", got)
	}
}

func TestGuardRejectsCrossSiteOrigin(t *testing.T) {
	h := Guard(okHandler(), AllowLoopbackAnd(nil))
	if got := do(t, h, "127.0.0.1:4880", map[string]string{"Origin": "https://evil.example"}); got != http.StatusForbidden {
		t.Fatalf("cross-site origin status = %d, want 403", got)
	}
	if got := do(t, h, "127.0.0.1:4880", map[string]string{"Origin": "null"}); got != http.StatusForbidden {
		t.Fatalf("null origin status = %d, want 403", got)
	}
}

func TestGuardRejectsCrossSiteFetchMetadata(t *testing.T) {
	h := Guard(okHandler(), AllowLoopbackAnd(nil))
	if got := do(t, h, "127.0.0.1:4880", map[string]string{"Sec-Fetch-Site": "cross-site"}); got != http.StatusForbidden {
		t.Fatalf("cross-site status = %d, want 403", got)
	}
}

func TestGuardAllowsLoopbackAndConfiguredHost(t *testing.T) {
	h := Guard(okHandler(), AllowLoopbackAnd([]string{"proxy.home.arpa", "10.9.8.7"}))
	for _, host := range []string{
		"127.0.0.1:4880", "127.0.0.2", "localhost:4881", "LOCALHOST", "[::1]:4880", "::1",
		"proxy.home.arpa:4880", "PROXY.home.arpa.", "10.9.8.7:4881",
	} {
		if got := do(t, h, host, nil); got != http.StatusOK {
			t.Fatalf("host %q status = %d, want 200", host, got)
		}
	}
}

func TestGuardAllowsSameOriginFromAllowedHost(t *testing.T) {
	h := Guard(okHandler(), AllowLoopbackAnd([]string{"10.9.8.7"}))
	if got := do(t, h, "10.9.8.7:4881", map[string]string{"Origin": "http://10.9.8.7:4881", "Sec-Fetch-Site": "same-origin"}); got != http.StatusOK {
		t.Fatalf("same-origin status = %d, want 200", got)
	}
}

func TestAllowLocalAcceptsInterfaceAddressAndHostname(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var lanIP string
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
			lanIP = ipn.IP.String()
			break
		}
	}
	allow := AllowLocal(func() []string { return nil })
	if lanIP != "" && !allow(lanIP) {
		t.Fatalf("own interface address %s not allowed", lanIP)
	}
	if allow("203.0.113.77") {
		t.Fatalf("foreign address allowed")
	}
	if allow("evil.example") {
		t.Fatalf("foreign name allowed")
	}
}

func TestAllowLocalDynamicAllowedHosts(t *testing.T) {
	list := []string{}
	allow := AllowLocal(func() []string { return list })
	if allow("box.example") {
		t.Fatalf("name allowed before it was configured")
	}
	list = []string{"box.example"}
	if !allow("box.example") {
		t.Fatalf("configured name not allowed after update")
	}
}

func TestRejectionIsLoggedOncePerHost(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	h := Guard(okHandler(), AllowLoopbackAnd(nil))
	for i := 0; i < 3; i++ {
		do(t, h, "nas.lan.example:4881", nil)
	}
	if n := strings.Count(buf.String(), "nas.lan.example"); n != 1 {
		t.Fatalf("rejection logged %d times, want 1; log=%q", n, buf.String())
	}
}
