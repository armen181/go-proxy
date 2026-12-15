package upstream

import (
	"net/http"
	"testing"
)

// TestTransportsHaveTimeouts pins the timeouts on every provider transport.
// A dead TCP/TLS peer must fail in bounded time. Streaming bodies are bounded
// only by idle and HTTP/2 ping timers, never by a total request deadline.
func TestTransportsHaveTimeouts(t *testing.T) {
	cases := map[string]*http.Transport{
		"opencode":            New("").Transport(),
		"commandcode":         NewCommandClient("").Transport(),
		"open-design":         NewOpenDesignClient("", "").Transport(),
		"open-design-control": NewOpenDesignControlClient("", "").Transport(),
	}
	for name, tr := range cases {
		if tr == nil {
			t.Fatalf("%s: nil transport", name)
		}
		if tr.TLSHandshakeTimeout <= 0 {
			t.Errorf("%s: TLSHandshakeTimeout = %v, want > 0", name, tr.TLSHandshakeTimeout)
		}
		if tr.IdleConnTimeout <= 0 {
			t.Errorf("%s: IdleConnTimeout = %v, want > 0", name, tr.IdleConnTimeout)
		}
		if tr.ResponseHeaderTimeout <= 0 {
			t.Errorf("%s: ResponseHeaderTimeout = %v, want > 0", name, tr.ResponseHeaderTimeout)
		}
		if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
			t.Errorf("%s: HTTP2 health check not configured: %+v", name, tr.HTTP2)
		}
	}
}
