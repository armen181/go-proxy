package proxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func shorten(t *testing.T, p *time.Duration, v time.Duration) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// An error answer whose body never ends does not hold the request: after a
// short wait GoProxy goes on with what arrived.
func TestErrorBodyThatStalls(t *testing.T) {
	shorten(t, &errorBodyWait, 150*time.Millisecond)
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.Header.Get("Authorization"), "od2") {
			sse(false, rwText, rwStop, rwDone)(w, r)
			return
		}
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down","type":"rate_limit_error"}}`)
		w.(http.Flusher).Flush()
		<-stop
	}))
	defer srv.Close()
	defer close(stop)
	h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, func(o *Options) { odWire(srv.URL)(o) })
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	st, body, _, _ := quotaPost(t, h, ctx, true)
	if st != http.StatusOK || !strings.Contains(body, "hello") {
		t.Fatalf("status %d, %.200s", st, body)
	}
	if a, _ := h.reg.Get("od1"); a.CooldownUntil.IsZero() {
		t.Error("what arrived of the error was not used")
	}
}

// A translated answer is whole at [DONE], like a native one: a connection that
// breaks after it is no failure, and one that stays open is not waited for.
func TestTranslatedReplyEndsAtDone(t *testing.T) {
	route := replyRoute{"/opencode-go/v1/responses", `{"model":"kimi-k3","stream":true,"input":"hi"}`}
	stop := make(chan struct{})
	defer close(stop)
	for name, hf := range map[string]http.HandlerFunc{
		"cut": sse(true, rwText, rwStop, rwUsage, rwDone),
		"left open": func(w http.ResponseWriter, r *http.Request) {
			sse(false, rwText, rwStop, rwUsage, rwDone)(w, r)
			select {
			case <-stop:
			case <-r.Context().Done():
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": hf})
			h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+route.path, strings.NewReader(route.body))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			if err != nil || !strings.Contains(string(b), `"type":"response.completed"`) || strings.Contains(string(b), `"type":"response.failed"`) {
				t.Errorf("%v, %.600s", err, b)
			}
			if rec := waitRecord(t, st); rec.Error != "" || rec.Tokens.Input != 3 {
				t.Errorf("record: %q, %+v", rec.Error, rec.Tokens)
			}
		})
	}
}

// Without [DONE] a broken connection is still a failure.
func TestTranslatedReplyCutBeforeDone(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": sse(true, rwText)})
	h, _ := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	_, body, _ := h.post(t, "/opencode-go/v1/responses", `{"model":"kimi-k3","stream":true,"input":"hi"}`)
	if !strings.Contains(body, `"type":"response.failed"`) {
		t.Errorf("body = %.400s", body)
	}
}

// The Responses API counts the cached tokens inside input_tokens and names
// them in input_tokens_details.
func TestResponsesCachedTokens(t *testing.T) {
	end := strings.Replace(rwRespOK, `"input_tokens":3,`, `"input_tokens":100000,"input_tokens_details":{"cached_tokens":98000},`, 1)
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": sse(false, rwResp, rwRespTx, end)})
	h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	h.post(t, routeResp.path, routeResp.body)
	if tok := waitRecord(t, st).Tokens; tok.Input != 100000 || tok.Cached != 98000 || tok.Total != 100002 {
		t.Errorf("tokens = %+v", tok)
	}
}

// deafClient sends a request and never reads the answer.
func deafClient(t *testing.T) (h *failoverHarness, ended <-chan struct{}) {
	t.Helper()
	big := strings.Replace(rwText, "hello", strings.Repeat("x", 60000), 1)
	done := make(chan struct{})
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"oc1": func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		w.Header().Set("Content-Type", "text/event-stream")
		for r.Context().Err() == nil {
			if _, err := io.WriteString(w, big); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}})
	h, _ = replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	host := strings.TrimPrefix(h.ts.URL, "http://")
	c, err := net.Dial("tcp", host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_, _ = fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", routeChat.path, host, len(routeChat.body), routeChat.body)
	return h, done
}

func waitEnded(t *testing.T, h *failoverHarness, ended <-chan struct{}) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(4 * time.Second):
		t.Fatal("the request to the provider is still open")
	}
	for range 100 {
		if len(h.srv.ActiveRequests()) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the request is still listed as open")
}

// A client that keeps its connection but stops reading does not hold its
// request, and with it the account, for good.
func TestClientThatStopsReading(t *testing.T) {
	shorten(t, &clientStallMax, 300*time.Millisecond)
	h, ended := deafClient(t)
	waitEnded(t, h, ended)
}

func TestCancelEndsARequestNobodyReads(t *testing.T) {
	shorten(t, &cancelledWriteMax, 100*time.Millisecond)
	h, ended := deafClient(t)
	time.Sleep(700 * time.Millisecond) // the buffers are full, and GoProxy waits for the client
	list := h.srv.ActiveRequests()
	if len(list) != 1 || !h.srv.CancelActive(list[0].ID) {
		t.Fatalf("open requests = %+v", list)
	}
	waitEnded(t, h, ended)
}

type deadlineWriter struct {
	*httptest.ResponseRecorder
	at chan time.Time
}

func (d deadlineWriter) SetWriteDeadline(t time.Time) error { d.at <- t; return nil }

// After a Cancel, what is still written does not get the long limit back.
func TestCancelledRequestKeepsTheShortLimit(t *testing.T) {
	d := deadlineWriter{httptest.NewRecorder(), make(chan time.Time, 9)}
	ctx, cancel := context.WithCancel(context.Background())
	w, stop := limitWrites(ctx, d)
	defer stop()
	_, _ = io.WriteString(w, "a")
	if left := time.Until(<-d.at); left < clientStallMax-time.Minute {
		t.Errorf("limit of a write = %v", left)
	}
	cancel()
	if left := time.Until(<-d.at); left > cancelledWriteMax {
		t.Errorf("limit after the cancel = %v", left)
	}
	_, _ = io.WriteString(w, "b")
	if len(d.at) != 0 {
		t.Errorf("the write set a new limit: %v", time.Until(<-d.at))
	}
}
