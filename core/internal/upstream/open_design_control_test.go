package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/quota"
)

// controlTestServer serves the three control-plane reads and records every
// request so the test can assert the credential and the call order.
type controlTestServer struct {
	*httptest.Server
	calls    int32
	auth     []string
	paths    []string
	failPre  bool
	failSumm bool
}

func newControlTestServer(t *testing.T) *controlTestServer {
	t.Helper()
	c := &controlTestServer{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&c.calls, 1)
		c.auth = append(c.auth, r.Header.Get("Authorization"))
		c.paths = append(c.paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/workspaces/current":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"activeWorkspaceId":"ws-1"}`))
		case "/api/v1/workspaces/ws-1/billing/preflight":
			if c.failPre {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"refused for vela_ctrl_secretsecret"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"codingPlan":{"windows":[
					{"usedCredits":40,"limitCredits":100,"durationSeconds":18000,"resetsAt":"2026-11-16T12:00:00Z","eligible":true},
					{"usedCredits":150,"limitCredits":100,"durationSeconds":604800,"resetsAt":"2026-11-20T12:00:00Z","eligible":true}
				]},
				"balanceUsd":12.5
			}`))
		case "/api/v1/billing/summary":
			if c.failSumm {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"message":"no subscription"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tier":"go","subscription":{"periodStart":"2026-11-01T00:00:00Z","periodEnd":"2026-12-01T00:00:00Z"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

func TestOpenDesignControlUsageFor(t *testing.T) {
	srv := newControlTestServer(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})

	u, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-runtime", ControlKey: "vela_ctrl_control"})
	if err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	if !u.Advisory || u.Unsupported {
		t.Fatalf("usage = %+v, want advisory and supported", u)
	}
	// 5h: 40/100 = 40%; 7d: 150/100 clamps at 100%.
	if u.Rolling.Percent != 40 || u.Rolling.Status != "ok" {
		t.Fatalf("rolling = %+v, want 40%% ok", u.Rolling)
	}
	if u.Weekly.Percent != 100 || u.Weekly.Status != "rate-limited" {
		t.Fatalf("weekly = %+v, want 100%% rate-limited (clamped)", u.Weekly)
	}
	if u.Monthly.Percent != 0 {
		t.Fatalf("monthly = %+v, want empty (control plane has no monthly window)", u.Monthly)
	}
	if u.Control == nil || u.Control.Tier != "go" || !u.Control.HasBalance || u.Control.BalanceUSD != 12.5 {
		t.Fatalf("control = %+v, want tier go + balance 12.5", u.Control)
	}
	if u.Control.WorkspaceID != "ws-1" {
		t.Fatalf("workspace = %q", u.Control.WorkspaceID)
	}
	if got := atomic.LoadInt32(&srv.calls); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
	for i, auth := range srv.auth {
		if auth != "Bearer vela_ctrl_control" {
			t.Fatalf("call %d auth = %q, want the control key only", i, auth)
		}
		if strings.Contains(auth, "sk-amr") {
			t.Fatalf("call %d leaked the runtime key: %q", i, auth)
		}
	}
	wantPaths := []string{"/api/v1/workspaces/current", "/api/v1/workspaces/ws-1/billing/preflight", "/api/v1/billing/summary"}
	if len(srv.paths) != len(wantPaths) {
		t.Fatalf("paths = %v", srv.paths)
	}
	for i := range wantPaths {
		if srv.paths[i] != wantPaths[i] {
			t.Fatalf("paths = %v, want %v", srv.paths, wantPaths)
		}
	}
}

func TestOpenDesignControlNoKeyMakesNoRequest(t *testing.T) {
	srv := newControlTestServer(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})

	u, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-runtime"})
	if err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	if !u.Unsupported || !u.Advisory {
		t.Fatalf("usage = %+v, want unsupported advisory", u)
	}
	if got := atomic.LoadInt32(&srv.calls); got != 0 {
		t.Fatalf("calls = %d, want 0 without a control key", got)
	}
}

func TestOpenDesignControlDefaultKeyFallback(t *testing.T) {
	srv := newControlTestServer(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "vela_ctrl_default", &http.Client{})

	if _, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-runtime"}); err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	for i, auth := range srv.auth {
		if auth != "Bearer vela_ctrl_default" {
			t.Fatalf("call %d auth = %q, want the operator fallback key", i, auth)
		}
	}
}

// TestOpenDesignControlSummaryFailureKeepsWindows: a refused billing summary
// loses the plan name, not the reading.
func TestOpenDesignControlSummaryFailureKeepsWindows(t *testing.T) {
	srv := newControlTestServer(t)
	srv.failSumm = true
	c := NewOpenDesignControlClientWithClient(srv.URL, "vela_ctrl_control", &http.Client{})

	u, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-runtime"})
	if err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	if u.Unsupported || u.Control == nil {
		t.Fatalf("usage = %+v, want a reading", u)
	}
	if u.Rolling.Percent != 40 {
		t.Fatalf("rolling = %+v, summary failure must not lose windows", u.Rolling)
	}
	if u.Control.Tier != "" || !strings.Contains(u.Control.Note, "billing summary") {
		t.Fatalf("control = %+v, want no tier + a note", u.Control)
	}
}

// TestOpenDesignControlErrorRedactsKey: a vendor error body carrying the
// control key must be scrubbed before it reaches the note/log.
func TestOpenDesignControlErrorRedactsKey(t *testing.T) {
	srv := newControlTestServer(t)
	srv.failPre = true
	c := NewOpenDesignControlClientWithClient(srv.URL, "vela_ctrl_control", &http.Client{})

	u, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-runtime"})
	if err != nil {
		t.Fatalf("UsageFor: %v", err)
	}
	if !u.Unsupported || u.Control == nil {
		t.Fatalf("usage = %+v, want unsupported", u)
	}
	if strings.Contains(u.Control.Note, "secretsecret") {
		t.Fatalf("note leaked the control key: %q", u.Control.Note)
	}
	if !strings.Contains(u.Control.Note, "[REDACTED]") {
		t.Fatalf("note = %q, want [REDACTED]", u.Control.Note)
	}
}

// TestOpenDesignClientUsageForValidatesRuntimeFirst: the runtime catalog is
// still the account-health signal; the control read is only attempted after
// it succeeds.
func TestOpenDesignClientUsageForValidatesRuntimeFirst(t *testing.T) {
	var controlHits int32
	link := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-amr-good" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"unauthorized"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4.1-flash"}]}`))
	}))
	defer link.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&controlHits, 1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer control.Close()

	c := NewOpenDesignClientWithClient(link.URL+"/v1", "", &http.Client{})
	c.SetControlClient(NewOpenDesignControlClientWithClient(control.URL, "vela_ctrl_control", &http.Client{}))

	// A rejected runtime key is a real error and must not touch the control
	// plane.
	if _, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-amr-bad", ControlKey: "vela_ctrl_control"}); err == nil {
		t.Fatalf("expected an auth error for the bad runtime key")
	}
	if got := atomic.LoadInt32(&controlHits); got != 0 {
		t.Fatalf("control calls = %d, want 0 after a runtime rejection", got)
	}
}

