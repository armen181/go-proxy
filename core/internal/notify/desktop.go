// Package notify shows desktop notifications for events the user must act on.
package notify

import (
	"context"
	"log"
	"os/exec"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

// Desktop shows desktop notifications (notify-send) for events the user must
// act on — today: a session blocked by the cache guard. Best effort: a
// missing notify-send or a headless session only logs.
type Desktop struct {
	enabled  func() bool
	run      func(ctx context.Context, name string, args ...string) error
	lookPath func(string) (string, error)
}

// NewDesktop returns a notifier gated by enabled (settings.notifications).
func NewDesktop(enabled func() bool) *Desktop {
	return newDesktop(enabled, func(ctx context.Context, name string, args ...string) error {
		return exec.CommandContext(ctx, name, args...).Run()
	}, exec.LookPath)
}

func newDesktop(enabled func() bool, run func(context.Context, string, ...string) error, lookPath func(string) (string, error)) *Desktop {
	return &Desktop{enabled: enabled, run: run, lookPath: lookPath}
}

// Watch notifies for bus events until ctx ends.
func (d *Desktop) Watch(ctx context.Context, bus *proxy.EventBus) {
	ch, cancel := bus.Subscribe()
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			d.Handle(ev)
		}
	}
}

// Handle shows a notification for the events that warrant one.
func (d *Desktop) Handle(ev proxy.Event) {
	if ev.Type != proxy.EventCacheBlocked || d.enabled == nil || !d.enabled() {
		return
	}
	bin, err := d.lookPath("notify-send")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.run(ctx, bin, "--app-name=GoProxy", "--urgency=critical",
		"GoProxy: session stopped (prompt cache keeps missing)", ev.Message); err != nil {
		log.Printf("notify: desktop notification failed: %v", err)
	}
}
