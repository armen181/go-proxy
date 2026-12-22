package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Requests may finish; what is still open after the limit is cut, and all
// servers stop at the same time.
func TestDrain(t *testing.T) {
	var cuts, done atomic.Int32
	cutCh := make(chan struct{})
	serve := func(work time.Duration) *http.Server {
		entered := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			close(entered)
			select {
			case <-time.After(work):
				done.Add(1)
			case <-cutCh:
			}
		}))
		go func() {
			if resp, err := http.Get(ts.URL); err == nil {
				_ = resp.Body.Close()
			}
		}()
		<-entered
		return ts.Config
	}
	quick, slow, alsoSlow := serve(50*time.Millisecond), serve(time.Minute), serve(time.Minute)
	began := time.Now()
	drain(300*time.Millisecond, 2*time.Second, func() { cuts.Add(1); close(cutCh) }, quick.Shutdown, slow.Shutdown, alsoSlow.Shutdown)
	if took := time.Since(began); took < 300*time.Millisecond || took > time.Second {
		t.Errorf("took %v, want the limit of 300 ms and a little", took)
	}
	if cuts.Load() != 1 || done.Load() != 1 {
		t.Errorf("%d cuts, %d finished requests; want 1 and 1", cuts.Load(), done.Load())
	}

	began = time.Now()
	drain(time.Minute, time.Minute, func() { t.Error("nothing was open, but requests were cut") }, func(context.Context) error { return nil })
	if took := time.Since(began); took > time.Second {
		t.Errorf("an idle server took %v", took)
	}

	// A server that stops late would take new requests until then.
	var all sync.WaitGroup
	all.Add(2)
	together := func(ctx context.Context) error {
		all.Done()
		met := make(chan struct{})
		go func() { all.Wait(); close(met) }()
		select {
		case <-met:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	drain(time.Second, time.Millisecond, func() { t.Error("the servers were stopped one after the other") }, together, together)
}
