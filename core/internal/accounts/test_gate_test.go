package accounts

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

const testUsageBody = `{"usage":{"rolling":{"status":"ok","percent":0,"resetsAt":"2026-08-16T19:19:12.330Z"},"weekly":{"status":"ok","percent":0,"resetsAt":"2026-08-17T00:00:00.330Z"},"monthly":{"status":"ok","percent":0,"resetsAt":"2026-08-25T12:53:38.330Z"}}}`

const testCommandCredits = `{
  "credits": {"belowThreshold": false, "monthlyCredits": 60, "purchasedCredits": 0, "freeCredits": 0},
  "windowLimits": {"limited": true, "fiveHour": {"used": 2, "cap": 14, "exceeded": false, "resetAt": 1786965931514},
    "weekly": {"used": 2, "cap": 35, "exceeded": false, "resetAt": 1787552731514}}
}`

const testCommandStream = `{"type":"start"}` + "\n" +
	`{"type":"text-delta","text":"ok"}` + "\n" +
	`{"type":"finish","finishReason":"end_turn","totalUsage":{"inputTokens":1,"outputTokens":1}}` + "\n"

// fakeOpenCodeUpstream serves the OpenCode endpoints that Test uses. usageCode
// and modelsCode set the status of /v1/usage and /v1/models; a 200 reply
// carries the matching fixture body.
func fakeOpenCodeUpstream(t *testing.T, usageCode, modelsCode int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/usage", func(w http.ResponseWriter, _ *http.Request) {
		if usageCode != http.StatusOK {
			w.WriteHeader(usageCode)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
			return
		}
		_, _ = w.Write([]byte(testUsageBody))
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		if modelsCode != http.StatusOK {
			w.WriteHeader(modelsCode)
			_, _ = w.Write([]byte(`{"error":{"message":"catalog down"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"kimi-k3","object":"model"}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeCommandUpstream serves the Command Code endpoints that Test uses.
// entitlement is the status of /provider/v1/models; generateOK decides whether
// /alpha/generate streams a finish (catalog probes succeed) or fails.
func fakeCommandUpstream(t *testing.T, entitlement http.HandlerFunc, generateOK bool) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/alpha/billing/credits", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(testCommandCredits))
	})
	mux.HandleFunc("/alpha/billing/subscriptions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/alpha/usage/summary", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/alpha/generate", func(w http.ResponseWriter, _ *http.Request) {
		if !generateOK {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"gateway down"}}`))
			return
		}
		_, _ = w.Write([]byte(testCommandStream))
	})
	mux.HandleFunc("/provider/v1/models", entitlement)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeOpenDesignUpstream serves the Open-Design model plane. modelsCode is the
// status of GET /v1/models, which both validates the key and fills the catalog.
func fakeOpenDesignUpstream(t *testing.T, modelsCode int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if modelsCode != http.StatusOK {
			w.WriteHeader(modelsCode)
			_, _ = w.Write([]byte(`{"error":{"message":"key revoked"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"od-model","object":"model"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestTestOpenCodeOK: a live usage read and a catalog fetch succeed; the
// reported usage is stored on the account and it is marked as checked.
func TestTestOpenCodeOK(t *testing.T) {
	srv := fakeOpenCodeUpstream(t, http.StatusOK, http.StatusOK)
	reg := NewRegistry(upstream.New(srv.URL), nil)
	acct := reg.AddKnown("OC", "sk-test-oc", true, config.ProviderOpenCode)

	pr, err := reg.Test(context.Background(), acct.ID)
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if pr.Usage.Rolling.Status != "ok" || pr.Usage.Rolling.ResetsAt.IsZero() {
		t.Errorf("usage not parsed: %+v", pr.Usage)
	}
	got, ok := reg.Get(acct.ID)
	if !ok {
		t.Fatal("account disappeared")
	}
	if got.LastChecked.IsZero() {
		t.Error("LastChecked not set after a successful test")
	}
	if got.Quota != pr.Usage {
		t.Errorf("stored quota %+v, want the probed usage %+v", got.Quota, pr.Usage)
	}
}

// TestTestOpenCodeUnauthorized: a 401 from the usage endpoint is reported as
// an invalid key and the account is not touched.
func TestTestOpenCodeUnauthorized(t *testing.T) {
	srv := fakeOpenCodeUpstream(t, http.StatusUnauthorized, http.StatusOK)
	reg := NewRegistry(upstream.New(srv.URL), nil)
	acct := reg.AddKnown("OC", "sk-test-bad", true, config.ProviderOpenCode)

	_, err := reg.Test(context.Background(), acct.ID)
	if err == nil || !strings.Contains(err.Error(), "invalid key") {
		t.Fatalf("Test err = %v, want invalid key", err)
	}
	if got, _ := reg.Get(acct.ID); !got.LastChecked.IsZero() {
		t.Error("LastChecked set although the key was rejected")
	}
}

// TestTestOpenCodeCatalogFailure: usage works but the catalog fetch fails, so
// the network path check reports a catalog error.
func TestTestOpenCodeCatalogFailure(t *testing.T) {
	srv := fakeOpenCodeUpstream(t, http.StatusOK, http.StatusInternalServerError)
	reg := NewRegistry(upstream.New(srv.URL), nil)
	acct := reg.AddKnown("OC", "sk-test-oc", true, config.ProviderOpenCode)

	_, err := reg.Test(context.Background(), acct.ID)
	if err == nil || !strings.Contains(err.Error(), "catalog fetch failed") {
		t.Fatalf("Test err = %v, want catalog fetch failed", err)
	}
}

// TestTestUnknownAccount: an id that is not registered returns ErrNotFound
// before any request.
func TestTestUnknownAccount(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	if _, err := reg.Test(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Test err = %v, want ErrNotFound", err)
	}
}

// TestTestCommandCodeEntitled: a GOAT-plan key passes the usage read, the
// catalog probe and the entitlement check, which clears NoApiAccess.
func TestTestCommandCodeEntitled(t *testing.T) {
	srv := fakeCommandUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}, true)
	reg := NewRegistry(nil, upstream.NewCommandClientWithClient(srv.URL, srv.Client()))
	acct := reg.AddKnown("CC", "sk-test-cc", true, config.ProviderCommandCode)
	reg.lockW()
	reg.accounts[acct.ID].NoApiAccess = true
	reg.mu.Unlock()

	if _, err := reg.Test(context.Background(), acct.ID); err != nil {
		t.Fatalf("Test: %v", err)
	}
	got, _ := reg.Get(acct.ID)
	if got.NoApiAccess {
		t.Error("entitled key still marked NoApiAccess")
	}
	if got.LastChecked.IsZero() {
		t.Error("LastChecked not set after a successful test")
	}
}

// TestTestCommandCodeNotEntitled: a plan-gated 403 from the entitlement probe
// is recorded as NoApiAccess, without failing the test.
func TestTestCommandCodeNotEntitled(t *testing.T) {
	srv := fakeCommandUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"type":"upgrade_required","message":"Your Go plan doesn't include API access"}}`))
	}, true)
	reg := NewRegistry(nil, upstream.NewCommandClientWithClient(srv.URL, srv.Client()))
	acct := reg.AddKnown("CC", "sk-test-cc", true, config.ProviderCommandCode)

	if _, err := reg.Test(context.Background(), acct.ID); err != nil {
		t.Fatalf("Test on a not-entitled key: %v", err)
	}
	got, _ := reg.Get(acct.ID)
	if !got.NoApiAccess {
		t.Error("plan-gated key not marked NoApiAccess")
	}
}

