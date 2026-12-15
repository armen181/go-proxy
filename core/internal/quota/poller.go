package quota

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Event names emitted by the Poller (consumed by the SSE fan-out).
const (
	EventQuotaUpdated = "quota.updated"
	EventAccountState = "account.state"
)

// PollerSource is the account side of the poller. It is implemented by
// accounts.Registry (which holds usage/state per account) and kept as an
// interface here to avoid an import cycle.
type PollerSource interface {
	// PollerAccounts returns the accounts to poll (enabled ones).
	PollerAccounts() []AccountRef
	// ApplyUsage stores a fresh usage snapshot and recomputes the account
	// state. It returns the previous and new state so the poller can detect
	// transitions.
	ApplyUsage(id string, u Usage) (prev, next State)
	// ApplyPollFailure records a poll failure (backoff bookkeeping).
	ApplyPollFailure(id string, err error)
}

// AccountRef is the minimal account identity the poller needs.
type AccountRef struct {
	ID       string
	Name     string
	Key      string
	Enabled  bool
	Provider config.ProviderKind
	// ControlKey is the secondary credential some providers need to read the
	// allowance (Open-Design: vela_ctrl_…). Empty for every other provider.
	ControlKey string
}

// UsageFetcher fetches quota usage for a key. upstream.Client and
// upstream.CommandClient implement it.
type UsageFetcher interface {
	Usage(ctx context.Context, key string) (Usage, error)
}

// AccountUsageFetcher is implemented by fetchers that need more than the
// runtime key — currently Open-Design, whose allowance is read on a separate
// control plane with a second credential. The poller prefers it when present.
type AccountUsageFetcher interface {
	UsageFor(ctx context.Context, acct AccountRef) (Usage, error)
}

// PollerOptions configures the quota poller.
type PollerOptions struct {
	// Interval is the normal poll period (default 60s). Poller.SetInterval
	// changes it on a running poller.
	Interval time.Duration
	// FastInterval is used while a UI client is connected (default 15s).
	FastInterval time.Duration
	// FastMode reports whether the UI is connected (checked per tick).
	FastMode func() bool
	// OnQuotaUpdated is called after every successful poll.
	OnQuotaUpdated func(accountID string, u Usage)
	// OnStateChange is called when an account's state transitions.
	OnStateChange func(accountID string, prev, next State)
	// OnError is called for poll failures (for logging; never contains keys).
	OnError func(accountID string, err error)
	// CommandFetch fetches usage for Command Code accounts. When nil,
	// commandcode accounts are skipped by the poller.
	CommandFetch UsageFetcher
	// OpenDesignFetch fetches usage for Open-Design accounts (the link API
	// has no usage endpoint; the fetch validates the key and reports an empty
	// quota). When nil, open-design accounts are skipped by the poller.
	OpenDesignFetch UsageFetcher
	// Logger receives poller log lines; default: log.Default().
	Logger *log.Logger
}

const (
	defaultInterval     = 60 * time.Second
	defaultFastInterval = 15 * time.Second
	maxBackoff          = 10 * time.Minute
	backoffBase         = time.Second
	// fetchTimeout bounds one usage fetch.
	fetchTimeout = 30 * time.Second
	// maxParallelPolls caps concurrent usage fetches across accounts.
	maxParallelPolls = 4
	// triggerCooldown drops a trigger for an account polled less than this
	// long ago (its reading is already fresh).
	triggerCooldown = 5 * time.Second
	// tickEvery is how often the loop checks the schedule.
	tickEvery = time.Second
)

// Poller periodically refreshes quota state for every enabled account and
// notifies the rest of the system on state transitions. Poll failures are
// retried with exponential backoff + jitter (max 10 minutes) so accounts don't
// poll in lockstep. A rate-limit error on a proxied request triggers an
// immediate re-poll via Trigger.
//
// Fetches run in parallel (at most maxParallelPolls at a time) on goroutines
// that the loop never waits for, so a slow account cannot hold up triggers for
// other accounts. An account has at most one fetch in flight. Stop cancels the
// root context, which aborts in-flight fetches, and waits for them to return.
type Poller struct {
	src   PollerSource
	fetch UsageFetcher
	opts  PollerOptions
	log   *log.Logger
	now   func() time.Time // injected clock (tests replace it)
	// tickEvery is the schedule-check period (tests shorten it).
	tickEvery time.Duration

	sem chan struct{} // bounds concurrent fetches; capacity maxParallelPolls

	mu        sync.Mutex
	running   bool
	ctx       context.Context    // root of the current run; cancelled by Stop
	cancel    context.CancelFunc // cancels ctx
	wg        sync.WaitGroup     // fetch goroutines of the current run
	backoff   map[string]time.Duration
	attemptAt map[string]time.Time // start of the last fetch per account
	inflight  map[string]bool      // accounts with a fetch in progress
	deadlines map[bool]time.Time   // per-mode next-poll deadline
	triggers  chan triggerReq
	stop      chan struct{}
	done      chan struct{}
}

