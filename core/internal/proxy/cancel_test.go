package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

// waitActive waits until the only open request is in the phase.
func waitActive(t *testing.T, h *failoverHarness, phase string) ActiveRequest {
	t.Helper()
	var last []ActiveRequest
	for range 200 {
		if last = h.srv.ActiveRequests(); len(last) == 1 && last[0].Phase == phase {
			return last[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no request reached %q: %+v", phase, last)
	return ActiveRequest{}
}

// cancelIn sends a request, presses Cancel once it is in the phase, and
// returns what the client got.
func cancelIn(t *testing.T, h *failoverHarness, path, body, phase string) postResult {
	t.Helper()
	out := make(chan postResult, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/open-design/v1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-opencode-session-id", "ses_cancel")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- postResult{body: err.Error()}
			return
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			b = append(b, "read error: "+err.Error()...)
		}
		out <- postResult{status: resp.StatusCode, body: string(b), header: resp.Header}
	}()
	id := waitActive(t, h, phase).ID
	if !h.srv.CancelActive(id) {
		t.Fatal("CancelActive returned false")
	}
	select {
	case r := <-out:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("the client still waits after Cancel")
		return postResult{}
	}
}

// wantCancelled checks the client's answer: an error it does not repeat by
// itself, saying who ended the request, and the record of it.
func wantCancelled(t *testing.T, protocol string, stream bool, r postResult, rec store.RequestRecord) {
	t.Helper()
	if rec.Status != 499 || rec.Error != "cancelled in GoProxy" {
		t.Errorf("record: status %d, error %q", rec.Status, rec.Error)
	}
	last := r.body
	if stream {
		if r.status != http.StatusOK {
			t.Fatalf("status %d on a stream that had started: %s", r.status, r.body)
		}
		events := sseEvents(t, r.body)
		last = events[len(events)-1]
	} else if r.status != 499 || r.header.Get("Retry-After") != "" {
		t.Errorf("status %d, Retry-After %q; want 499 and none", r.status, r.header.Get("Retry-After"))
	}
	type apiError struct{ Type, Code, Message string }
	var e struct {
		Type     string
		Error    apiError
		Response struct {
			Status string
			Error  apiError
		}
	}
	if err := json.Unmarshal([]byte(last), &e); err != nil {
		t.Fatalf("%v in the last part of %q", err, r.body)
	}
	switch {
	case stream && protocol == "responses":
		// Codex repeats every failed response except this one.
		if e.Type != "response.failed" || e.Response.Status != "failed" || e.Response.Error.Code != "invalid_prompt" ||
			!strings.Contains(e.Response.Error.Message, "cancelled in GoProxy") {
			t.Errorf("last event: %s", last)
		}
	default:
		if e.Error.Type != "invalid_request_error" || !strings.Contains(e.Error.Message, "cancelled in GoProxy") {
			t.Errorf("last event: %s", last)
		}
		if protocol == "messages" && e.Type != "error" {
			t.Errorf("not an Anthropic error: %s", last)
		}
	}
}

func hang(w http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}
}

var cancelBodies = []struct{ protocol, path, stream, plain string }{
	{"chat", "/chat/completions",
		`{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`},
	{"messages", "/messages",
		`{"model":"deepseek-v4.1-flash","stream":true,"max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"deepseek-v4.1-flash","max_tokens":9,"messages":[{"role":"user","content":"hi"}]}`},
	{"responses", "/responses",
		`{"model":"deepseek-v4.1-flash","stream":true,"input":"hi"}`,
		`{"model":"deepseek-v4.1-flash","input":"hi"}`},
}

func TestCancelBeforeTheFirstToken(t *testing.T) {
	for _, tc := range cancelBodies {
		for _, body := range []string{tc.stream, tc.plain} {
			t.Run(tc.protocol, func(t *testing.T) {
				srv, hits := replyFake(t, map[string]http.HandlerFunc{"od1": hang, "od2": hang})
				h, st := replyHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, srv.URL)
				r := cancelIn(t, h, tc.path, body, "waiting_first_token")
				wantCancelled(t, tc.protocol, false, r, waitRecord(t, st))
				if hits["od1"].Load()+hits["od2"].Load() != 1 {
					t.Error("another account was asked after Cancel")
				}
				for _, a := range h.reg.List() {
					if !a.CooldownUntil.IsZero() {
						t.Errorf("account %s was benched for a cancelled request", a.ID)
					}
				}
			})
		}
	}
}

