package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/quota"
)

// TestSettingsPutUpdatesPollInterval: a settings PUT changes the running
// poller's interval without a restart; an omitted pollIntervalSec keeps the
// stored value.
func TestSettingsPutUpdatesPollInterval(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	p := quota.NewPoller(nil, nil, quota.PollerOptions{Interval: time.Minute})
	srv.opts.Poller = p
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"proxyPort": 4999, "adminPort": 4998, "pollIntervalSec": 30,
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT settings status = %d", resp.StatusCode)
	}
	if got := p.Interval(); got != 30*time.Second {
		t.Fatalf("poller interval = %v, want 30s after PUT", got)
	}

	// Minimal patch without pollIntervalSec: the stored value must survive.
	resp2 := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"proxyPort": 4999, "adminPort": 4998,
	})
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("minimal PUT status = %d: %s", resp2.StatusCode, body)
	}
	if got := live.Get().Settings.PollIntervalSec; got != 30 {
		t.Fatalf("stored pollIntervalSec = %d after omitted PUT, want 30", got)
	}
	if got := p.Interval(); got != 30*time.Second {
		t.Fatalf("poller interval = %v after omitted PUT, want 30s", got)
	}
}