// NewPoller builds a poller. Polling does not start until Start is called.
func NewPoller(src PollerSource, fetch UsageFetcher, opts PollerOptions) *Poller {
	if opts.Interval <= 0 {
		opts.Interval = defaultInterval
	}
	if opts.FastInterval <= 0 {
		opts.FastInterval = defaultFastInterval
	}
	if opts.Logger == nil {
		opts.Logger = log.Default()
	}
	return &Poller{
		src:       src,
		fetch:     fetch,
		opts:      opts,
		log:       opts.Logger,
		now:       time.Now,
		tickEvery: tickEvery,
		sem:       make(chan struct{}, maxParallelPolls),
		backoff:   map[string]time.Duration{},
		attemptAt: map[string]time.Time{},
		inflight:  map[string]bool{},
		deadlines: map[bool]time.Time{},
		triggers:  make(chan triggerReq, 256),
	}
}

// Start launches the poll loop. Start after Stop begins a new run.
func (p *Poller) Start() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	ctx, cancel := context.WithCancel(context.Background())
	p.ctx, p.cancel = ctx, cancel
	p.stop = make(chan struct{})
	p.done = make(chan struct{})
	stop, done := p.stop, p.done
	p.mu.Unlock()
	go p.loop(ctx, stop, done)
}

// Stop cancels in-flight fetches, terminates the poll loop and waits for every
// fetch goroutine to return.
func (p *Poller) Stop() {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return
	}
	p.running = false
	p.cancel()
	close(p.stop)
	done := p.done
	p.mu.Unlock()
	<-done
}

// SetFetchers swaps the usage fetchers (used when per-provider VPN dialers rebuild).
func (p *Poller) SetFetchers(fetch UsageFetcher, commandFetch UsageFetcher) {
	p.mu.Lock()
	p.fetch = fetch
	p.opts.CommandFetch = commandFetch
	p.mu.Unlock()
}

// Interval returns the current normal poll period.
func (p *Poller) Interval() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opts.Interval
}

// SetInterval changes the normal poll period of a running (or idle) poller
// without a restart. The next poll is rescheduled relative to the last one.
// Non-positive values are ignored.
func (p *Poller) SetInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if due, ok := p.deadlines[false]; ok {
		last := due.Add(-p.opts.Interval)
		p.deadlines[false] = last.Add(d)
	}
	p.opts.Interval = d
}

// triggerReq is one queued immediate-poll request. A recheck (user pressed
// "recheck") bypasses triggerCooldown; a proxy-driven trigger does not.
type triggerReq struct {
	id      string
	recheck bool
}

// Trigger schedules an immediate poll for one account (used after a
// GoUsageLimitError on a proxied request). Repeated triggers for an account
// that was polled within triggerCooldown are dropped.
func (p *Poller) Trigger(accountID string) {
	p.enqueue(triggerReq{id: accountID})
}

// TriggerAll schedules an immediate poll for every account, paused ones
// included (see pollAll). It is an explicit user recheck, so it is not subject
// to triggerCooldown.
func (p *Poller) TriggerAll() {
	for _, a := range p.src.PollerAccounts() {
		p.enqueue(triggerReq{id: a.ID, recheck: true})
	}
}

func (p *Poller) enqueue(r triggerReq) {
	select {
	case p.triggers <- r:
	default:
		// Channel full: the loop will poll anyway on its next tick.
	}
}

func (p *Poller) loop(ctx context.Context, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	defer p.wg.Wait()
	p.dispatchAll(ctx)

	ticker := time.NewTicker(p.tickEvery)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case r := <-p.triggers:
			p.dispatch(ctx, r.id, true, !r.recheck)
		case <-ticker.C:
			p.tick(ctx)
		}
	}
}

// tick polls every account once the effective interval (normal or fast) has
// elapsed. The first poll happens immediately in loop().
func (p *Poller) tick(ctx context.Context) {
	fast := p.opts.FastMode != nil && p.opts.FastMode()
	interval := p.interval(fast)
	now := p.now()

	p.mu.Lock()
	due := p.deadlines[fast]
	if due.IsZero() {
		// First tick for this mode: add a small jitter so accounts don't
		// poll in lockstep.
		var jitter time.Duration
		if q := int64(interval / 4); q > 0 {
			jitter = time.Duration(rand.Int63n(q))
		}
		due = now.Add(jitter)
		p.deadlines[fast] = due
	}
	p.mu.Unlock()

	if now.Before(due) {
		return
	}
	p.dispatchAll(ctx)
	p.mu.Lock()
	p.deadlines[fast] = p.now().Add(interval)
	p.mu.Unlock()
}

