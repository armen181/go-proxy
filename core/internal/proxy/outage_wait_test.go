package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// outageKnobs makes the waits short. The other tests of the package run with
// the waits off (see init).
func outageKnobs(t *testing.T) {
	t.Helper()
	oldPauses := outagePauses
	outagePauses = []time.Duration{5 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond}
	t.Cleanup(func() { outagePauses = oldPauses })
	for p, v := range map[*time.Duration]time.Duration{&outageMax: 3 * time.Second, &outageTunnelMax: time.Second, &outageNoteAfter: time.Hour} {
		old := *p
		*p = v
		t.Cleanup(func() { *p = old })
	}
}

func init() { outagePauses = nil }

func recent(t *testing.T, st *store.Store) []store.RequestRecord {
	t.Helper()
	recs, err := st.Recent(1)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// brokenUpstream drops the connection of the first n requests without an
// answer, then answers.
func brokenUpstream(t *testing.T, n int32, answer http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) <= n {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			}
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

var odStream = replyRoute{"/open-design/v1/chat/completions", `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`}

// One account, and its connection breaks before any answer: the request is
// sent again and the client never notices.
func TestBrokenConnectionIsRepeatedOnTheSameAccount(t *testing.T) {
	outageKnobs(t)
	srv, hits := brokenUpstream(t, 2, sse(false, rwText, rwStop, rwDone))
	h, st := replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
	status, body, _ := h.post(t, odStream.path, odStream.body)
	if status != 200 || body != rwText+rwStop+rwDone || hits.Load() != 3 {
		t.Fatalf("status %d after %d tries, body %q", status, hits.Load(), body)
	}
	if recs := recent(t, st); len(recs) != 1 || len(recs[0].Tries) != 3 || recs[0].Status != 200 {
		t.Errorf("record = %+v, want one request with its three tries", recs)
	}

	srv, hits = brokenUpstream(t, 1, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, okChat) })
	h, _ = replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
	if status, body, _ = h.post(t, odStream.path, chatReq); status != 200 || hits.Load() != 2 {
		t.Fatalf("without streaming: status %d after %d tries, body %q", status, hits.Load(), body)
	}
}

// A connection that breaks every time ends with the error, after a few tries.
func TestBrokenConnectionIsNotRepeatedForever(t *testing.T) {
	outageKnobs(t)
	srv, hits := brokenUpstream(t, 1000, nil)
	h, _ := replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
	status, body, _ := h.post(t, odStream.path, odStream.body)
	if status != http.StatusBadGateway || !strings.Contains(body, "upstream request failed") {
		t.Fatalf("status %d body %q", status, body)
	}
	if got := hits.Load(); got != int32(1+outageSentMax) {
		t.Errorf("%d tries, want %d", got, 1+outageSentMax)
	}
}

// An outage that does not end is reported when the time is up.
func TestOutageWaitHasAnEnd(t *testing.T) {
	outageKnobs(t)
	outageMax = 300 * time.Millisecond
	h, _ := replyHarness(t, []config.Account{odAccount("a")}, "http://127.0.0.1:1")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second) // each try has the dial's own two repeats
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+odStream.path, strings.NewReader(odStream.body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("HTTP %d, want 502", resp.StatusCode)
	}
}

// No connection at all (the internet is gone): the request waits until the
// provider can be reached again, however many tries that takes.
func TestOutageWaitsForTheConnection(t *testing.T) {
	outageKnobs(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	h, _ := replyHarness(t, []config.Account{odAccount("a")}, "http://"+addr)
	back := make(chan error, 1)
	time.AfterFunc(1500*time.Millisecond, func() {
		ln, err := net.Listen("tcp", addr)
		back <- err
		if err == nil {
			srv := &http.Server{Handler: sse(false, rwText, rwStop, rwDone)}
			t.Cleanup(func() { _ = srv.Close() })
			_ = srv.Serve(ln)
		}
	})
	status, body, _ := h.post(t, odStream.path, odStream.body)
	if err := <-back; err != nil {
		t.Skipf("the port was taken meanwhile: %v", err)
	}
	if status != 200 || body != rwText+rwStop+rwDone {
		t.Fatalf("status %d body %q", status, body)
	}
}

// A provider that is down for a moment (502, 503, 504) is asked again; its own
// error reaches the client only when it stays down. Other errors go out at once.
func TestTemporaryServerErrorIsWaitedOut(t *testing.T) {
	outageKnobs(t)
	for _, c := range []struct {
		name         string
		code, fails  int
		status, hits int
	}{
		{"503 passes by", 503, 2, 200, 3},
		{"502 passes by", 502, 1, 200, 2},
		{"521 passes by", 521, 1, 200, 2},
		{"503 stays", 503, 1000, 503, 1 + outageSentMax},
		{"500 is no outage", 500, 1000, 500, 1},
		{"400 is no outage", 400, 1000, 400, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if int(hits.Add(1)) <= c.fails {
					w.WriteHeader(c.code)
					_, _ = io.WriteString(w, `{"error":{"message":"the provider's words"}}`)
					return
				}
				sse(false, rwText, rwStop, rwDone)(w, r)
			}))
			t.Cleanup(srv.Close)
			h, _ := replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
			status, body, _ := h.post(t, odStream.path, odStream.body)
			if status != c.status || int(hits.Load()) != c.hits {
				t.Fatalf("status %d after %d tries, want %d after %d; body %q", status, hits.Load(), c.status, c.hits, body)
			}
			if c.status != 200 && !strings.Contains(body, "the provider's words") {
				t.Errorf("body = %q, want the provider's own error", body)
			}
		})
	}
}

