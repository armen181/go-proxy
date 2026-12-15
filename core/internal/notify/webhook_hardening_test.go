package notify

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

// TestWebhookDialPinsVettedIP: the host is resolved once, vetted, and the
// connection is made to the vetted IP literal (no second lookup that could
// rebind to a metadata address).
func TestWebhookDialPinsVettedIP(t *testing.T) {
	var lookups atomic.Int32
	lookup := func(_ context.Context, host string) ([]net.IPAddr, error) {
		if lookups.Add(1) == 1 {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
	}
	var dialed string
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		return nil, errors.New("no network in tests")
	}
	c := newWebhookClient(lookup, dial)
	_, _ = c.Get("http://hooks.example.test:80/x")
	if got := lookups.Load(); got != 1 {
		t.Fatalf("lookups = %d, want 1", got)
	}
	if dialed != "93.184.216.34:80" {
		t.Fatalf("dialed %q, want the vetted IP literal 93.184.216.34:80", dialed)
	}
}

func TestWebhookBlocksCGNATAndIPv6Metadata(t *testing.T) {
	for _, ip := range []string{"100.64.1.1", "100.127.255.254", "fd00:ec2::254"} {
		var dialed atomic.Bool
		lookup := func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
		}
		dial := func(context.Context, string, string) (net.Conn, error) {
			dialed.Store(true)
			return nil, errors.New("should not dial")
		}
		c := newWebhookClient(lookup, dial)
		_, err := c.Get("http://hooks.example.test/x")
		if err == nil || !strings.Contains(err.Error(), "disallowed") {
			t.Errorf("%s: err = %v, want a disallowed-address error", ip, err)
		}
		if dialed.Load() {
			t.Errorf("%s: dial reached", ip)
		}
	}
	if disallowedWebhookIP(net.ParseIP("100.128.0.1")) {
		t.Errorf("100.128.0.1 is outside CGNAT and must stay allowed")
	}
}

func TestWebhookNoRetryOn4xx(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	n := New(proxy.NewEventBus(), srv.URL, "", []string{"all.limited"}, log.New(&strings.Builder{}, "", 0))
	t.Cleanup(n.Stop)
	n.send(Payload{Event: "all.limited"})
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits = %d, want 1 (4xx is not retried)", got)
	}
}

func TestWebhookRetriesRetryableStatus(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	n := New(proxy.NewEventBus(), srv.URL, "", []string{"all.limited"}, nil)
	t.Cleanup(n.Stop)
	n.send(Payload{Event: "all.limited"})
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits = %d, want 2 (429 is retried once)", got)
	}
}
