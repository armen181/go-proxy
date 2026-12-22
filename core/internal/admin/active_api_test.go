package admin

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestActiveRequestsAPIEmptyAndUnknown(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// Read with the device/operator auth: empty list is valid.
	resp := authReq(t, http.MethodGet, ts.URL+"/api/requests/active", testToken, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET active status = %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = authReq(t, http.MethodPost, ts.URL+"/api/requests/active/nope/cancel", testToken, map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("cancel unknown status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
	resp = authReq(t, http.MethodPost, ts.URL+"/api/requests/active/nope/resume", testToken, map[string]any{})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("resume unknown status = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

// An open web UI or tray must not hold up a stop of GoProxy.
func TestEventStreamsEndOnShutdown(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	hs := &http.Server{Handler: srv.Handler()}
	hs.RegisterOnShutdown(srv.EndEvents)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = hs.Serve(ln) }()
	resp := authReq(t, http.MethodGet, "http://"+ln.Addr().String()+"/api/events", testToken, nil)
	defer resp.Body.Close()
	if _, err := resp.Body.Read(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := hs.Shutdown(ctx); err != nil {
		t.Errorf("the open event stream blocked the shutdown: %v", err)
	}
	srv.EndEvents() // again is harmless
}
