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
// prices are GoProxy's per-1M list prices (null when the price table has no
// row for the id). Multiplier is the credits-per-dollar GoProxy charges with;
// PublishedMultiplier is set only when the published value differs.
type openDesignModelView struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	ContextWindow       int      `json:"contextWindow,omitempty"`
	Multiplier          float64  `json:"multiplier"`
	PublishedMultiplier float64  `json:"publishedMultiplier,omitempty"`
	InGoPlan            bool     `json:"inGoPlan"`
	PriceIn             *float64 `json:"priceIn"`
	PriceOut            *float64 `json:"priceOut"`
	PriceCacheRead      *float64 `json:"priceCacheRead"`
}

// openDesignCatalog is the hourly-cached Open-Design model list for /api/state.
type openDesignCatalog struct {
	mu     sync.Mutex
	models []openDesignModelView
	at     time.Time
}

// openDesignModels returns the Open-Design catalog for the UI. The first
// enabled open-design account supplies the key; the key is used for the
// upstream call only and never appears in the result. Without such an account
// (or without a configured client) the list is empty and nothing is fetched.
// Refreshes happen at most once per openDesignModelsTTL; a failed refresh
// keeps the last good list.
func (s *Server) openDesignModels() []openDesignModelView {
	out, _ := s.openDesignCached()
	return out
}

// openDesignCached returns the Open-Design list held in memory and whether it
// is fresh. It never waits on the network: when the list is due and an
// open-design account exists, one background refresh is started (at most one
// in flight). fresh is true when no refresh is needed or possible.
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

// openDesignModelsCached is openDesignModels; force bypasses the hourly cache
// (the Models page "Refresh catalog" action).
func (s *Server) openDesignModelsCached(force bool) []openDesignModelView {
	out, _ := s.openDesignModelsFetch(force)
	return out
}

// openDesignModelsFetch is openDesignModelsCached that also reports why the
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

// enabledKey returns the key of the first enabled account of provider p, or
// "" when there is none. The key is used for upstream calls only.
func enabledKey(accts []config.Account, p config.ProviderKind) string {
	for _, a := range accts {
		if a.Provider == p && a.Enabled && a.Key != "" {
			return a.Key
		}
	}
	return ""
}

// buildOpenDesignModelViews maps the Open-Design catalog onto the Coding Plan
// table and the GoProxy price table (matched by normalized name).
func buildOpenDesignModelViews(models []upstream.Model) []openDesignModelView {
	table := pricing.Table(nil)
	byKey := make(map[string]config.PriceRow, len(table))
	for id, row := range table {
		byKey[pricing.ModelKey(id)] = row
	}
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
		if pub, ok := pricing.OpenDesignPublishedMultiplier(m.ID); ok {
			v.PublishedMultiplier = pub
		}
		if cw := config.FactsFor(config.ProviderOpenDesign, m.ID).ContextWindow; cw > 0 {
			v.ContextWindow = cw
		}
		if row, ok := byKey[pricing.ModelKey(m.ID)]; ok {
			in, outP, cr := row.In, row.Out, row.CacheRead
			v.PriceIn, v.PriceOut, v.PriceCacheRead = &in, &outP, &cr
		}
		out = append(out, v)
	}
	return out
}
