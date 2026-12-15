package notify

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{name}, args...))
	return nil
}

func TestDesktopNotifiesOnCacheBlocked(t *testing.T) {
	f := &fakeRunner{}
	d := newDesktop(func() bool { return true }, f.run, func(string) (string, error) { return "/usr/bin/notify-send", nil })
	d.Handle(proxy.Event{Type: proxy.EventCacheBlocked, Message: "Cache guard blocked session ses_abc: ..."})
	d.Handle(proxy.Event{Type: proxy.EventRequestDone}) // not a notification
	if len(f.calls) != 1 {
		t.Fatalf("calls = %v", f.calls)
	}
	joined := strings.Join(f.calls[0], " ")
	if f.calls[0][0] != "/usr/bin/notify-send" || !strings.Contains(joined, "ses_abc") || !strings.Contains(joined, "GoProxy") {
		t.Fatalf("notify-send args = %v", f.calls[0])
	}
}

func TestDesktopRespectsSettingAndMissingBinary(t *testing.T) {
	f := &fakeRunner{}
	off := newDesktop(func() bool { return false }, f.run, func(string) (string, error) { return "/usr/bin/notify-send", nil })
	off.Handle(proxy.Event{Type: proxy.EventCacheBlocked, Message: "x"})
	missing := newDesktop(func() bool { return true }, f.run, func(string) (string, error) { return "", errors.New("not found") })
	missing.Handle(proxy.Event{Type: proxy.EventCacheBlocked, Message: "x"})
	if len(f.calls) != 0 {
		t.Fatalf("calls = %v, want none", f.calls)
	}
}
