package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/sessions"
)

// titleSystem is the start of opencode's title-agent system prompt (captured
// from opencode v2.5.1).
const titleSystem = "You name conversations so the user can find them later in a list of past sessions."

// peakFake answers chat completions: title requests with a title, others
// with "ok"; it streams when asked. It counts upstream hits.
type peakFake struct {
	mu   sync.Mutex
	hits int
}

func (f *peakFake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.hits++
		f.mu.Unlock()
		text := "ok"
		if strings.Contains(string(b), "You name conversations") {
			text = "Fix router failover groups"
		}
		var d struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(b, &d)
		if d.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			half := len(text) / 2 // two deltas, like a real stream
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n", text[:half])
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", text[half:])
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":60000,\"completion_tokens\":5,\"total_tokens\":60005,\"prompt_tokens_details\":{\"cached_tokens\":59000}}}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":60000,"completion_tokens":5,"total_tokens":60005,"prompt_tokens_details":{"cached_tokens":59000}}}`, text)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *peakFake) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits }

// alwaysPeak is a schedule whose window covers every minute of the week.
func alwaysPeak(t *testing.T) peak.Schedule {
	s, err := peak.Parse([]peak.WindowSpec{{Days: []string{"*"}, From: "00:00", To: "23:59"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func peakHarness(t *testing.T, sched peak.Schedule) (*failoverHarness, *sessions.Registry, *peakFake) {
	t.Helper()
	f := &peakFake{}
	srv := f.server(t)
	reg := sessions.New("")
	oldHold := peakHoldMax
	peakHoldMax = 50 * time.Millisecond
	t.Cleanup(func() { peakHoldMax = oldHold })
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, func(o *Options) {
		odWire(srv.URL)(o)
		o.Sessions = reg
		o.PeakSchedule = func() peak.Schedule { return sched }
	})
	return h, reg, f
}

func sessionPost(t *testing.T, url, session, parent, body string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+"/open-design/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-opencode-session-id", session)
	if parent != "" {
		req.Header.Set("x-opencode-parent-session-id", parent)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func chatWith(model, system, user string, stream bool) string {
	b, _ := json.Marshal(map[string]any{"model": model, "stream": stream, "messages": []any{
		map[string]any{"role": "system", "content": system},
		map[string]any{"role": "user", "content": user},
	}})
	return string(b)
}

func TestSessionNameFromTitleAndFirstPrompt(t *testing.T) {
	off, _ := peak.Parse(nil, nil) // no windows: never peak
	h, reg, _ := peakHarness(t, off)
	sessionPost(t, h.ts.URL, "ses_one", "", chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "Please fix the router so failover respects provider groups", true))
	if v := reg.Get("ses_one"); v.Name != "Please fix the router so failover respects provider groups" || v.Requests != 1 || v.InputTokens != 60000 {
		t.Fatalf("after first request: %+v", v)
	}
	for _, stream := range []bool{true, false} {
		sessionPost(t, h.ts.URL, "ses_one", "", chatWith("deepseek-v4.1-flash", titleSystem, "Please fix the router…", stream))
		if v := reg.Get("ses_one"); v.Name != "Fix router failover groups" {
			t.Fatalf("stream=%v: title not captured: %+v", stream, v)
		}
	}
	if v := reg.Get("ses_one"); v.Requests != 1 {
		t.Fatalf("title requests must not count as session requests: %d", v.Requests)
	}
}

func TestPausedSessionGetsRateLimitDuringPeak(t *testing.T) {
	h, reg, f := peakHarness(t, alwaysPeak(t))
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_p", "", body); status != 200 {
		t.Fatalf("unpaused session status %d", status)
	}
	reg.SetPausePeak("ses_p", true)
	before := f.count()
	status, resp, hdr := sessionPost(t, h.ts.URL, "ses_p", "", body)
	if status != 429 || !strings.Contains(resp, `"code":"peak_pause"`) || !strings.Contains(resp, "rate_limit_error") {
		t.Fatalf("paused: status %d body %s", status, resp)
	}
	for _, bad := range []string{"quota", "usage limit", "insufficient", "GoUsageLimitError"} {
		if strings.Contains(resp, bad) {
			t.Fatalf("pause answer must read as a plain rate limit, found %q in %s", bad, resp)
		}
	}
	ra, err := strconv.Atoi(hdr.Get("Retry-After"))
	if err != nil || ra < 1 || ra > 900 {
		t.Fatalf("Retry-After = %q", hdr.Get("Retry-After"))
	}
	if f.count() != before {
		t.Fatal("a paused request must not reach the provider")
	}
	// Subagents follow the parent; other models and title requests pass.
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_child", "ses_p", body); status != 429 {
		t.Fatalf("subagent of a paused session: %d", status)
	}
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_p", "", chatWith("glm-5.3", "x", "y", false)); status != 200 {
		t.Fatalf("non-DeepSeek model paused: %d", status)
	}
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_p", "", chatWith("deepseek-v4.1-flash", titleSystem, "y", false)); status != 200 {
		t.Fatalf("title request paused: %d", status)
	}
	// Resume now lifts it.
	reg.ResumeUntil("ses_p", time.Now().Add(time.Hour))
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_p", "", body); status != 200 {
		t.Fatalf("after resume: %d", status)
	}
}

func TestPausedSessionPassesOffPeak(t *testing.T) {
	off, _ := peak.Parse(nil, nil)
	h, reg, _ := peakHarness(t, off)
	body := chatWith("deepseek-v4.1-flash", "sys", "work", false)
	sessionPost(t, h.ts.URL, "ses_q", "", body)
	reg.SetPausePeak("ses_q", true)
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_q", "", body); status != 200 {
		t.Fatalf("off-peak paused session blocked: %d", status)
	}
}
