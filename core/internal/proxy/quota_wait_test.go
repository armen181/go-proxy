package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// quotaFake is an Open-Design stand-in whose reply is chosen per call: reply(n)
// gets the 1-based number of the call.
type quotaFake struct {
	mu    sync.Mutex
	hits  int
	reply func(n int) (status int, body string)
}

func (f *quotaFake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		f.mu.Lock()
		f.hits++
		n := f.hits
		f.mu.Unlock()
		status, body := http.StatusOK, ""
		if f.reply != nil {
			status, body = f.reply(n)
		}
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for _, part := range []string{"hel", "lo"} {
			fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", part)
			if fl != nil {
				fl.Flush()
			}
		}
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *quotaFake) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits }

// quotaHarness is one Open-Design account behind a fake. waitHours < 0 keeps
// the default setting; the timing knobs are short so the tests run fast.
func quotaHarness(t *testing.T, waitHours int, reply func(n int) (int, string)) (*failoverHarness, *quotaFake) {
	t.Helper()
	for p, v := range map[*time.Duration]time.Duration{&quotaRecheck: 20 * time.Millisecond, &quotaKeepAlive: 40 * time.Millisecond, &quotaHoldMax: 2 * time.Second} {
		old := *p
		*p = v
		t.Cleanup(func() { *p = old })
	}
	f := &quotaFake{reply: reply}
	srv := f.server(t)
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, func(o *Options) {
		odWire(srv.URL)(o)
		if waitHours >= 0 {
			cfg := config.New()
			cfg.Settings.QuotaWaitHours = &waitHours
			o.Live = func() *config.Config { return cfg }
		}
	})
	return h, f
}

func benchFor(h *failoverHarness, d time.Duration) {
	h.reg.MarkBenched("od1", time.Now().Add(d), quota.WindowRolling, "quota exhausted")
}

func quotaPost(t *testing.T, h *failoverHarness, ctx context.Context, stream bool) (int, string, http.Header, time.Duration) {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(chatWith("deepseek-v4.1-flash", "sys", "work", stream)))
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error(), nil, time.Since(start)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header, time.Since(start)
}

// opencode's main requests stream. With every account out of quota for a
// short while, the reply waits: 200 and SSE headers at once, a note that says
// when it continues, keep-alive data chunks, then the model's answer on the same
// stream. The provider is asked once, when the account is back.
func TestQuotaWaitHoldsStreamThenContinues(t *testing.T) {
	h, f := quotaHarness(t, -1, nil)
	benchFor(h, 400*time.Millisecond)
	status, body, hdr, took := quotaPost(t, h, context.Background(), true)
	if status != 200 || !strings.Contains(hdr.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d, content type %q: %s", status, hdr.Get("Content-Type"), body)
	}
	if !strings.Contains(body, "out of quota") || !strings.Contains(body, "continues by itself") {
		t.Fatalf("no note for opencode in the stream: %s", body)
	}
	if !strings.Contains(body, "chatcmpl-goproxy-keepalive") {
		t.Fatalf("no keep-alive data chunk: %s", body)
	}
	if i, j := strings.Index(body, "out of quota"), strings.Index(body, `"hel"`); j < 0 || j < i || !strings.Contains(body, "[DONE]") {
		t.Fatalf("the answer must follow the note on the same stream: %s", body)
	}
	if took < 350*time.Millisecond {
		t.Fatalf("answered after %v, before the account was back", took)
	}
	if f.count() != 1 {
		t.Fatalf("provider asked %d times, want 1 (not while benched)", f.count())
	}
}

// A request without streaming waits too, up to quotaHoldMax, and then gets the
// answer like any other request.
func TestQuotaWaitHoldsPlainRequestThenAnswers(t *testing.T) {
	h, f := quotaHarness(t, -1, nil)
	benchFor(h, 300*time.Millisecond)
	status, body, _, took := quotaPost(t, h, context.Background(), false)
	if status != 200 || took < 250*time.Millisecond || f.count() != 1 {
		t.Fatalf("status %d after %v, %d provider calls: %s", status, took, f.count(), body)
	}
}

// Past quotaHoldMax, a request without streaming gets the 429 with the real
// wait in Retry-After; it is never sent to the benched account.
func TestQuotaWaitPlainRequestGivesUpAtHoldMax(t *testing.T) {
	h, f := quotaHarness(t, -1, nil)
	quotaHoldMax = 150 * time.Millisecond
	benchFor(h, time.Hour)
	status, body, hdr, took := quotaPost(t, h, context.Background(), false)
	if status != 429 || hdr.Get("Retry-After") == "" || f.count() != 0 {
		t.Fatalf("status %d, Retry-After %q, %d provider calls: %s", status, hdr.Get("Retry-After"), f.count(), body)
	}
	if took < 140*time.Millisecond || took > 3*time.Second {
		t.Fatalf("answered after %v, want about quotaHoldMax", took)
	}
}

