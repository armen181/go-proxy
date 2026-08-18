package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestCheckEntitlementEntitled: a 200 from /provider/v1/models remembers the
// key as entitled.
func TestCheckEntitlementEntitled(t *testing.T) {
	var probed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider/v1/models" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Fatalf("method = %q", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-goat" {
			t.Fatalf("auth = %q", got)
		}
		probed = true
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	entitled, known := c.CheckEntitlement(context.Background(), "sk-goat")
	if !probed {
		t.Fatal("gateway never probed")
	}
	if !known || !entitled {
		t.Fatalf("CheckEntitlement = (entitled=%v known=%v), want (true true)", entitled, known)
	}
	// Remembered: Entitlement returns it without another probe.
	if e, k := c.Entitlement("sk-goat"); !k || !e {
		t.Fatalf("Entitlement = (entitled=%v known=%v), want (true true)", e, k)
	}
	if got := c.planLenForTest(); got != 1 {
		t.Fatalf("plan cache len = %d, want 1", got)
	}
}

// TestCheckEntitlementPlanGated: a 403 upgrade_required from /provider/v1
// remembers the key as NOT entitled (Go plan without API access).
func TestCheckEntitlementPlanGated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"type":"upgrade_required","message":"Your Go plan doesn't include API access"}}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	entitled, known := c.CheckEntitlement(context.Background(), "sk-go")
	if !known || entitled {
		t.Fatalf("CheckEntitlement = (entitled=%v known=%v), want (false true)", entitled, known)
	}
	if e, k := c.Entitlement("sk-go"); !k || e {
		t.Fatalf("Entitlement = (entitled=%v known=%v), want (false true)", e, k)
	}
}

// TestCheckEntitlementMessageOnly403: the plan 403 may arrive with only a
// message (no structured type) — still remembered as not entitled.
func TestCheckEntitlementMessageOnly403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"upgrade_required: Your Go plan doesn't include API access"}}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	entitled, known := c.CheckEntitlement(context.Background(), "sk-go")
	if !known || entitled {
		t.Fatalf("CheckEntitlement = (entitled=%v known=%v), want (false true)", entitled, known)
	}
}

// TestCheckEntitlementTransient500: a 500 must NOT be remembered — the caller
// keeps treating the key as unknown (entitled defaults false, known false).
func TestCheckEntitlementTransient500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	entitled, known := c.CheckEntitlement(context.Background(), "sk-x")
	if known || entitled {
		t.Fatalf("CheckEntitlement = (entitled=%v known=%v), want (false false)", entitled, known)
	}
	if got := c.planLenForTest(); got != 0 {
		t.Fatalf("plan cache len = %d, want 0 (transient must not be remembered)", got)
	}
}

// TestCheckEntitlementQuota403: a 403 that is NOT the plan-gate shape
// (insufficient credits) must not be remembered as an entitlement decision.
func TestCheckEntitlementQuota403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"You have insufficient credits..."}}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	entitled, known := c.CheckEntitlement(context.Background(), "sk-x")
	if known || entitled {
		t.Fatalf("CheckEntitlement = (entitled=%v known=%v), want (false false)", entitled, known)
	}
	if got := c.planLenForTest(); got != 0 {
		t.Fatalf("plan cache len = %d, want 0", got)
	}
}

// TestCheckEntitlementRecheckAfterWindow: a decision expires after the 6h
// window (shrunk via planRecheck so the test doesn't sleep); PlanFor then
// reports known=false and a re-probe re-remembers.
func TestCheckEntitlementRecheckAfterWindow(t *testing.T) {
	old := planRecheck
	planRecheck = time.Millisecond
	t.Cleanup(func() { planRecheck = old })

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	if entitled, known := c.CheckEntitlement(context.Background(), "sk-goat"); !known || !entitled {
		t.Fatalf("first probe = (%v, %v)", entitled, known)
	}
	if _, known := c.Entitlement("sk-goat"); !known {
		t.Fatalf("entitlement should be known within the window")
	}
	// Simulate the window lapsing.
	c.planResetForTest()
	if _, known := c.Entitlement("sk-goat"); known {
		t.Fatalf("entitlement must expire after the re-check window")
	}
	// Re-probe: the decision is remembered fresh again.
	if entitled, known := c.CheckEntitlement(context.Background(), "sk-goat"); !known || !entitled {
		t.Fatalf("re-probe = (%v, %v)", entitled, known)
	}
	if _, known := c.Entitlement("sk-goat"); !known {
		t.Fatalf("entitlement should be known after re-probe")
	}
}

// TestEntitlementFingerprintNotRawKey: the cache must never store the raw key
// — only the SHA-256 fingerprint does, and only for remembered entries.
func TestEntitlementFingerprintNotRawKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := NewCommandClientWithClient(srv.URL, &http.Client{})
	if _, known := c.CheckEntitlement(context.Background(), "sk-secret-raw"); !known {
		t.Fatal("probe failed")
	}
	c.plan.mu.Lock()
	defer c.plan.mu.Unlock()
	for fp := range c.plan.ents {
		if strings.Contains(fp, "sk-secret-raw") {
			t.Fatalf("cache key %q contains the raw key", fp)
		}
		if len(fp) != 64 { // SHA-256 hex
			t.Fatalf("fingerprint %q is not a SHA-256 hex digest", fp)
		}
	}
}