// A VPN tunnel that is still starting holds the request, never sends it
// directly.
func TestRequestWaitsForItsTunnel(t *testing.T) {
	outageKnobs(t)
	fake, hits, _ := keyedFake(t, map[string]fakeReply{"sk-test-a": {Status: 200, Body: okChat}})
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, okChat)
	}))
	t.Cleanup(tunnel.Close)
	u, _ := url.Parse(tunnel.URL)
	up := time.Now().Add(150 * time.Millisecond)
	a := odAccount("a")
	a.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: "client\n"}
	h := newFailoverHarness(t, []config.Account{a}, func(o *Options) {
		odWire(fake.URL)(o)
		o.VPNProxy = func(string) (*url.URL, bool) { return u, time.Now().After(up) }
	})
	if status, body, _ := h.post(t, odStream.path, chatReq); status != 200 || hits("sk-test-a") != 0 {
		t.Fatalf("status %d, sent directly %d times, body %q", status, hits("sk-test-a"), body)
	}
}

// The wait ends with the client.
func TestOutageWaitEndsWhenTheClientLeaves(t *testing.T) {
	outageKnobs(t)
	outagePauses, outageMax = []time.Duration{10 * time.Second}, time.Minute
	srv, hits := brokenUpstream(t, 1000, nil)
	h, st := replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+odStream.path, strings.NewReader(odStream.body))
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatalf("HTTP %d, want to be still waiting", resp.StatusCode)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(recent(t, st)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if recs := recent(t, st); len(recs) != 1 || recs[0].Status != 499 || hits.Load() != 1 {
		t.Fatalf("records %+v after %d tries, want one that says the client left", recs, hits.Load())
	}
}

// A stop of GoProxy does not wait for the outage: the client is told to retry.
func TestOutageWaitEndsWithGoProxy(t *testing.T) {
	outageKnobs(t)
	outagePauses, outageMax = []time.Duration{10 * time.Second}, time.Minute
	srv, _ := brokenUpstream(t, 1000, nil)
	h, _ := replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
	time.AfterFunc(150*time.Millisecond, h.srv.BeginShutdown)
	start := time.Now()
	status, body, _ := h.post(t, odStream.path, odStream.body)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "goproxy_restarting") || time.Since(start) > 5*time.Second {
		t.Fatalf("status %d after %s, body %q", status, time.Since(start), body)
	}
}

// A longer outage is explained in the chat, once.
func TestLongOutageIsExplained(t *testing.T) {
	outageKnobs(t)
	outageNoteAfter = time.Millisecond // from the first pause on
	srv, _ := brokenUpstream(t, 3, sse(false, rwText, rwStop, rwDone))
	h, _ := replyHarness(t, []config.Account{odAccount("a")}, srv.URL)
	status, body, _ := h.post(t, odStream.path, odStream.body)
	if status != 200 || strings.Count(body, "GoProxy:") != 1 || !strings.HasSuffix(body, rwText+rwStop+rwDone) {
		t.Fatalf("status %d body %q", status, body)
	}
	sseEvents(t, body)
}

func lifeKnobs(t *testing.T, after, every time.Duration) {
	t.Helper()
	oldA, oldE := signOfLifeAfter, signOfLifeEvery
	signOfLifeAfter, signOfLifeEvery = after, every
	t.Cleanup(func() { signOfLifeAfter, signOfLifeEvery = oldA, oldE })
}

// opencode and DSH leave after 5 minutes without an answer. A stream that
// takes long gets its headers and empty events before that, then the answer.
func TestSlowProviderGivesASignOfLife(t *testing.T) {
	if signOfLifeAfter > 4*time.Minute || signOfLifeAfter < time.Minute {
		t.Errorf("sign of life after %s, want well before 5 minutes, but no sooner than needed", signOfLifeAfter)
	}
	lifeKnobs(t, 60*time.Millisecond, 30*time.Millisecond)
	for _, route := range []struct {
		replyRoute
		answer string
	}{{routeChat, rwText + rwStop + rwDone}, {routeMessages, rwMsg + rwMsgTxt + rwMsgEnd}, {routeResp, rwResp + rwRespTx + rwRespOK}} {
		srv, hits := replyFake(t, map[string]http.HandlerFunc{"a": func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(400 * time.Millisecond)
			sse(false, route.answer)(w, r)
		}})
		h, _ := replyHarness(t, []config.Account{ocAccount("a")}, srv.URL)
		start := time.Now()
		resp, err := http.Post(h.ts.URL+route.path, "application/json", strings.NewReader(route.body))
		if err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); resp.StatusCode != 200 || d > 300*time.Millisecond || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Errorf("%s: HTTP %d after %s, want the headers before the answer", route.path, resp.StatusCode, d)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		body := string(b)
		if n := len(sseEvents(t, strings.TrimSuffix(body, route.answer))); n < 3 || !strings.HasSuffix(body, route.answer) || hits["a"].Load() != 1 {
			t.Errorf("%s: %d empty events, body %q", route.path, n, body)
		}
	}
}

