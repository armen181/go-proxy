package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

// Waiting out an outage: a connection that breaks, a provider that answers
// 502 to 504 for a minute, an internet line that is gone for a while and a VPN
// tunnel that is still starting all pass by themselves. The request is sent
// again after a pause instead of failing in the client. No part of an answer has
// reached the client then, and what it gets in the end is one answer.
//
// How often depends on what the failed try cost. When the provider was never
// reached, trying again is free and goes on for outageMax. A provider that had
// (a part of) the request is asked outageSentMax times more, as clients do by
// themselves after a 502.
var (
	// outagePauses are the pauses before the tries; the last one repeats.
	// Empty: no waiting.
	outagePauses    = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}
	outageSentMax   = 4
	outageMax       = 10 * time.Minute
	outageTunnelMax = 2 * time.Minute // a tunnel starts within a minute, or something is wrong with it
	// outageNoteAfter is when the chat says why there is no answer yet.
	outageNoteAfter = 30 * time.Second
)

// errOutageWait is returned by forwardWithRetryMethod, instead of writing the
// error, when the request may wait the failure out (outageWait.hold).
var errOutageWait = errors.New("provider not reachable: trying again")

// outageWait is one request's wait. A nil *outageWait never waits.
type outageWait struct {
	s      *Server
	hw     *holdableWriter
	active *activeTrack
	model  string
	until  time.Time // of a request without streaming: its client leaves soon after

	first  time.Time // the first failure
	tries  int
	sent   int // tries after the provider had been reached
	waited time.Duration
	noted  bool

	// The failure held back, and how to tell the client about it after all.
	cause error
	where string
	write func()
}

func (s *Server) newOutageWait(hw *holdableWriter, active *activeTrack, model string, stream bool, start time.Time) *outageWait {
	o := &outageWait{s: s, hw: hw, active: active, model: model}
	if !stream {
		o.until = start.Add(quotaHoldMax)
	}
	return o
}

// reachedProvider reports whether a request that failed with err may have
// arrived at the provider, at least in part.
func reachedProvider(err error) bool {
	return !isDialError(err) && !errors.Is(err, errEgressUnavailable)
}

// isOutageStatus reports whether a provider's status says that it, or the
// gateway in front of it (Cloudflare: 520 to 530), is down for the moment.
func isOutageStatus(code int) bool {
	return code >= http.StatusBadGateway && code <= http.StatusGatewayTimeout || code >= 520 && code <= 530
}

// hold keeps the final error of a failed round back when another try is due.
// write would send that error to the client.
func (o *outageWait) hold(provider config.ProviderKind, err error, write func()) bool {
	if o == nil || len(outagePauses) == 0 || o.s.shuttingDown() {
		return false
	}
	now := time.Now()
	if o.first.IsZero() {
		o.first = now
	}
	limit := o.first.Add(outageMax)
	switch {
	case errors.Is(err, errEgressUnavailable):
		limit = o.first.Add(outageTunnelMax)
	case reachedProvider(err):
		if o.sent >= outageSentMax {
			return false
		}
		o.sent++
	}
	if !o.until.IsZero() {
		limit = minTime(limit, o.until)
	}
	if now.Add(o.pause()).After(limit) {
		return false
	}
	o.cause, o.where, o.write = err, providerTitles[provider], write
	return true
}

func (o *outageWait) pause() time.Duration {
	return outagePauses[min(o.tries, len(outagePauses)-1)]
}

// wait pauses before the next round. It returns false when the client left or
// GoProxy stops.
func (o *outageWait) wait(ctx context.Context) bool {
	d := o.pause()
	o.tries++
	started := time.Now()
	defer func() { o.waited += time.Since(started) }()
	o.s.logf("%s cannot be reached (%s); try %d in %s", o.where, clipLog(o.cause.Error()), o.tries+1, d)
	o.active.update(func(a *ActiveRequest) {
		a.Phase, a.Since = "uploading", started
		a.Detail = fmt.Sprintf("%s could not be reached; trying again in %s", o.where, d)
	})
	if !o.noted && started.Add(d).Sub(o.first) >= outageNoteAfter {
		o.noted = true
		o.hw.note(o.model, fmt.Sprintf("\u23f3 GoProxy: %s cannot be reached at the moment. "+
			"This reply keeps trying and then continues by itself \u2014 no need to type anything.\n\n", o.where))
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-o.s.ShutdownCh():
		return false
	case <-t.C:
		return true
	}
}

// waitedMS is the time spent in pauses, for the request record.
func (o *outageWait) waitedMS() int64 { return o.waited.Milliseconds() }

// giveUp ends a round of tries with an error that may pass by itself: the
// request waits when it may, else the client gets the error now.
func (f *forwardRequest) giveUp(provider config.ProviderKind, status int, acctID string, err error, write func()) (int, string, error, store.Tokens) {
	if f.outage.hold(provider, err, write) {
		return status, acctID, errOutageWait, store.Tokens{}
	}
	write()
	return status, acctID, err, store.Tokens{}
}
