package admin

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// openDesignModelsTTL bounds how often the Open-Design catalog is fetched for
// /api/state (the state endpoint is polled by the app).
const openDesignModelsTTL = time.Hour

// openDesignModelsTimeout caps one catalog fetch so /api/state never hangs on
// a slow upstream.
const openDesignModelsTimeout = 10 * time.Second

// openDesignModelView is the admin wire shape of one Open-Design model. The
// prices are Open-Design's published list prices per 1M tokens, else GoProxy's
// table (null when neither has the model). Multiplier is the share of the list
// price that counts against the Coding Plan.
type openDesignModelView struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	ContextWindow  int      `json:"contextWindow,omitempty"`
	Multiplier     float64  `json:"multiplier"`
	InGoPlan       bool     `json:"inGoPlan"`
	PriceIn        *float64 `json:"priceIn"`
	PriceOut       *float64 `json:"priceOut"`
	PriceCacheRead *float64 `json:"priceCacheRead"`
}

// openDesignCatalog is the hourly-cached Open-Design model list for /api/state.
type openDesignCatalog struct {
	mu     sync.Mutex
	models []openDesignModelView
	at     time.Time
}

// openDesignCached returns the Open-Design list for /api/state and whether it
// is fresh. It never waits on the network: when the list is due and an
// open-design account exists, one background refresh is started (at most one
// in flight). fresh is true when no refresh is needed or possible. The first
// enabled open-design account supplies the key; the key is used for the
// upstream call only and never appears in the result. Refreshes happen at most
// once per openDesignModelsTTL; a failed refresh keeps the last good list.
func (s *Server) openDesignCached() ([]openDesignModelView, bool) {
	c := &s.odCatalog
	c.mu.Lock()
	out := append([]openDesignModelView{}, c.models...)
	fresh := !c.at.IsZero() && time.Since(c.at) < openDesignModelsTTL
	c.mu.Unlock()
	if fresh || !s.openDesignConfigured() {
		return out, true
	}
	s.refresh.start("open-design", func() {
		_, _ = s.openDesignModelsFetch(false)
	})
	return out, false
}

// openDesignConfigured reports whether an enabled open-design account and a
// client exist, so a catalog fetch can be made.
func (s *Server) openDesignConfigured() bool {
	if s.opts.OpenDesign == nil || s.opts.Live == nil {
		return false
	}
	return enabledKey(s.opts.Live.Get().Accounts, config.ProviderOpenDesign) != ""
}

// openDesignModelsFetch fetches the list (force bypasses the hourly cache; the
// refresh-models action forces). It also reports why the
// list could not be refreshed: no client, no enabled open-design account, or
// the upstream fetch failed (the last good list is still returned then).
func (s *Server) openDesignModelsFetch(force bool) ([]openDesignModelView, error) {
	out := []openDesignModelView{}
	if s.opts.OpenDesign == nil || s.opts.Live == nil {
		return out, errors.New("open-design provider not configured")
	}
	key := enabledKey(s.opts.Live.Get().Accounts, config.ProviderOpenDesign)
	if key == "" {
		return out, errors.New("no enabled open-design account")
	}

	// The fetch runs without holding the lock, so /api/state reads of the
	// cached list never wait on it.
	c := &s.odCatalog
	c.mu.Lock()
	if !force && !c.at.IsZero() && time.Since(c.at) < openDesignModelsTTL {
		out = append(out, c.models...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), openDesignModelsTimeout)
	defer cancel()
	models, err := s.opts.OpenDesign.ModelsForce(ctx, key)
	// The public price list goes with it; without it the last prices stay.
	if perr := s.opts.OpenDesign.RefreshPrices(ctx, priceAge(force)); perr != nil {
		s.log.Printf("%v", perr)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = time.Now()
	if err != nil {
		s.log.Printf("open-design model catalog refresh failed: %v", err)
		return append(out, c.models...), err
	}
	c.models = buildOpenDesignModelViews(models)
	return append(out, c.models...), nil
}

// priceAge is how old the public price list may be: a forced refresh reads it
// again, the hourly one joins the daemon's own schedule.
func priceAge(force bool) time.Duration {
	if force {
		return 0
	}
	return openDesignModelsTTL
}

// enabledKey returns the key of the first enabled account of provider p, or
// "" when there is none. The key is used for upstream calls only.
func enabledKey(accts []config.Account, p config.ProviderKind) string {
	if keys := enabledKeys(accts, p); len(keys) > 0 {
		return keys[0]
	}
	return ""
}

// enabledKeys returns the keys of every enabled account of provider p.
func enabledKeys(accts []config.Account, p config.ProviderKind) []string {
	var out []string
	for _, a := range accts {
		if a.Provider == p && a.Enabled && a.Key != "" {
			out = append(out, a.Key)
		}
	}
	return out
}

// buildOpenDesignModelViews maps the Open-Design catalog onto the Coding Plan
// table and its prices (matched by normalized name).
func buildOpenDesignModelViews(models []upstream.Model) []openDesignModelView {
	prices := pricing.OpenDesignPrices(pricing.Table(nil))
	out := make([]openDesignModelView, 0, len(models))
	for _, m := range models {
		v := openDesignModelView{
			ID:         m.ID,
			Name:       pricing.OpenDesignDisplayName(m.ID),
			Multiplier: pricing.Multiplier(config.ProviderOpenDesign, m.ID),
			InGoPlan:   pricing.InOpenDesignPlan(m.ID),
		}
		if v.Name == "" {
			v.Name = m.ID
		}
		if cw := config.FactsFor(config.ProviderOpenDesign, m.ID).ContextWindow; cw > 0 {
			v.ContextWindow = cw
		}
		if p, ok := prices(m.ID); ok {
			v.PriceIn, v.PriceOut = &p.In, &p.Out
			if p.CacheRead > 0 {
				v.PriceCacheRead = &p.CacheRead
			}
		}
		out = append(out, v)
	}
	return out
}
