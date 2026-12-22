package proxy

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"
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

// ErrConcurrencyBusy is returned when an account stayed at its local
// concurrency cap for the whole queue wait.
var ErrConcurrencyBusy = errors.New("the account is at its concurrency limit; the queue wait timed out")

func (s *Server) odSlot(accountID string) chan struct{} {
	s.odSlotsMu.Lock()
	defer s.odSlotsMu.Unlock()
	if s.odSlots == nil {
		s.odSlots = map[string]chan struct{}{}
	}
	ch := s.odSlots[accountID]
	if ch == nil {
		ch = make(chan struct{}, openDesignConcurrencyCap)
		s.odSlots[accountID] = ch
	}
	return ch
}

// acquire waits for one Open-Design in-flight slot for the account. The
// returned release is idempotent and must be called when the response body
// finishes (or the attempt fails).
func (s *Server) acquireOpenDesignSlot(ctx context.Context, accountID string) (func(), error) {
	ch := s.odSlot(accountID)
	select {
	case ch <- struct{}{}:
	default:
		timer := time.NewTimer(openDesignQueueWait)
		defer timer.Stop()
		select {
		case ch <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, ErrConcurrencyBusy
		}
	}
	var once sync.Once
	return func() { once.Do(func() { <-ch }) }, nil
}

// releaseReadCloser returns the concurrency slot when the response body is
// closed or finishes, whichever comes first.
type releaseReadCloser struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (r *releaseReadCloser) Done() {
	r.once.Do(r.release)
}

func (r *releaseReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if err != nil {
		r.Done()
	}
	return n, err
}

func (r *releaseReadCloser) Close() error {
	r.Done()
	return r.ReadCloser.Close()
}
