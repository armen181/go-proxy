package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDeviceAuth mimics the Open-Design control plane's CLI device
// authorization endpoints (the flow scripts/open-design-login.sh drives).
type fakeDeviceAuth struct {
	mu           sync.Mutex
	startBody    map[string]string
	activation   string
	tokenReplies []string // consumed in order; the last one repeats
	tokenHits    int
	secretSeen   string
}

func (f *fakeDeviceAuth) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/cli/device-authorizations", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("start method = %s", r.Method)
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.startBody = b
		act := f.activation
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"deviceId":"dev-123","deviceSecret":"secret-xyz","userCode":"ABCD-EFGH","activationUrl":"` + act + `","pollIntervalSeconds":2,"expiresAt":"2026-12-15T12:10:00Z"}`))
	})
	mux.HandleFunc("/api/v1/cli/device-authorizations/dev-123/token", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.mu.Lock()
		f.secretSeen = b["deviceSecret"]
		i := f.tokenHits
		if i >= len(f.tokenReplies) {
			i = len(f.tokenReplies) - 1
		}
		f.tokenHits++
		reply := f.tokenReplies[i]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestStartDeviceAuthorization(t *testing.T) {
	f := &fakeDeviceAuth{activation: "https://amr.open-design.ai/cli/authorize?code=ABCD-EFGH"}
	srv := f.server(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})

	da, err := c.StartDeviceAuthorization(t.Context(), "myhost")
	if err != nil {
		t.Fatal(err)
	}
	if da.DeviceID != "dev-123" || da.DeviceSecret != "secret-xyz" || da.UserCode != "ABCD-EFGH" {
		t.Fatalf("parsed %+v", da)
	}
	if da.ActivationURL != f.activation || da.PollInterval != 2*time.Second {
		t.Fatalf("activation=%q interval=%v", da.ActivationURL, da.PollInterval)
	}
	if !da.ExpiresAt.Equal(time.Date(2026, 12, 15, 12, 10, 0, 0, time.UTC)) {
		t.Fatalf("expiresAt=%v", da.ExpiresAt)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startBody["host"] != "myhost" || f.startBody["profile"] != "prod" || f.startBody["cliVersion"] == "" {
		t.Fatalf("start body = %v", f.startBody)
	}
}

// The activation URL is shown to the user and opened in their browser: it
// must point at Open-Design over https, never at an arbitrary site.
func TestStartDeviceAuthorizationRejectsUntrustedURL(t *testing.T) {
	for _, bad := range []string{
		"http://amr.open-design.ai/cli",           // not https
		"https://evil.example/cli",                // foreign host
		"https://open-design.ai.evil.example/cli", // suffix trick
		"javascript:alert(1)",
	} {
		f := &fakeDeviceAuth{activation: bad}
		srv := f.server(t)
		c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})
		if _, err := c.StartDeviceAuthorization(t.Context(), "h"); err == nil || !strings.Contains(err.Error(), "activation URL") {
			t.Errorf("%q: err = %v, want activation URL rejection", bad, err)
		}
	}
	for _, good := range []string{"https://open-design.ai/cli", "https://amr.open-design.ai/cli?code=X"} {
		f := &fakeDeviceAuth{activation: good}
		srv := f.server(t)
		c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})
		if _, err := c.StartDeviceAuthorization(t.Context(), "h"); err != nil {
			t.Errorf("%q rejected: %v", good, err)
		}
	}
}

func TestPollDeviceTokenStates(t *testing.T) {
	cases := []struct {
		reply, wantStatus, wantKey string
	}{
		{`{"status":"pending"}`, DeviceAuthPending, ""},
		{`{}`, DeviceAuthPending, ""},
		{`{"controlKey":"vela_ctrl_test1","runtimeKey":"sk-amr-test"}`, DeviceAuthApproved, "vela_ctrl_test1"},
		{`{"user":{"controlKey":"vela_ctrl_test2"}}`, DeviceAuthApproved, "vela_ctrl_test2"},
		{`{"status":"denied"}`, DeviceAuthDenied, ""},
		{`{"status":"rejected"}`, DeviceAuthDenied, ""},
		{`{"status":"expired"}`, DeviceAuthExpired, ""},
		{`{"status":"cancelled"}`, DeviceAuthDenied, ""},
	}
	for _, c := range cases {
		f := &fakeDeviceAuth{activation: "https://open-design.ai/x", tokenReplies: []string{c.reply}}
		srv := f.server(t)
		cl := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})
		tok, err := cl.PollDeviceToken(t.Context(), "dev-123", "secret-xyz")
		if err != nil {
			t.Fatalf("%s: %v", c.reply, err)
		}
		if tok.Status != c.wantStatus || tok.ControlKey != c.wantKey {
			t.Errorf("%s: got %+v, want status=%s key=%s", c.reply, tok, c.wantStatus, c.wantKey)
		}
		f.mu.Lock()
		if f.secretSeen != "secret-xyz" {
			t.Errorf("device secret not sent: %q", f.secretSeen)
		}
		f.mu.Unlock()
	}
}
