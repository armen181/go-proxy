package admin

import (
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/store"
)

// openDesignCountsTTL bounds how often the windows' requests are added up for
// /api/state, which open pages read every few seconds.
const openDesignCountsTTL = time.Minute

// openDesignCount is GoProxy's own count of one account's window.
type openDesignCount struct{ credits, listUSD float64 }

// openDesignCounts holds the last count per account and window name.
type openDesignCounts struct {
	mu   sync.Mutex
	at   time.Time
	byID map[string]map[string]openDesignCount
}

// attach fills the counts into an account's windows.
func (c *openDesignCounts) attach(accountID string, windows []QuotaWindowView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range windows {
		n := c.byID[accountID][windows[i].Name]
		windows[i].GoProxyCredits, windows[i].GoProxyListUSD = n.credits, n.listUSD
	}
}

// refreshOpenDesignCounts counts the Open-Design accounts' windows again in
// the background when the last count is older than openDesignCountsTTL.
func (s *Server) refreshOpenDesignCounts(accts []accounts.Account) {
	var od []accounts.Account
	for _, a := range accts {
		if a.Provider == config.ProviderOpenDesign {
			od = append(od, a)
		}
	}
	c := &s.odCounts
	c.mu.Lock()
	due := time.Since(c.at) >= openDesignCountsTTL
	c.mu.Unlock()
	if len(od) == 0 || !due {
		return
	}
	s.refresh.start("open-design-counts", func() {
		byID := s.countOpenDesign(od, time.Now())
		c.mu.Lock()
		c.byID, c.at = byID, time.Now()
		c.mu.Unlock()
	})
}

func (s *Server) countOpenDesign(accts []accounts.Account, now time.Time) map[string]map[string]openDesignCount {
	names := map[int64]string{18000: "rolling", 604800: "weekly"}
	windows := make([][]limitWindow, len(accts))
	since := now
	for i, a := range accts {
		windows[i] = windowsFor(a, now)
		for _, w := range windows[i] {
			if w.Start.Before(since) {
				since = w.Start
			}
		}
	}
	recs, cost := s.history(since), s.costFunc()
	out := make(map[string]map[string]openDesignCount, len(accts))
	for i, a := range accts {
		out[a.ID] = map[string]openDesignCount{}
		for _, w := range windows[i] {
			if name := names[w.Seconds]; name != "" {
				t := store.BuildWindowTotals(recs, a.ID, "", w.Start, now, cost)
				out[a.ID][name] = openDesignCount{credits: pricing.Credits(a.Provider, t.Charged), listUSD: t.ListUSD}
			}
		}
	}
	return out
}
