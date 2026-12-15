package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

func egressAccount(id string, vpn bool) *accounts.Account {
	a := &accounts.Account{ID: id, Key: "sk-test-egress", Provider: config.ProviderOpenCode, Enabled: true}
	if vpn {
		a.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}
	}
	return a
}

// closedProxyURL returns a URL whose port has no listener.
func closedProxyURL(t *testing.T) *url.URL {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	u, err := url.Parse("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// TestVPNProxyFailureDoesNotGoDirect: a VPN account whose tunnel is down must
// fail closed. The direct upstream must see zero requests.
func TestVPNProxyFailureDoesNotGoDirect(t *testing.T) {
	var direct atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	dead := closedProxyURL(t)
	s := New(Options{
		Client:   upstream.New(up.URL),
		VPNProxy: func(string) (*url.URL, bool) { return dead, true },
	})
	req, _ := http.NewRequest(http.MethodPost, up.URL+"/v1/chat/completions", nil)
	resp, err := s.send(req, egressAccount("acc-vpn", true))
	if resp != nil {
		resp.Body.Close()
	}
	if !errors.Is(err, errEgressUnavailable) {
		t.Fatalf("err = %v, want errEgressUnavailable", err)
	}
	if n := direct.Load(); n != 0 {
		t.Fatalf("direct upstream hits = %d, want 0 (VPN account must not egress directly)", n)
	}
}

// TestAccountWithoutVPNStaysDirect: accounts without a VPN keep the direct path.
func TestAccountWithoutVPNStaysDirect(t *testing.T) {
	var direct atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	s := New(Options{
		Client:   upstream.New(up.URL),
		VPNProxy: func(string) (*url.URL, bool) { return nil, false },
	})
	req, _ := http.NewRequest(http.MethodGet, up.URL+"/v1/models", nil)
	resp, err := s.send(req, egressAccount("acc-plain", false))
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	resp.Body.Close()
	if n := direct.Load(); n != 1 {
		t.Fatalf("direct hits = %d, want 1", n)
	}
}

// TestVPNProxyTransportReused: 50 requests through one VPN account reuse one
// connection to the tunnel proxy, and idle connections release their goroutines.
func TestVPNProxyTransportReused(t *testing.T) {
	var newConns atomic.Int64
	proxySrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	proxySrv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			newConns.Add(1)
		}
	}
	proxySrv.Start()
	defer proxySrv.Close()
	pu, _ := url.Parse(proxySrv.URL)
	s := New(Options{VPNProxy: func(string) (*url.URL, bool) { return pu, true }})
	acct := egressAccount("acc-reuse", true)

	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://upstream.invalid/v1/models", nil)
		resp, err := s.send(req, acct)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if n := newConns.Load(); n != 1 {
		t.Fatalf("new connections to tunnel proxy = %d, want 1", n)
	}
	s.egress.closeIdle()
	// Idle connections wind down asynchronously: poll until the goroutine
	// count settles instead of sleeping a fixed 100ms.
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine()-before > 5 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if delta := runtime.NumGoroutine() - before; delta > 5 {
		t.Fatalf("goroutine delta = %d after 50 requests, want <= 5", delta)
	}
}

// TestMirrorUsesAccountEgress: the mirror forward goes through the mirror
// account's tunnel, never direct.
func TestMirrorUsesAccountEgress(t *testing.T) {
	var direct, viaProxy atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		viaProxy.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "{}")
	}))
	defer proxySrv.Close()
	pu, _ := url.Parse(proxySrv.URL)
	s := New(Options{
		Client:   upstream.New(up.URL),
		VPNProxy: func(string) (*url.URL, bool) { return pu, true },
	})
	acct := egressAccount("acc-mirror", true)
	status, _, err, _ := s.forwardToAccount(context.Background(), acct, []byte(`{"model":"x"}`),
		"/v1/chat/completions", http.MethodPost, upstream.AuthBearer, up.URL, "x")
	if err != nil || status != http.StatusOK {
		t.Fatalf("mirror forward: status=%d err=%v", status, err)
	}
	if n := viaProxy.Load(); n < 1 {
		t.Fatalf("mirror did not use the account tunnel (proxy hits = %d)", n)
	}
	if n := direct.Load(); n != 0 {
		t.Fatalf("mirror went direct (%d hits)", n)
	}
}

// TestEgressFailureSkipsTransportRetry: an unavailable tunnel is not a
// transient transport error, so it must not be retried against the same account.
func TestEgressFailureSkipsTransportRetry(t *testing.T) {
	var calls atomic.Int64
	dead := closedProxyURL(t)
	s := New(Options{
		Client: upstream.New("http://127.0.0.1:1"),
		VPNProxy: func(string) (*url.URL, bool) {
			calls.Add(1)
			return dead, true
		},
	})
	_, err := s.forwardWithTransportRetry(context.Background(), egressAccount("acc-retry", true),
		[]byte(`{}`), "/v1/chat/completions", http.MethodPost, upstream.AuthBearer)
	if !errors.Is(err, errEgressUnavailable) {
		t.Fatalf("err = %v, want errEgressUnavailable", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("tunnel attempts = %d, want 1 (no transport retry)", n)
	}
}
