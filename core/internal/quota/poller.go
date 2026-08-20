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
}

// UsageFetcher fetches quota usage for a key. upstream.Client and
// upstream.CommandClient implement it.
type UsageFetcher interface {
	Usage(ctx context.Context, key string) (Usage, error)
}

// PollerOptions configures the quota poller.
type PollerOptions struct {
	// Interval is the normal poll period (default 60s).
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
	// Logger receives poller log lines; default: log.Default().
	Logger *log.Logger
}

const (
	defaultInterval     = 60 * time.Second
	defaultFastInterval = 15 * time.Second
	maxBackoff          = 10 * time.Minute
	backoffBase         = time.Second
)

// Poller periodically refreshes quota state for every enabled account and
// notifies the rest of the system on state transitions. Poll failures are
// retried with exponential backoff + jitter (max 10 minutes) so accounts don't
// poll in lockstep. A rate-limit error on a proxied request triggers an
// immediate re-poll via Trigger.
type Poller struct {
	src   PollerSource
	fetch UsageFetcher
	opts  PollerOptions
	log   *log.Logger

	mu        sync.Mutex
	running   bool
	backoff   map[string]time.Duration
	attemptAt map[string]time.Time
	deadlines map[bool]time.Time // per-mode next-poll deadline
	triggers  chan string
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
		backoff:   map[string]time.Duration{},
		attemptAt: map[string]time.Time{},
		deadlines: map[bool]time.Time{},
		triggers:  make(chan string, 256),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// Start launches the poll loop.
func (p *Poller) Start() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.mu.Unlock()
	go p.loop()
}

// Stop terminates the poll loop and waits for it to finish.
func (p *Poller) Stop() {
	p.mu.Lock()
	if !p.running {
		p.mu.Unlock()
		return
	}
	p.running = false
	close(p.stop)
	p.mu.Unlock()
	<-p.done
}

// SetFetchers swaps the usage fetchers (used when per-provider VPN dialers rebuild).
func (p *Poller) SetFetchers(fetch UsageFetcher, commandFetch UsageFetcher) {
	p.mu.Lock()
	p.fetch = fetch
	p.opts.CommandFetch = commandFetch
	p.mu.Unlock()
}

// Trigger schedules an immediate poll for one account (used after a
// GoUsageLimitError on a proxied request).
func (p *Poller) Trigger(accountID string) {
	select {
	case p.triggers <- accountID:
	default:
		// Channel full: the loop will poll anyway on its next tick.
	}
}

// TriggerAll schedules an immediate poll for every account.
func (p *Poller) TriggerAll() {
	for _, a := range p.src.PollerAccounts() {
		if a.Enabled {
			p.Trigger(a.ID)
		}
	}
}

func (p *Poller) loop() {
	defer close(p.done)
	p.pollAll()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.stop:
			return
		case id := <-p.triggers:
			p.pollAccount(id, true)
		case <-ticker.C:
			p.tick()
		}
	}
}

// tick polls every account once the effective interval (normal or fast) has
// elapsed. The first poll happens immediately in loop().
func (p *Poller) tick() {
	fast := p.opts.FastMode != nil && p.opts.FastMode()
	interval := p.interval(fast)

	p.mu.Lock()
	due := p.deadlines[fast]
	if due.IsZero() {
		// First tick for this mode: add a small jitter so accounts don't
		// poll in lockstep.
		jitter := time.Duration(rand.Int63n(int64(interval / 4)))
		due = time.Now().Add(jitter)
		p.deadlines[fast] = due
	}
	p.mu.Unlock()

	if time.Now().Before(due) {
		return
	}
	p.pollAll()
	p.mu.Lock()
	p.deadlines[fast] = time.Now().Add(interval)
	p.mu.Unlock()
}

func (p *Poller) interval(fast bool) time.Duration {
	if fast {
		return p.opts.FastInterval
	}
	return p.opts.Interval
}

func (p *Poller) pollAll() {
	for _, a := range p.src.PollerAccounts() {
		if a.Enabled {
			p.pollAccount(a.ID, false)
		}
	}
}

// pollAccount performs one usage fetch for the account, applying backoff on
// failures and emitting events on success/transition.
func (p *Poller) pollAccount(id string, forced bool) {
	acct, ok := p.findAccount(id)
	if !ok || !acct.Enabled {
		return
	}

	p.mu.Lock()
	backoff := p.backoff[id]
	last := p.attemptAt[id]
	p.mu.Unlock()
	if !forced && backoff > 0 && time.Since(last) < backoff {
		return
	}

	p.mu.Lock()
	p.attemptAt[id] = time.Now()
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fetcher := p.fetch
	if acct.Provider == config.ProviderCommandCode {
		fetcher = p.opts.CommandFetch
	}
	if fetcher == nil {
		p.src.ApplyPollFailure(id, fmt.Errorf("no usage fetcher for provider %q", acct.Provider))
		return
	}
	u, err := fetcher.Usage(ctx, acct.Key)
	if err != nil {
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