// TestTestCommandCodeCatalogFailure: when no model streams, the catalog probe
// fails and the test reports it.
func TestTestCommandCodeCatalogFailure(t *testing.T) {
	srv := fakeCommandUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}, false)
	reg := NewRegistry(nil, upstream.NewCommandClientWithClient(srv.URL, srv.Client()))
	acct := reg.AddKnown("CC", "sk-test-cc", true, config.ProviderCommandCode)

	_, err := reg.Test(context.Background(), acct.ID)
	if err == nil || !strings.Contains(err.Error(), "catalog probe failed") {
		t.Fatalf("Test err = %v, want catalog probe failed", err)
	}
}

// TestTestOpenDesignOK: a valid key passes the forced catalog fetch. With no
// control client the usage is reported as unsupported and advisory, so it never
// classifies the account.
func TestTestOpenDesignOK(t *testing.T) {
	srv := fakeOpenDesignUpstream(t, http.StatusOK)
	reg := NewRegistry(nil, nil)
	reg.SetOpenDesignClient(upstream.NewOpenDesignClient(srv.URL, ""))
	acct := reg.AddKnown("OD", "sk-test-od", true, config.ProviderOpenDesign)

	pr, err := reg.Test(context.Background(), acct.ID)
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if !pr.Usage.Unsupported || !pr.Usage.Advisory {
		t.Errorf("usage = %+v, want advisory and unsupported without a control client", pr.Usage)
	}
	got, _ := reg.Get(acct.ID)
	if !got.QuotaAdvisory {
		t.Error("advisory reading not flagged on the account")
	}
}

// TestTestOpenDesignRevoked: a revoked key is rejected by the model plane and
// reported as an invalid key.
func TestTestOpenDesignRevoked(t *testing.T) {
	srv := fakeOpenDesignUpstream(t, http.StatusUnauthorized)
	reg := NewRegistry(nil, nil)
	reg.SetOpenDesignClient(upstream.NewOpenDesignClient(srv.URL, ""))
	acct := reg.AddKnown("OD", "sk-test-revoked", true, config.ProviderOpenDesign)

	_, err := reg.Test(context.Background(), acct.ID)
	if err == nil || !strings.Contains(err.Error(), "invalid key") {
		t.Fatalf("Test err = %v, want invalid key", err)
	}
}

// TestTestOpenDesignNotConfigured: without an Open-Design client the probe
// fails before any request is made.
func TestTestOpenDesignNotConfigured(t *testing.T) {
	reg := NewRegistry(nil, nil)
	acct := reg.AddKnown("OD", "sk-test-od", true, config.ProviderOpenDesign)
	if _, err := reg.Test(context.Background(), acct.ID); err == nil {
		t.Fatal("Test without an Open-Design client succeeded")
	}
}
