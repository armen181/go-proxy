package proxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A peak-paused stream held open is told GoProxy is restarting (a retryable
// error event) instead of being cut silently on shutdown.
func TestShutdownEndsHeldPeakStreamWithRetryableError(t *testing.T) {
	h, reg, _ := peakHarness(t, alwaysPeak(t))
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	sessionPost(t, h.ts.URL, "ses_sd", "", body)
	reg.SetPausePeak("ses_sd", true)
	done := make(chan string, 1)
	go func() {
		_, b, _ := sessionPost(t, h.ts.URL, "ses_sd", "", body)
		done <- b
	}()
	waitSessionPaused(t, reg, "ses_sd")
	h.srv.BeginShutdown()
	select {
	case out := <-done:
		if !strings.Contains(out, "GoProxy is restarting") || !strings.Contains(out, "server_error") {
			t.Fatalf("shutdown event missing: %s", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("held peak stream did not end on shutdown")
	}
}

// A request held for peak hours before headers were sent gets a retryable 503
// on shutdown.
func TestShutdownEndsPlainPeakHoldWithRetryable503(t *testing.T) {
	h, reg, f := peakHarness(t, alwaysPeak(t))
	old := peakHoldMax
	peakHoldMax = 10 * time.Second
	t.Cleanup(func() { peakHoldMax = old })
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", false)
	sessionPost(t, h.ts.URL, "ses_sd2", "", body)
	reg.SetPausePeak("ses_sd2", true)
	before := f.count()
	type res struct {
		status int
		body   string
		hdr    http.Header
	}
	done := make(chan res, 1)
	go func() {
		status, b, hdr := sessionPost(t, h.ts.URL, "ses_sd2", "", body)
		done <- res{status, b, hdr}
	}()
	time.Sleep(100 * time.Millisecond)
	h.srv.BeginShutdown()
	select {
	case r := <-done:
		if r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "restarting") ||
			r.hdr.Get("Retry-After") == "" {
			t.Fatalf("status=%d retry=%q body=%s, want retryable 503", r.status, r.hdr.Get("Retry-After"), r.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("plain peak hold did not end on shutdown")
	}
	if f.count() != before {
		t.Fatalf("provider was called during the hold: %d", f.count()-before)
	}
}

// A quota-wait stream gets the retryable error event in its SSE stream.
func TestShutdownEndsQuotaWaitStreamWithRetryableError(t *testing.T) {
	h, _ := quotaHarness(t, -1, nil)
	benchFor(h, time.Hour)
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(chatWith("deepseek-v4.1-flash", "sys", "work", true)))
	req.Header.Set("Content-Type", "application/json")
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()
	var resp *http.Response
	select {
	case resp = <-respCh:
	case err := <-errCh:
		t.Fatalf("request: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("quota wait stream did not start")
	}
	defer resp.Body.Close()
	// Wait until the notice was written, then shut down.
	buf := make([]byte, 1)
	_, _ = resp.Body.Read(buf)
	h.srv.BeginShutdown()
	rest, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	out := string(buf) + string(rest)
	if !strings.Contains(out, "GoProxy is restarting") || !strings.Contains(out, "server_error") {
		t.Fatalf("shutdown event missing in quota-wait stream: %s", out)
	}
}

// A non-streaming quota wait gets a retryable 503 at once on shutdown.
func TestShutdownEndsQuotaWaitPlainRequestWith503(t *testing.T) {
	h, _ := quotaHarness(t, -1, nil)
	benchFor(h, time.Hour)
	done := make(chan struct {
		status int
		body   string
		hdr    http.Header
	}, 1)
	go func() {
		status, body, hdr, _ := quotaPost(t, h, context.Background(), false)
		done <- struct {
			status int
			body   string
			hdr    http.Header
		}{status, body, hdr}
	}()
	time.Sleep(100 * time.Millisecond)
	h.srv.BeginShutdown()
	select {
	case r := <-done:
		if r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "restarting") || r.hdr.Get("Retry-After") == "" {
			t.Fatalf("status=%d retry=%q body=%s, want retryable 503", r.status, r.hdr.Get("Retry-After"), r.body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quota wait did not end on shutdown")
	}
}
