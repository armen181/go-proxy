package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// With "save request bodies" on, a large request leaves GoProxy before its body
// is searched for secrets and written. It used to wait a second and more.
func TestSavingTheBodyDoesNotDelayTheRequest(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	// A body that is still being stored: the next one would wait for it.
	release, arrived := make(chan struct{}), make(chan struct{}, 1)
	st.QueueBody(store.BodyRecord{ID: "before", Time: time.Now(), RequestJSON: []byte("{}")}, func(*store.BodyRecord) { <-release })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodPost {
			arrived <- struct{}{}
		}
		_, _ = io.WriteString(w, okChat)
	}))
	t.Cleanup(srv.Close)
	cfg := config.New()
	cfg.Settings.CaptureBodies = true
	h := newFailoverHarness(t, []config.Account{odAccount("a")}, func(o *Options) {
		odWire(srv.URL)(o)
		o.Store = st
		o.Live = func() *config.Config { return cfg }
	})
	secret := "sk-test-" + strings.Repeat("a", 30)
	go func() {
		resp, err := http.Post(h.ts.URL+odStream.path, "application/json", strings.NewReader(chatWith("deepseek-v4.1-flash", "sys", "my key is "+secret, false)))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the request waits for its body to be stored")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for len(recent(t, st)) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	recs := recent(t, st)
	if len(recs) != 1 || !recs[0].Captured {
		t.Fatalf("records = %+v, want one with its body", recs)
	}
	b, ok := st.GetBody(recs[0].ID)
	if !ok || !b.Redacted || strings.Contains(string(b.RequestJSON), secret) || !strings.Contains(string(b.RequestJSON), "my key is") {
		t.Fatalf("stored body (found %v, redacted %v): %s", ok, b.Redacted, b.RequestJSON)
	}
}
