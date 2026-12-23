package guard

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"
)

func TestDoSurvivesAPanicAndLogsIt(t *testing.T) {
	var b bytes.Buffer
	old := log.Writer()
	log.SetOutput(&b)
	defer log.SetOutput(old)
	if Do("poller", func() { panic("broken answer") }) {
		t.Error("a round that panicked counts as done")
	}
	if s := b.String(); !strings.Contains(s, "ERROR poller: panic: broken answer") || !strings.Contains(s, "guard_test.go") {
		t.Errorf("log = %q, want the name, the reason and the place", s)
	}
	if !Do("poller", func() {}) {
		t.Error("a normal round does not count as done")
	}
}

func TestLoopStartsAgainAfterAPanic(t *testing.T) {
	old := loopPause
	loopPause = time.Millisecond
	defer func() { loopPause = old }()
	runs := 0
	Loop(context.Background(), "loop", func(context.Context) {
		if runs++; runs < 3 {
			panic("again")
		}
	})
	if runs != 3 {
		t.Errorf("%d runs, want 3: two that panicked and one that ended", runs)
	}

	loopPause = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Loop(ctx, "loop", func(context.Context) { panic("while stopping") })
}
