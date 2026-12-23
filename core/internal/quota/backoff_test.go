package quota

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"
)

// After an outage of the line the readings are back within about a minute. A
// provider that answers with errors is asked less and less.
func TestBackoffAfterAnOutageIsShort(t *testing.T) {
	for _, c := range []struct {
		name     string
		err      error
		from, to time.Duration
	}{
		{"no connection", &url.Error{Op: "Get", URL: "https://x", Err: errors.New("no route to host")}, maxBackoffOffline, maxBackoffOffline * 5 / 4},
		{"provider error", errors.New("HTTP 500"), maxBackoff, maxBackoff * 5 / 4},
	} {
		src := &fakeSource{accts: []AccountRef{{ID: "a", Key: "sk-test-a", Enabled: true}}, usages: map[string]Usage{}, states: map[string]State{}}
		p := newPollerForTest(src, &fakeFetcher{err: c.err}, PollerOptions{})
		for range 12 {
			p.pollWith(context.Background(), "a", true)
		}
		if got := p.backoff["a"]; got < c.from || got > c.to+time.Second {
			t.Errorf("%s: next try after %s, want %s to %s", c.name, got, c.from, c.to)
		}
	}
}