// An error after the sign of life arrives as one event of the client's format.
func TestErrorAfterTheSignOfLife(t *testing.T) {
	lifeKnobs(t, 30*time.Millisecond, 30*time.Millisecond)
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"a": func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		http.Error(w, `{"error":{"message":"the provider's words"}}`, http.StatusInternalServerError)
	}})
	h, _ := replyHarness(t, []config.Account{ocAccount("a")}, srv.URL)
	status, body, _ := h.post(t, routeChat.path, routeChat.body)
	evs := sseEvents(t, body)
	if status != 200 || len(evs) < 2 || !strings.Contains(evs[len(evs)-1], "the provider's words") {
		t.Fatalf("status %d body %q", status, body)
	}
}

// A fast answer and a request without streaming stay as they were.
func TestNoSignOfLifeWithoutNeed(t *testing.T) {
	lifeKnobs(t, 50*time.Millisecond, 10*time.Millisecond)
	slow := func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(150 * time.Millisecond)
		_, _ = io.WriteString(w, okChat)
	}
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"a": slow, "b": func(w http.ResponseWriter, _ *http.Request) {
		sse(false, rwText)(w, nil)
		time.Sleep(150 * time.Millisecond) // the stream has begun: nothing may come between
		_, _ = io.WriteString(w, rwStop+rwDone)
	}})
	h, _ := replyHarness(t, []config.Account{ocAccount("a")}, srv.URL)
	if status, body, _ := h.post(t, routeChat.path, `{"model":"kimi-k3","messages":[{"role":"user","content":"hi"}]}`); status != 200 || strings.Contains(body, "data:") {
		t.Errorf("without streaming: status %d body %q", status, body)
	}
	h, _ = replyHarness(t, []config.Account{ocAccount("b")}, srv.URL)
	if _, body, _ := h.post(t, routeChat.path, routeChat.body); body != rwText+rwStop+rwDone {
		t.Errorf("fast stream: body %q", body)
	}
}

// The limit for the first content begins with the provider's answer. A long
// upload or a long wait for the headers does not use it up.
func TestLateHeadersDoNotUseUpTheContentLimit(t *testing.T) {
	old := upstreamFirstContent
	upstreamFirstContent = 300 * time.Millisecond
	t.Cleanup(func() { upstreamFirstContent = old })
	srv, hits := replyFake(t, map[string]http.HandlerFunc{"a": func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		sse(false, rwRole)(w, nil)
		time.Sleep(120 * time.Millisecond) // longer than the transport reads on after a close
		_, _ = io.WriteString(w, rwText+rwStop+rwDone)
	}})
	h, _ := replyHarness(t, []config.Account{ocAccount("a")}, srv.URL)
	status, body, _ := h.post(t, routeChat.path, routeChat.body)
	if status != 200 || body != rwRole+rwText+rwStop+rwDone || hits["a"].Load() != 1 {
		t.Fatalf("status %d after %d tries, body %q", status, hits["a"].Load(), body)
	}
}

// Writes of the request itself end the sign of life for good: nothing can come
// between two of its events.
func TestSignOfLifeStopsWithTheFirstWrite(t *testing.T) {
	lifeKnobs(t, 0, time.Millisecond)
	for range 50 {
		rec := httptest.NewRecorder()
		hw := &holdableWriter{ResponseWriter: rec, protocol: "chat"}
		hw.keepOpen("m", time.Now())
		time.Sleep(2 * time.Millisecond)
		hw.Header().Set("X-Test", "1")
		if hw.beat != nil {
			t.Fatal("still running after the request asked for the headers")
		}
		_, _ = io.WriteString(hw, "data: 1\n\n")
		n := rec.Body.Len()
		time.Sleep(3 * time.Millisecond)
		if rec.Body.Len() != n {
			t.Fatal("an empty event was written after the reply had begun")
		}
		sc := bufio.NewScanner(strings.NewReader(rec.Body.String()))
		for sc.Scan() {
			if l := sc.Text(); l != "" && !strings.HasPrefix(l, "data: ") {
				t.Fatalf("broken line %q", l)
			}
		}
	}
}

func TestOutageKind(t *testing.T) {
	dial := &net.OpError{Op: "dial", Err: errors.New("i/o timeout")}
	for _, c := range []struct {
		err     error
		reached bool
	}{{dial, false}, {&net.OpError{Op: "dial", Err: &net.DNSError{Err: "Temporary failure in name resolution"}}, false},
		{errEgressUnavailable, false}, {errors.New("unexpected EOF"), true}, {&net.OpError{Op: "read", Err: errors.New("connection reset by peer")}, true}} {
		if got := reachedProvider(c.err); got != c.reached {
			t.Errorf("reachedProvider(%v) = %v", c.err, got)
		}
	}
}
