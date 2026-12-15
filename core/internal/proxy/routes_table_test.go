package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// pathFake records every upstream request (method + path) and answers 200
// with okChat for any path under /v1/. It is keyed by nothing: one account.
type pathFake struct {
	mu    sync.Mutex
	paths []string // "METHOD path"
}

func newPathFake(t *testing.T) (*httptest.Server, *pathFake) {
	t.Helper()
	pf := &pathFake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		pf.mu.Lock()
		pf.paths = append(pf.paths, r.Method+" "+r.URL.Path)
		pf.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, okChat)
	}))
	t.Cleanup(srv.Close)
	return srv, pf
}

func (pf *pathFake) seen() []string {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	return append([]string(nil), pf.paths...)
}

// TestLegacyNoV1ProviderRoutes: every provider base URL, with and without the
// /v1 segment, reaches the same upstream endpoint with the /v1 prefix, and
// the inference endpoints keep answering 200 with the same body.
func TestLegacyNoV1ProviderRoutes(t *testing.T) {
	oc, ocPaths := newPathFake(t)
	od, odPaths := newPathFake(t)
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 200, body: commandStreamOK}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)

	h := newFailoverHarness(t, []config.Account{ocAccount("oc1"), odAccount("od1"), ccAccount("cc1")}, func(o *Options) {
		o.Client = upstream.New(oc.URL + "/zen/go")
		o.OpenDesign = upstream.NewOpenDesignClientWithClient(od.URL+"/v1", "", &http.Client{})
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})

	endpoints := []string{"chat/completions", "responses", "messages"}
	for _, ep := range endpoints {
		for _, base := range []string{"/opencode-go", "/open-design"} {
			// Legacy (no /v1) and current (/v1) forms must both answer 200.
			for _, form := range []string{"/" + ep, "/v1/" + ep} {
				status, body, _ := h.post(t, base+form, chatReq)
				if status != 200 {
					t.Fatalf("POST %s%s: status=%d body=%s", base, form, status, body)
				}
			}
		}
		// The unscoped /v1 surface stays the same.
		status, body, _ := h.post(t, "/v1/"+ep, chatReq)
		if status != 200 {
			t.Fatalf("POST /v1/%s: status=%d body=%s", ep, status, body)
		}
	}

	// Each upstream sees /v1/<endpoint>, never the bare legacy path.
	for _, got := range append(ocPaths.seen(), odPaths.seen()...) {
		if !strings.Contains(got, "/v1/") {
			t.Fatalf("upstream got a path without /v1: %q", got)
		}
	}
	if len(ocPaths.seen()) == 0 || len(odPaths.seen()) == 0 {
		t.Fatalf("expected OpenCode and Open-Design upstream hits, got oc=%v od=%v", ocPaths.seen(), odPaths.seen())
	}
}

// TestCommandCodeLegacyRoutes: the Command Code base URL answers without /v1.
func TestCommandCodeLegacyRoutes(t *testing.T) {
	cm := newCommandMock(t)
	cm.streamBy["sk-test-cc1"] = commandResult{status: 200, body: commandStreamOK}
	cmdSrv := httptest.NewServer(cm.handler())
	t.Cleanup(cmdSrv.Close)
	h := newFailoverHarness(t, []config.Account{ccAccount("cc1")}, func(o *Options) {
		o.Command = upstream.NewCommandClientWithClient(cmdSrv.URL, &http.Client{})
	})
	for _, path := range []string{"/commandcode/chat/completions", "/commandcode/v1/chat/completions"} {
		status, body, _ := h.post(t, path, chatReq)
		if status != 200 {
			t.Fatalf("POST %s: status=%d body=%s", path, status, body)
		}
	}
}

// TestUnknownPathNotForwarded: a path that is not a proxy route is answered
// locally with 404 and never reaches an upstream.
func TestUnknownPathNotForwarded(t *testing.T) {
	oc, pf := newPathFake(t)
	h := newFailoverHarness(t, []config.Account{ocAccount("oc1")}, func(o *Options) {
		o.Client = upstream.New(oc.URL)
	})
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, _ := http.NewRequest(method, h.ts.URL+"/zen-internal/x", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer sk-test-oc1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s /zen-internal/x: status=%d, want 404", method, resp.StatusCode)
		}
	}
	if got := pf.seen(); len(got) != 0 {
		t.Fatalf("unknown path reached upstream: %v", got)
	}
}

// TestInferenceRejectsGET: inference endpoints accept POST only.
func TestInferenceRejectsGET(t *testing.T) {
	oc, pf := newPathFake(t)
	h := newFailoverHarness(t, []config.Account{ocAccount("oc1")}, func(o *Options) {
		o.Client = upstream.New(oc.URL)
	})
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages", "/opencode-go/v1/chat/completions"} {
		req, _ := http.NewRequest(http.MethodGet, h.ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer sk-test-oc1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s: status=%d, want 405", path, resp.StatusCode)
		}
		if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
			t.Fatalf("GET %s: Allow=%q, want POST", path, allow)
		}
	}
	if got := pf.seen(); len(got) != 0 {
		t.Fatalf("GET inference reached upstream: %v", got)
	}
}

// TestUsageForwardedAsGET: GET /v1/usage is forwarded upstream with method GET.
func TestUsageForwardedAsGET(t *testing.T) {
	oc, pf := newPathFake(t)
	h := newFailoverHarness(t, []config.Account{ocAccount("oc1")}, func(o *Options) {
		o.Client = upstream.New(oc.URL)
	})
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+"/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer sk-test-oc1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	got := pf.seen()
	if len(got) != 1 || got[0] != "GET /v1/usage" {
		t.Fatalf("upstream saw %v (status %d), want [GET /v1/usage]", got, resp.StatusCode)
	}
}
