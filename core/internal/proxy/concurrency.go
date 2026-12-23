package proxy

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Open-Design's Go membership allows 10 concurrent streaming requests per
// account (the limit probe observed 11/10). In-flight requests are capped
// locally per account so a burst waits for a free slot instead of reaching
// the provider and coming back as tier_limit_exceeded (which was benched like
// an out-of-quota account).
var (
	openDesignConcurrencyCap = 10
	openDesignQueueWait      = 30 * time.Second
)

// errAllBusy is returned when every account a request may use stayed at its
// local concurrency cap for the whole queue wait.
var errAllBusy = errors.New("all accounts are at their concurrency limit")

// busyRetryAfter is the Retry-After of a request that found every account
// busy. A slot can be free at any moment, unlike a limit with a reset time.
const busyRetryAfter = 5

// slotPool counts the requests in flight per account.
type slotPool struct {
	mu    sync.Mutex
	inUse map[string]int
	freed chan struct{} // closed when a slot is returned; nil when nobody waits
}

// take gets a slot of the first account in ids that has one free. When all are
// busy it waits, for at most wait, until any of them has. The returned release
// must be called when the request is over; calling it again does nothing.
func (p *slotPool) take(ctx context.Context, ids []string, wait time.Duration) (id string, release func(), err error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		p.mu.Lock()
		for _, id := range ids {
			if p.inUse[id] < openDesignConcurrencyCap {
				if p.inUse == nil {
					p.inUse = map[string]int{}
				}
				p.inUse[id]++
				p.mu.Unlock()
				return id, sync.OnceFunc(func() { p.free(id) }), nil
			}
		}
		if p.freed == nil {
			p.freed = make(chan struct{})
		}
		freed := p.freed
		p.mu.Unlock()
		select {
		case <-freed:
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-timer.C:
			return "", nil, errAllBusy
		}
	}
}

func (p *slotPool) free(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inUse[id]--; p.inUse[id] <= 0 {
		delete(p.inUse, id)
	}
	if p.freed != nil {
		close(p.freed)
		p.freed = nil
	}
}

// Causes of an all-accounts-limited error, for the wording of the wait notice.
// The empty cause is an exhausted quota.
const (
	causeBusy      = "concurrency_limit"
	causeRateLimit = "rate_limit"
)

// nameLimitCause fills in why the model's accounts cannot take a request, from
// the reasons they are benched for. busy means that accounts are free of
// limits but all at their concurrency cap: a slot can be free any moment.
func (s *Server) nameLimitCause(e *upstream.Error, model string, candidates []string, busy bool) {
	if busy {
		e.Cause = causeBusy
		e.RetryAfterSecs = busyRetryAfter
		e.Message = "All accounts for \"" + model + "\" are busy with other requests (concurrency limit). Try again in a few seconds."
		return
	}
	cause, benched := "", 0
	for _, id := range candidates {
		a, ok := s.opts.Accounts.Get(id)
		if !ok || !a.Enabled || a.Invalid || !time.Now().Before(a.CooldownUntil) {
			continue
		}
		c := ""
		switch a.CooldownReason {
		case "concurrency limit":
			c = causeBusy
		case "rate limited":
			c = causeRateLimit
		}
		if benched++; benched > 1 && c != cause {
			return // mixed reasons keep the general wording
		}
		cause = c
	}
	e.Cause = cause
}