func (p *Poller) interval(fast bool) time.Duration {
	if fast {
		return p.opts.FastInterval
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opts.Interval
}

// pollAll schedules a poll for every account, paused ones included: the
// dashboard, the tray and the group cards render a quota gauge for paused
// accounts too, so skipping them leaves those gauges frozen at whatever value
// they held when the account was paused — an account paused while exhausted
// kept reporting 100% for weeks after its plan had refreshed. Disabled accounts
// are already excluded from routing, so polling them costs one request per
// interval and keeps the display honest.
func (p *Poller) pollAll() {
	p.dispatchAll(p.currentCtx())
}

// dispatchAll starts a scheduled poll for every account and drops bookkeeping
// for accounts that no longer exist. It returns without waiting for fetches.
func (p *Poller) dispatchAll(ctx context.Context) {
	accts := p.src.PollerAccounts()
	live := make(map[string]bool, len(accts))
	for _, a := range accts {
		live[a.ID] = true
	}
	p.mu.Lock()
	for id := range p.backoff {
		if !live[id] {
			delete(p.backoff, id)
		}
	}
	for id := range p.attemptAt {
		if !live[id] {
			delete(p.attemptAt, id)
		}
	}
	p.mu.Unlock()

	for _, a := range accts {
		if ctx.Err() != nil {
			return
		}
		p.dispatch(ctx, a.ID, false, false)
	}
}

// dispatch starts one fetch goroutine for the account unless it already has a
// fetch in flight. When cooldown is set, a forced dispatch is also dropped if
// the account was polled less than triggerCooldown ago.
func (p *Poller) dispatch(ctx context.Context, id string, forced, cooldown bool) {
	p.mu.Lock()
	if p.inflight[id] {
		p.mu.Unlock()
		return
	}
	if last := p.attemptAt[id]; forced && cooldown && !last.IsZero() && p.now().Sub(last) < triggerCooldown {
		p.mu.Unlock()
		return
	}
	p.inflight[id] = true
	p.wg.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.wg.Done()
		defer func() {
			p.mu.Lock()
			delete(p.inflight, id)
			p.mu.Unlock()
		}()
		select {
		case p.sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-p.sem }()
		p.pollWith(ctx, id, forced)
	}()
}

// currentCtx returns the root context of the running poller, or a background
// context when the poller is not running (direct calls in tests).
func (p *Poller) currentCtx() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx != nil {
		return p.ctx
	}
	return context.Background()
}

// pollAccount performs one usage fetch for the account, applying backoff on
// failures and emitting events on success/transition.
func (p *Poller) pollAccount(id string, forced bool) {
	p.pollWith(p.currentCtx(), id, forced)
}

func (p *Poller) pollWith(ctx context.Context, id string, forced bool) {
	acct, ok := p.findAccount(id)
	if !ok {
		p.mu.Lock()
		delete(p.backoff, id)
		delete(p.attemptAt, id)
		p.mu.Unlock()
		return
	}

	p.mu.Lock()
	backoff := p.backoff[id]
	last := p.attemptAt[id]
	now := p.now()
	if !forced && backoff > 0 && now.Sub(last) < backoff {
		p.mu.Unlock()
		return
	}
	p.attemptAt[id] = now
	fetch, commandFetch, odFetch := p.fetch, p.opts.CommandFetch, p.opts.OpenDesignFetch
	p.mu.Unlock()

	fctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	fetcher := fetch
	switch acct.Provider {
	case config.ProviderCommandCode:
		fetcher = commandFetch
	case config.ProviderOpenDesign:
		fetcher = odFetch
	}
	if fetcher == nil {
		p.src.ApplyPollFailure(id, fmt.Errorf("no usage fetcher for provider %q", acct.Provider))
		return
	}
	var u Usage
	var err error
	if af, ok := fetcher.(AccountUsageFetcher); ok {
		u, err = af.UsageFor(fctx, acct)
	} else {
		u, err = fetcher.Usage(fctx, acct.Key)
	}
	if err != nil {
		if ctx.Err() != nil {
			// Shutdown cancelled the fetch: not a poll failure, so no backoff
			// and no account state change.
			return
		}
		p.mu.Lock()
		next := backoff * 2
		if next < backoffBase {
			next = backoffBase
		}
		if next > maxBackoff {
			next = maxBackoff
		}
		next += time.Duration(rand.Int63n(int64(next/4 + 1)))
		p.backoff[id] = next
		p.mu.Unlock()

		p.src.ApplyPollFailure(id, err)
		if p.opts.OnError != nil {
			p.opts.OnError(id, err)
		}
		return
	}

	p.mu.Lock()
	delete(p.backoff, id)
	p.mu.Unlock()

	prev, next := p.src.ApplyUsage(id, u)
	if p.opts.OnQuotaUpdated != nil {
		p.opts.OnQuotaUpdated(id, u)
	}
	if prev != next && p.opts.OnStateChange != nil {
		p.opts.OnStateChange(id, prev, next)
	}
}

func (p *Poller) findAccount(id string) (AccountRef, bool) {
	for _, a := range p.src.PollerAccounts() {
		if a.ID == id {
			return a, true
		}
	}
	return AccountRef{}, false
}