// A limit that ends after the longest wait (settings.quotaWaitHours), such as
// a weekly window, is answered at once with the time it resets.
func TestQuotaWaitTooLongAnswersAtOnce(t *testing.T) {
	h, f := quotaHarness(t, 1, nil)
	benchFor(h, 3*time.Hour)
	status, body, hdr, took := quotaPost(t, h, context.Background(), true)
	if status != 429 || took > time.Second || f.count() != 0 {
		t.Fatalf("status %d after %v, %d provider calls: %s", status, took, f.count(), body)
	}
	if hdr.Get("Retry-After") == "" || !strings.Contains(body, "Next available") {
		t.Fatalf("the answer must say when it resets: Retry-After %q, %s", hdr.Get("Retry-After"), body)
	}
}

// quotaWaitHours 0 keeps the old behavior: 429 at once.
func TestQuotaWaitOffAnswersAtOnce(t *testing.T) {
	h, _ := quotaHarness(t, 0, nil)
	benchFor(h, 300*time.Millisecond)
	if status, body, _, took := quotaPost(t, h, context.Background(), true); status != 429 || took > time.Second {
		t.Fatalf("status %d after %v: %s", status, took, body)
	}
}

// The account runs out during the request: the provider's 402 benches it until
// its reset, the request waits, and it goes out again when the account is back.
func TestQuotaWaitAfterProviderSaysExhausted(t *testing.T) {
	// The fake states the reset in whole seconds: at least 1.5 s ahead.
	reset := time.Now().Add(2500 * time.Millisecond).UTC().Truncate(time.Second)
	h, f := quotaHarness(t, -1, func(n int) (int, string) {
		if n == 1 {
			return http.StatusPaymentRequired, odInsufficientAt(reset)
		}
		return http.StatusOK, ""
	})
	status, body, _, took := quotaPost(t, h, context.Background(), true)
	if status != 200 || !strings.Contains(body, "out of quota") || !strings.Contains(body, "[DONE]") || strings.Contains(body, "insufficient") {
		t.Fatalf("status %d: %s", status, body)
	}
	if f.count() != 2 || took < time.Second {
		t.Fatalf("%d provider calls after %v, want 2 and a wait", f.count(), took)
	}
}

// A client that gives up ends the wait: nothing is sent to the provider and
// the handler returns (the test server's Close would hang otherwise).
func TestQuotaWaitEndsWhenClientLeaves(t *testing.T) {
	h, f := quotaHarness(t, -1, nil)
	benchFor(h, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, _, _, took := quotaPost(t, h, ctx, true)
	if took > 2*time.Second || f.count() != 0 {
		t.Fatalf("returned after %v with %d provider calls", took, f.count())
	}
}

// The kill switch stops routing on purpose: no waiting for it.
func TestQuotaWaitNotForKillSwitch(t *testing.T) {
	h, _ := quotaHarness(t, -1, nil)
	h.rtr.SetPaused(true)
	if status, body, _, took := quotaPost(t, h, context.Background(), true); status != 429 || took > time.Second {
		t.Fatalf("status %d after %v: %s", status, took, body)
	}
}

func TestQuotaNoticeAndHumanWait(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.Local)
	if got := quotaNotice("", now.Add(90*time.Minute), now); !strings.Contains(got, "in 1h 30m") || !strings.Contains(got, "11:30") || !strings.Contains(got, "out of quota") {
		t.Fatalf("notice = %q", got)
	}
	if got := quotaNotice("concurrency_limit", now.Add(90*time.Minute), now); !strings.Contains(got, "concurrency limit") || strings.Contains(got, "out of quota") {
		t.Fatalf("concurrency notice = %q", got)
	}
	if got := quotaNotice("rate_limit", now.Add(90*time.Minute), now); !strings.Contains(got, "rate-limited") || strings.Contains(got, "out of quota") {
		t.Fatalf("rate-limit notice = %q", got)
	}
	for d, want := range map[time.Duration]string{20 * time.Second: "<1m", 58 * time.Minute: "58m", 3 * time.Hour: "3h", 26*time.Hour + 5*time.Minute: "26h 5m"} {
		if got := humanWait(d); got != want {
			t.Errorf("humanWait(%v) = %q, want %q", d, got, want)
		}
	}
}

// A provider's "out of quota" without a reset time benches the account until
// its own reading's full windows reset (an Open-Design control-plane reading
// of the same plan too), not for the 1-hour default.
func TestBenchFollowsTheFullWindow(t *testing.T) {
	now := time.Now()
	acct := accounts.Account{Provider: config.ProviderOpenDesign, QuotaAdvisory: true, Quota: quota.Usage{
		Rolling:  quota.Window{Percent: 20, ResetsAt: now.Add(2 * time.Hour)},
		Weekly:   quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: now.Add(48 * time.Hour)},
		Advisory: true,
	}}
	e := &upstream.Error{StatusCode: 402, Message: "Coding Plan quota is exhausted"}
	if got := benchUntil(e, acct, upstream.LimitQuota, now); got.Sub(now) < 47*time.Hour {
		t.Fatalf("benched for %v, want until the weekly reset (48h)", got.Sub(now))
	}
}
