package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// A replay ends with the page that asked for it. It would go on otherwise, and
// wait for an account or a provider for hours, for nobody.
func TestReplayEndsWithItsPage(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/chat/completions" {
			close(started)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}
	}))
	defer up.Close()
	defer close(release)
	h, _ := replyHarness(t, []config.Account{{ID: "od", Provider: config.ProviderOpenDesign, Key: "sk-test-1", Enabled: true}}, up.URL)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan *store.RequestRecord, 1)
	go func() {
		rec, _ := h.srv.ReplayRequest(ctx, store.BodyRecord{ID: "x", Path: "/v1/chat/completions", Method: "POST",
			RouteModel: "open-design/deepseek-v4.1-flash", RequestJSON: []byte(`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"x"}]}`)})
		done <- rec
	}()
	select {
	case <-started:
	case rec := <-done:
		t.Fatalf("ended before the provider was asked: %+v", rec)
	}
	cancel()
	select {
	case rec := <-done:
		if rec.Status != 499 {
			t.Errorf("status %d, want 499", rec.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the replay goes on after its page was closed")
	}
}
