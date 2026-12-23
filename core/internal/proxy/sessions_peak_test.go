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

// allDay covers every minute: 00:00–23:59 would leave out the last minute
// before midnight, and a single window cannot span 24h.
var allDay = []peak.WindowSpec{
	{Days: []string{"*"}, From: "00:00", To: "12:00"},
	{Days: []string{"*"}, From: "12:00", To: "00:00"},
}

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
	s, err := peak.Parse(allDay, nil)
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
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", false)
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

// opencode's main requests stream. A paused streaming request is held open
// with empty SSE data chunks (counted by clients; comments are not),
// re-checking each tick; when the pause ends it is forwarded on the same
// connection, so opencode simply continues.
func TestPausedStreamingRequestHeldThenContinues(t *testing.T) {
	h, reg, f := peakHarness(t, alwaysPeak(t))
	old := peakKeepAlive
	peakKeepAlive = 20 * time.Millisecond
	t.Cleanup(func() { peakKeepAlive = old })
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	sessionPost(t, h.ts.URL, "ses_s", "", body)
	reg.SetPausePeak("ses_s", true)
	before := f.count()

	type result struct {
		status int
		body   string
		ct     string
	}
	done := make(chan result, 1)
	go func() {
		status, b, hdr := sessionPost(t, h.ts.URL, "ses_s", "", body)
		done <- result{status, b, hdr.Get("Content-Type")}
	}()
	waitSessionPaused(t, reg, "ses_s")
	if f.count() != before {
		t.Fatal("held request reached the provider during peak")
	}
	if v := reg.Get("ses_s"); v.LastPaused.IsZero() {
		t.Fatal("waiting session not marked as paused")
	}
	reg.SetPausePeak("ses_s", false) // e.g. switch turned off in the UI
	select {
	case r := <-done:
		if r.status != 200 || !strings.Contains(r.ct, "text/event-stream") ||
			!strings.Contains(r.body, "chatcmpl-goproxy-keepalive") || !strings.Contains(r.body, "[DONE]") {
			t.Fatalf("held stream: status %d ct %q body %s", r.status, r.ct, r.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("held request did not continue after the pause ended")
	}
	if f.count() != before+1 {
		t.Fatalf("provider hits %d, want %d", f.count(), before+1)
	}
}

// When the provider then fails, the error arrives as an SSE error event (the
// 200 headers were already sent during the hold).
func TestHeldStreamUpstreamErrorBecomesSSEError(t *testing.T) {
	w := httptest.NewRecorder()
	c := &holdableWriter{ResponseWriter: w, held: true, protocol: "chat"}
	c.WriteHeader(http.StatusTooManyRequests)
	_, _ = c.Write([]byte(`{"error":{"message":"busy"}}` + "\n"))
	if got := w.Body.String(); got != "data: {\"error\":{\"message\":\"busy\"}}\n\n" {
		t.Fatalf("sse error = %q", got)
	}
}

// A session's own pause hours override the global schedule (and apply to any
// model); other sessions keep the global schedule.
func TestCustomSessionHoursOverrideGlobal(t *testing.T) {
	never, _ := peak.Parse(nil, nil)
	h, reg, f := peakHarness(t, never)
	body := chatWith("glm-5.3", "You are an AI agent running in OpenCode.", "work", false)
	sessionPost(t, h.ts.URL, "ses_custom", "", body)
	sessionPost(t, h.ts.URL, "ses_plain", "", body)
	reg.SetPausePeak("ses_custom", true)
	reg.SetPausePeak("ses_plain", true)
	reg.SetPauseWindows("ses_custom", allDay)
	before := f.count()
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_custom", "", body); status != 429 {
		t.Fatalf("session with custom hours covering now: status %d, want 429", status)
	}
	if status, _, _ := sessionPost(t, h.ts.URL, "ses_plain", "", body); status != 200 {
		t.Fatalf("session on the (never) global schedule: status %d, want 200", status)
	}
	if f.count() != before+1 {
		t.Fatalf("provider hits %d, want %d", f.count(), before+1)
	}
}

// While a chat stream is held, opencode must show why: the first event is a
// visible assistant text chunk naming when the session continues.
func TestHeldStreamShowsVisiblePauseNotice(t *testing.T) {
	h, reg, _ := peakHarness(t, alwaysPeak(t))
	old := peakKeepAlive
	peakKeepAlive = 20 * time.Millisecond
	t.Cleanup(func() { peakKeepAlive = old })
	body := chatWith("deepseek-v4.1-flash", "You are an AI agent running in OpenCode.", "work", true)
	sessionPost(t, h.ts.URL, "ses_n", "", body)
	reg.SetPausePeak("ses_n", true)
	done := make(chan string, 1)
	go func() {
		_, b, _ := sessionPost(t, h.ts.URL, "ses_n", "", body)
		done <- b
	}()
	waitSessionPaused(t, reg, "ses_n")
	reg.SetPausePeak("ses_n", false)
	var got string
	select {
	case got = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("held request did not continue")
	}
	first := ""
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "data: ") {
			first = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	var chunk struct {
		Object  string `json:"object"`
		Choices []struct {
			Delta struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(first), &chunk); err != nil || chunk.Object != "chat.completion.chunk" || len(chunk.Choices) != 1 {
		t.Fatalf("first event is not a chat chunk: %q (%v)", first, err)
	}
	text := chunk.Choices[0].Delta.Content
	if chunk.Choices[0].Delta.Role != "assistant" || !strings.Contains(text, "Paused") ||
		!strings.Contains(text, "continues automatically") || !strings.Contains(text, "UTC") {
		t.Fatalf("pause notice = %q", text)
	}
	if !strings.Contains(got, "[DONE]") {
		t.Fatalf("real answer did not follow the notice: %s", got)
	}
}

// waitSessionPaused blocks until the session's request has entered the peak
// hold (LastPaused is stamped on entry), so a test can act on a held request
// without sleeping for a guessed duration.
func waitSessionPaused(t *testing.T, reg *sessions.Registry, id string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !reg.Get(id).LastPaused.IsZero() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("session %s never entered the peak hold", id)
}

// alwaysPeak must hold at every minute of the day, or the peak tests fail in
// the last minute before midnight UTC.
func TestAlwaysPeakCoversWholeDay(t *testing.T) {
	s := alwaysPeak(t)
	day := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	for _, off := range []time.Duration{0, 12 * time.Hour, 23*time.Hour + 59*time.Minute + 30*time.Second, 24*time.Hour - time.Second} {
		if on, _ := s.Active(day.Add(off)); !on {
			t.Errorf("alwaysPeak is off at %s", day.Add(off).Format("15:04:05"))
		}
	}
}

// DeepSeek Harness sends no session id: its traffic is one session per
// GoProxy user (one per PC), named after it, and "Pause in peak hours" works
// for it.
func TestDSHTrafficIsOneSession(t *testing.T) {
	h, reg, f := peakHarness(t, alwaysPeak(t))
	post := func() int {
		req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/open-design/v1/chat/completions",
			strings.NewReader(chatWith("deepseek-v4.1-flash", "You are DeepSeek Harness.", "work", false)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "deepseek-harness/0.3.0-rc.4 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	for i := 0; i < 2; i++ {
		if code := post(); code != 200 {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	if v := reg.Get("dsh"); v.Requests != 2 || v.Name != "DeepSeek Harness" {
		t.Fatalf("session: %+v", v)
	}
	reg.SetPausePeak("dsh", true)
	before := f.count()
	if code := post(); code != 429 || f.count() != before {
		t.Fatalf("paused DSH: %d, provider calls %d → %d", code, before, f.count())
	}
}

func TestDSHSessionNames(t *testing.T) {
	if id, title := dshSession("user-1", "dsh on i5"); id != "dsh-user-1" || title != "DeepSeek Harness on i5" {
		t.Fatalf("%q %q", id, title)
	}
	if id, title := dshSession("user-2", "laptop key"); id != "dsh-user-2" || title != "DeepSeek Harness (laptop key)" {
		t.Fatalf("%q %q", id, title)
	}
}

// Review: with "pause new sessions in peak hours" on, a PC's DSH session
// starts paused like any new session.
func TestDSHSessionGetsDefaultPause(t *testing.T) {
	h, reg, f := peakHarness(t, alwaysPeak(t))
	reg.SetDefaultPause(func() bool { return true })
	req, _ := http.NewRequest(http.MethodPost, h.ts.URL+"/open-design/v1/chat/completions",
		strings.NewReader(chatWith("deepseek-v4.1-flash", "You are DeepSeek Harness.", "work", false)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "deepseek-harness/0.3.0-rc.4 (+https://github.com/deepseek-ai/deepseek-harness) dsh-profile/web")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 429 || f.count() != 0 {
		t.Fatalf("new DSH session in peak hours: %d, provider calls %d", resp.StatusCode, f.count())
	}
}

// A paused streaming turn (DSH, opencode) is held at least 10 hours, as the
// owner wants; DSH's idle limit from Set up DSH is set above this cap.
func TestPeakStreamHoldAtLeastTenHours(t *testing.T) {
	if peakStreamHoldMax < 10*time.Hour {
		t.Fatalf("peakStreamHoldMax = %v, want at least 10h", peakStreamHoldMax)
	}
}
