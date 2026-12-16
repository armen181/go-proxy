// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package quota

import "context"

// SetFetchers swaps the usage fetchers (used when per-provider VPN dialers rebuild).
func (p *Poller) SetFetchers(fetch UsageFetcher, commandFetch UsageFetcher) {
	p.mu.Lock()
	p.fetch = fetch
	p.opts.CommandFetch = commandFetch
	p.mu.Unlock()
}

// pollAccount performs one usage fetch for the account, applying backoff on
// failures and emitting events on success/transition.
func (p *Poller) pollAccount(id string, forced bool) {
	p.pollWith(p.currentCtx(), id, forced)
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
