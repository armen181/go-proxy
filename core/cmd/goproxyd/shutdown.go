package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// How long a stop may take: open requests get drainTime to finish, then they
// are cut and get cutTime to tell their clients. Together they stay below the
// 10 s that some distributions give a user service to stop: a unit written
// before TimeoutStopSec was in it is killed then.
const (
	drainTime = 7 * time.Second
	cutTime   = 2 * time.Second
)

// drain stops the servers together (each func is an http.Server.Shutdown). If
// requests are still open after limit, cut ends them and the servers get last.
func drain(limit, last time.Duration, cut func(), servers ...func(context.Context) error) {
	stop := func(d time.Duration) (all bool) {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		var open atomic.Bool
		var wg sync.WaitGroup
		for _, shutdown := range servers {
			wg.Go(func() {
				if shutdown(ctx) != nil {
					open.Store(true)
				}
			})
		}
		wg.Wait()
		return !open.Load()
	}
	if !stop(limit) {
		cut()
		stop(last)
	}
}
