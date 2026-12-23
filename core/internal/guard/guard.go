// Package guard keeps a panic in a background goroutine from ending the whole
// daemon. net/http does that for requests; everything else needs it here.
package guard

import (
	"context"
	"log"
	"runtime/debug"
	"time"
)

// Do runs fn. A panic is logged with its stack, and the caller goes on. Use it
// around one round of a loop, so that the loop survives.
func Do(name string, fn func()) (ok bool) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("ERROR %s: panic: %v\n%s", name, p, debug.Stack())
		}
	}()
	fn()
	return true
}

// loopPause is how long Loop waits after a panic.
var loopPause = 30 * time.Second

// Loop runs fn, which works until ctx ends, and starts it again after a panic.
func Loop(ctx context.Context, name string, fn func(context.Context)) {
	for !Do(name, func() { fn(ctx) }) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(loopPause):
		}
	}
}