func TestCancelMidAnswer(t *testing.T) {
	half := chatDelta + "\n\n" + strings.Replace(chatDelta, `"hi"`, `"wo"`, 1) + "\n" // no blank line yet
	for _, tc := range cancelBodies {
		t.Run(tc.protocol, func(t *testing.T) {
			first := half
			if tc.protocol == "messages" {
				first = "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n"
			}
			srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": func(w http.ResponseWriter, r *http.Request) {
				sse(false, first)(w, r)
				hang(w, r)
			}})
			h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
			r := cancelIn(t, h, tc.path, tc.stream, "streaming")
			if !strings.Contains(r.body, "hi") {
				t.Errorf("the text before Cancel is gone: %s", r.body)
			}
			if n := strings.Count(r.body, `"error"`) - strings.Count(r.body, `"type":"error"`); n != 1 {
				t.Errorf("%d errors, want only the one about Cancel: %s", n, r.body)
			}
			wantCancelled(t, tc.protocol, true, r, waitRecord(t, st))
		})
	}
}

func TestCancelDuringAQuotaWait(t *testing.T) {
	for _, tc := range cancelBodies {
		for _, stream := range []bool{true, false} {
			t.Run(tc.protocol, func(t *testing.T) {
				srv, hits := replyFake(t, map[string]http.HandlerFunc{"od1": hang})
				h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
				bus := NewEventBus()
				h.srv.opts.Bus = bus
				h.reg.MarkBenched("od1", time.Now().Add(time.Hour), "", "quota exhausted")
				body := tc.plain
				if stream {
					body = tc.stream
				}
				r := cancelIn(t, h, tc.path, body, "quota_wait")
				rec := waitRecord(t, st)
				wantCancelled(t, tc.protocol, stream, r, rec)
				if hits["od1"].Load() != 0 {
					t.Error("the account was asked")
				}
			})
		}
	}
}

// The same when the limit shows only after the request was sent.
func TestCancelAfterTheAccountRanOut(t *testing.T) {
	srv, hits := replyFake(t, map[string]http.HandlerFunc{"od1": func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, odInsufficientAt(time.Now().Add(time.Hour)))
	}})
	h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
	r := cancelIn(t, h, "/chat/completions", cancelBodies[0].plain, "quota_wait")
	rec := waitRecord(t, st)
	wantCancelled(t, "chat", false, r, rec)
	if hits["od1"].Load() != 1 || len(rec.Tries) != 1 {
		t.Errorf("%d requests, %d tries; want 1 and 1", hits["od1"].Load(), len(rec.Tries))
	}
}

func TestCancelDuringAPeakPause(t *testing.T) {
	old := peakKeepAlive
	peakKeepAlive = 20 * time.Millisecond
	t.Cleanup(func() { peakKeepAlive = old })
	for _, tc := range cancelBodies {
		for _, stream := range []bool{true, false} {
			t.Run(tc.protocol, func(t *testing.T) {
				srv, hits := replyFake(t, map[string]http.HandlerFunc{"od1": hang})
				h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
				reg := sessions.New("")
				h.srv.opts.Sessions = reg
				h.srv.opts.PeakSchedule = func() peak.Schedule { return alwaysPeak(t) }
				reg.Observe(sessions.Request{ID: "ses_cancel", Model: "deepseek-v4.1-flash", Time: time.Now()})
				reg.SetPausePeak("ses_cancel", true)
				body := tc.plain
				if stream {
					body = tc.stream
				}
				r := cancelIn(t, h, tc.path, body, "paused_peak")
				wantCancelled(t, tc.protocol, stream, r, waitRecord(t, st))
				if hits["od1"].Load() != 0 {
					t.Error("the account was asked")
				}
			})
		}
	}
}

// A client that leaves is neither a success nor a rate limit.
func TestLeavingIsRecordedAsLeaving(t *testing.T) {
	srv, _ := replyFake(t, map[string]http.HandlerFunc{"od1": func(w http.ResponseWriter, r *http.Request) {
		sse(false, chatDelta+"\n\n")(w, r)
		hang(w, r)
	}})
	h, st := replyHarness(t, []config.Account{odAccount("od1")}, srv.URL)
	readUntilThenLeave(t, h.ts.URL+"/open-design/v1/chat/completions", cancelBodies[0].stream, "hi")
	if rec := waitRecord(t, st); rec.Status != 499 || rec.Error != errClientLeft.Error() {
		t.Errorf("status %d, error %q; want 499 and %q", rec.Status, rec.Error, errClientLeft)
	}
}