// When the control plane cannot be read, the last good reading stands for up to
// an hour, with a note: a limit that is nearly reached must not vanish.
func TestControlKeepsTheLastReading(t *testing.T) {
	srv := newControlTestServer(t)
	c := NewOpenDesignControlClientWithClient(srv.URL, "", &http.Client{})
	acct := quota.AccountRef{ID: "a1", ControlKey: "vela_ctrl_control"}
	good, err := c.UsageFor(context.Background(), acct)
	if err != nil {
		t.Fatal(err)
	}
	age := func(d time.Duration) {
		c.readingsMu.Lock()
		defer c.readingsMu.Unlock()
		for k, r := range c.readings {
			r.at = time.Now().Add(-d)
			c.readings[k] = r
		}
	}
	read := func() quota.Usage {
		t.Helper()
		u, err := c.UsageFor(context.Background(), acct)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	srv.failPre = true
	age(50 * time.Minute)
	for range 2 { // notes do not add up
		u := read()
		if u.Unsupported || u.Weekly != good.Weekly || u.Rolling != good.Rolling || !u.Control.ReadAt.Equal(good.Control.ReadAt) {
			t.Fatalf("reading = %+v, want the last good one", u)
		}
		if n := strings.Count(u.Control.Note, "this is the last reading"); n != 1 || strings.Contains(u.Control.Note, "secretsecret") {
			t.Errorf("note = %q", u.Control.Note)
		}
	}
	if other, _ := c.UsageFor(context.Background(), quota.AccountRef{ID: "a2", ControlKey: "vela_ctrl_other"}); !other.Unsupported {
		t.Errorf("another account got %+v", other)
	}
	age(61 * time.Minute)
	if u := read(); !u.Unsupported {
		t.Errorf("after an hour: %+v", u)
	}
	srv.failPre = false
	if u := read(); u.Unsupported || strings.Contains(u.Control.Note, "last reading") {
		t.Errorf("back again: %+v", u)
	}
}

// KeyWorks is set only when the provider was asked about the key just now.
func TestUsageSaysWhenTheKeyWasTried(t *testing.T) {
	asked := 0
	link := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer link.Close()
	c := NewOpenDesignClientWithClient(link.URL+"/v1", "", &http.Client{})
	for i, want := range []bool{true, false} { // the second answer is remembered
		if u, err := c.UsageFor(context.Background(), quota.AccountRef{ID: "a1", Key: "sk-test-a"}); err != nil || u.KeyWorks != want || !u.Unsupported {
			t.Errorf("reading %d: %+v, %v; want KeyWorks %v", i, u, err, want)
		}
	}
	if asked != 1 {
		t.Errorf("asked %d times, want 1", asked)
	}
}
