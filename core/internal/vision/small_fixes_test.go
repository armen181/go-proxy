package vision

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// TestReadCommand400NotRetried: a 400 from the Command Code gateway repeats
// identically, so the read makes one attempt and stops.
func TestReadCommand400NotRetried(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"bad request"}`))
	}))
	t.Cleanup(srv.Close)

	reg := accounts.NewRegistry(nil, nil)
	a := reg.AddKnown("acct-cmd", "sk-cmd", true, config.ProviderCommandCode)
	r := NewReader(nil, upstream.NewCommandClientWithClient(srv.URL, &http.Client{}), reg)
	r.Timeout = 5 * time.Second
	_, err := r.Read(context.Background(), Engine{AccountID: a.ID, Model: "m"}, "p", "u", nil)
	if err == nil {
		t.Fatalf("expected an error for a 400")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("hits = %d, want 1 (400 must not be retried)", n)
	}
}

// TestRetryableStatus pins the transient set: 408, 425, 429 and every 5xx.
func TestRetryableStatus(t *testing.T) {
	for _, code := range []int{408, 425, 429, 500, 502, 503, 599} {
		if !retryableStatus(code) {
			t.Errorf("retryableStatus(%d) = false, want true", code)
		}
	}
	for _, code := range []int{400, 401, 403, 404, 409, 422} {
		if retryableStatus(code) {
			t.Errorf("retryableStatus(%d) = true, want false", code)
		}
	}
}
