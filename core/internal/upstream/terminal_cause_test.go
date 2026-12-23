package upstream

import (
	"net/http"
	"testing"
)

// TestCommandFinishErrorIsFailure: the gateway reports a failed generation as
// finishReason "error"; it must surface as an error (with the usage kept), not
// as a clean stop.
func TestCommandFinishErrorIsFailure(t *testing.T) {
	conv := &CommandStreamConverter{}
	events := conv.FeedLine(`{"type":"finish","finishReason":"error","totalUsage":{"inputTokens":10,"outputTokens":2}}`)
	if len(events) != 1 {
		t.Fatalf("events = %v, want exactly one error event", events)
	}
	if _, ok := events[0]["error"]; !ok {
		t.Fatalf("want an error event, got %v", events[0])
	}
	if !conv.Finished() {
		t.Fatal("an error finish must terminate the stream")
	}
	if extra := conv.Finish(); len(extra) != 0 {
		t.Fatalf("Finish() after an error must not emit another terminal: %v", extra)
	}
	usage, _ := events[0]["usage"].(map[string]any)
	if intAny(usage["prompt_tokens"]) != 10 || intAny(usage["completion_tokens"]) != 2 {
		t.Fatalf("failed turn usage dropped: %v", usage)
	}
}

// TestCommandPauseTurnIsUnfinished: pause_turn means the turn continues; it
// must not terminate the stream (EOF still terminates it with a stop).
func TestCommandPauseTurnIsUnfinished(t *testing.T) {
	conv := &CommandStreamConverter{}
	if events := conv.FeedLine(`{"type":"finish","finishReason":"pause_turn"}`); len(events) != 0 {
		t.Fatalf("pause_turn emitted %v, want nothing", events)
	}
	if conv.Finished() {
		t.Fatal("pause_turn must not mark the stream finished")
	}
	events := conv.Finish()
	if len(events) != 1 {
		t.Fatalf("EOF after pause_turn must emit one terminal stop, got %v", events)
	}
}

// TestCommandFinishStepTerminal: finish-step is the second terminal spelling;
// it carries the usage and the first terminal wins.
func TestCommandFinishStepTerminal(t *testing.T) {
	conv := &CommandStreamConverter{}
	events := conv.FeedLine(`{"type":"finish-step","usage":{"inputTokens":3,"outputTokens":1}}`)
	if len(events) != 1 || !conv.Finished() {
		t.Fatalf("finish-step events = %v finished=%v", events, conv.Finished())
	}
	if later := conv.FeedLine(`{"type":"finish","finishReason":"end_turn"}`); len(later) != 0 {
		t.Fatalf("a second terminal emitted %v, want nothing", later)
	}
}

// TestCommandErrorCauseClassification: an ordinary 429 is a rate limit; credit
// language marks the quota wall (different operator response).
func TestCommandErrorCauseClassification(t *testing.T) {
	resp := func(status int) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{}}
	}
	cases := []struct {
		name      string
		status    int
		body      string
		wantType  string
		wantCause string
	}{
		{"429 plain rate limit", http.StatusTooManyRequests, `{"error":{"message":"Rate limit exceeded"}}`, "GoUsageLimitError", "rate_limit"},
		{"429 insufficient credits", http.StatusTooManyRequests, `{"error":{"message":"insufficient credits"}}`, "GoUsageLimitError", "quota_exhausted"},
		{"403 insufficient credits", http.StatusForbidden, `{"error":{"message":"Insufficient credits for this request"}}`, "GoUsageLimitError", "quota_exhausted"},
		{"403 non-credit forbidden", http.StatusForbidden, `{"error":{"message":"Forbidden"}}`, "Forbidden", ""},
	}
	for _, c := range cases {
		got := ParseCommandError(resp(c.status), []byte(c.body))
		if got.Type != c.wantType || got.Cause != c.wantCause {
			t.Errorf("%s: type=%q cause=%q, want type=%q cause=%q", c.name, got.Type, got.Cause, c.wantType, c.wantCause)
		}
	}
}

// TestOpenCodeErrorCauseClassification: the OpenCode shape classifies
// GoUsageLimitError as quota exhaustion and a bare 429 as a rate limit.
func TestOpenCodeErrorCauseClassification(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
	quota := ParseError(resp, []byte(`{"error":{"type":"GoUsageLimitError","message":"Monthly usage limit reached"}}`))
	if quota.Cause != "quota_exhausted" {
		t.Fatalf("GoUsageLimitError cause = %q, want quota_exhausted", quota.Cause)
	}
	rate := ParseError(resp, []byte(`{"error":{"type":"RateLimitError","message":"Too many requests"}}`))
	if rate.Cause != "rate_limit" {
		t.Fatalf("plain 429 cause = %q, want rate_limit", rate.Cause)
	}
}

// TestMapModelToSlugLegacyAliases: the short ids emitted by early integrations
// still resolve to their gateway slugs.
func TestMapModelToSlugLegacyAliases(t *testing.T) {
	c := NewCommandClient("")
	cases := map[string]string{
		"deepseek-v4-flash": "deepseek/deepseek-v4-flash",
		"kimi-k3":           "moonshotai/kimi-k3",
		"glm-5.3":           "zai/glm-5.3",
		"glm-5.2":           "zai/glm-5.2",
	}
	for in, want := range cases {
		if got := c.MapModelToSlug(in); got != want {
			t.Errorf("MapModelToSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestDeepSeekV41CatalogRow: V4.1 Flash exists in the GOAT catalog with the
// current official prices, maps from its bare id, and advertises vision.
func TestDeepSeekV41CatalogRow(t *testing.T) {
	c := NewCommandClient("")
	if got := c.MapModelToSlug("deepseek-v4.1-flash"); got != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("MapModelToSlug(deepseek-v4.1-flash) = %q", got)
	}
	if !catalogVision("deepseek/deepseek-v4.1-flash") {
		t.Fatal("v4.1 flash must be vision-capable")
	}
	found := false
	for _, m := range c.CommandCatalog() {
		if m.Slug != "deepseek/deepseek-v4.1-flash" {
			continue
		}
		found = true
		if m.Input != 0.15 || m.Output != 0.60 || m.CacheRead != 0.003 ||
			m.Monthly != 100 || m.PeakInput != 0.30 || m.PeakOutput != 1.20 || !m.Vision {
			t.Fatalf("v4.1 row = %+v", m)
		}
	}
	if !found {
		t.Fatal("deepseek/deepseek-v4.1-flash missing from CommandCatalog")
	}
}
