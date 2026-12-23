package proxy

import (
	"cmp"
	"context"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/guard"
	"github.com/goproxy/goproxy-core/internal/pricing"
)

const (
	// opencodeModelsTTL is how long a built model list is served before a
	// background rebuild starts.
	opencodeModelsTTL = 5 * time.Minute
	// opencodeModelsBuildTimeout bounds one build of the model list.
	opencodeModelsBuildTimeout = 5 * time.Second
)

// opencodeModelCache memoizes the model list. Only the very first build runs
// in a caller's request; afterwards a stale list is returned at once and one
// background rebuild refreshes it.
type opencodeModelCache struct {
	mu     sync.Mutex
	built  bool
	models []console.Model
	at     time.Time
	// inflight is non-nil while a build runs; it is closed when the build
	// ends.
	inflight chan struct{}
}

// OpencodeModels returns the model list opencode sees (see console.Model). The
// list is built from the OpenCode, Command Code and Open-Design catalogs, in
// that order. It never blocks on the network in steady state.
func (s *Server) OpencodeModels(ctx context.Context) []console.Model {
	c := &s.ocModels
	c.mu.Lock()
	if c.built {
		models := c.models
		if time.Since(c.at) > opencodeModelsTTL && c.inflight == nil {
			done := make(chan struct{})
			c.inflight = done
			go s.rebuildOpencodeModels(context.Background(), done)
		}
		c.mu.Unlock()
		return models
	}
	if done := c.inflight; done != nil {
		c.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil
		}
		c.mu.Lock()
		models := c.models
		c.mu.Unlock()
		return models
	}
	done := make(chan struct{})
	c.inflight = done
	c.mu.Unlock()

	s.rebuildOpencodeModels(ctx, done)

	c.mu.Lock()
	defer c.mu.Unlock()
	return c.models
}

// rebuildOpencodeModels builds the list under the build timeout and stores it.
// The build runs on a context detached from the caller, so a cancelled request
// cannot leave an empty list behind. It closes done when the store is updated.
//
// A build in which a catalog failed is not fresh: a previously built list is
// kept but marked stale, so the next call starts a rebuild. If nothing was
// built yet, the partial list is returned and the next call builds again.
func (s *Server) rebuildOpencodeModels(parent context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), opencodeModelsBuildTimeout)
	defer cancel()
	var models []console.Model
	var complete bool
	guard.Do("opencode model list", func() { models, complete = s.buildOpencodeModels(ctx) })

	c := &s.ocModels
	c.mu.Lock()
	switch {
	case complete:
		c.models = models
		c.built = true
		c.at = time.Now()
	case !c.built:
		c.models = models
	default:
		c.at = time.Time{}
	}
	c.inflight = nil
	c.mu.Unlock()
	close(done)
}

// buildOpencodeModels assembles the list. A catalog that fails is left out and
// only its count is logged; complete is false in that case.
func (s *Server) buildOpencodeModels(ctx context.Context) (out []console.Model, complete bool) {
	complete = true
	prices := pricing.Table(livePrices(s.liveCfg()))

	if s.opts.Client != nil {
		models, err := s.opts.Client.Models(ctx)
		if err != nil {
			complete = false
			log.Printf("opencode models: opencode catalog unavailable (0 models)")
		} else {
			for _, m := range models {
				if strings.Contains(m.ID, "embed") {
					continue
				}
				f := config.FactsFor(config.ProviderOpenCode, m.ID)
				cm := console.Model{
					Providers: []string{providerTitles[config.ProviderOpenCode]},
					ID:        m.ID,
					Name:      cmp.Or(m.Name, m.ID),
					Context:   f.ContextWindow,
					Output:    f.MaxOutput,
					Efforts:   f.Efforts,
					Tools:     true,
					Vision:    m.Vision || config.VisionCapable(config.ProviderOpenCode, m.ID),
				}
				if cm.Context == 0 {
					cm.Context = m.ContextLength
				}
				if cm.Output == 0 {
					cm.Output = m.MaxOutput
				}
				if p, ok := pricing.SheetFor(config.ProviderOpenCode, m.ID, prices); ok {
					cm.InputUSD, cm.OutputUSD = p.In, p.Out
					cm.CacheReadUSD, cm.CacheWriteUSD = p.CacheRead, p.CacheWrite
				}
				out = append(out, cm)
			}
		}
	}

	if s.opts.Command != nil {
		if keys := s.commandKeys(); len(keys) > 0 && s.opts.Command.CatalogDue() {
			_ = s.opts.Command.RefreshCatalog(ctx, keys) // logged there; the last list stays
		}
		for _, e := range s.opts.Command.CommandCatalog() {
			name := e.Name
			if name == "" {
				name = e.Slug
			}
			f := config.FactsFor(config.ProviderCommandCode, e.Slug)
			cm := console.Model{
				Providers:     []string{providerTitles[config.ProviderCommandCode]},
				ID:            "commandcode/" + e.Slug,
				Name:          name,
				Context:       e.ContextWindow,
				Output:        e.MaxOutput,
				InputUSD:      e.Input,
				OutputUSD:     e.Output,
				CacheReadUSD:  e.CacheRead,
				CacheWriteUSD: e.CacheWrite,
				Tools:         true,
				Vision:        e.Vision,
				Efforts:       f.Efforts,
			}
			if cm.Context == 0 {
				cm.Context = f.ContextWindow
			}
			if cm.Output == 0 {
				cm.Output = f.MaxOutput
			}
			out = append(out, cm)
		}
	}

	if s.opts.OpenDesign != nil {
		models, err := s.openDesignModels(ctx)
		if err != nil {
			complete = false
			log.Printf("opencode models: open-design catalog unavailable (0 models)")
		} else {
			odPrice := pricing.OpenDesignPrices(prices)
			for _, m := range models {
				name := cmp.Or(m.Name, pricing.OpenDesignDisplayName(m.ID), m.ID)
				f := config.FactsFor(config.ProviderOpenDesign, m.ID)
				cm := console.Model{
					Providers: []string{providerTitles[config.ProviderOpenDesign]},
					ID:        "open-design/" + m.ID,
					Name:      name,
					Context:   f.ContextWindow,
					Output:    f.MaxOutput,
					Efforts:   openDesignEfforts(m.ID, f.Efforts),
					Tools:     true,
					Vision:    m.Vision || config.VisionCapable(config.ProviderOpenDesign, m.ID),
				}
				if p, ok := odPrice(m.ID); ok {
					cm.InputUSD, cm.OutputUSD = p.In, p.Out
					cm.CacheReadUSD, cm.CacheWriteUSD = p.CacheRead, p.CacheWrite
				}
				out = append(out, cm)
			}
		}
	}
	return mergeOpencodeModels(out), complete
}

// openDesignVariantRe matches what Open-Design appends to a model name for a
// dated build or its economy tier.
var openDesignVariantRe = regexp.MustCompile(`-(\d{4}|eco)$`)

// openDesignEfforts returns the thinking efforts to offer for an Open-Design
// model. Its catalog does not list them, so they come from the set learned
// from its own replies, else from the same model in the OpenCode Go catalog.
// Offering one that Open-Design rejects is harmless: the request is repaired
// to an accepted effort and sent again (repairOpenDesignReasoningEffort).
func openDesignEfforts(id string, known []string) []string {
	if len(known) > 0 {
		return known
	}
	key := strings.ToLower(id)
	for _, k := range []string{key, openDesignVariantRe.ReplaceAllString(key, "")} {
		if e := openDesignReasoningEfforts[k]; len(e) > 0 {
			return e
		}
		if e := config.FactsFor(config.ProviderOpenCode, k).Efforts; len(e) > 0 {
			return e
		}
	}
	return nil
}

var providerTitles = map[config.ProviderKind]string{
	config.ProviderOpenCode:    "OpenCode Go",
	config.ProviderCommandCode: "Command Code",
	config.ProviderOpenDesign:  "Open-Design",
}

var datedModelRe = regexp.MustCompile(`-\d{4}$`)

// mergeOpencodeModels lists every model once, however many providers serve
// it: the owner picks a model and GoProxy picks the provider. The first entry
// wins, which is the plain OpenCode Go id where there is one; a provider
// prefix only puts that provider first, the others stay its fallback
// (router.Candidates). A dated build counts as its plain name when that name
// is listed too.
func mergeOpencodeModels(all []console.Model) []console.Model {
	keys := make(map[string]bool, len(all))
	for _, m := range all {
		keys[pricing.ModelKey(m.ID)] = true
	}
	at := make(map[string]int, len(all))
	out := make([]console.Model, 0, len(all))
	for _, m := range all {
		key := pricing.ModelKey(m.ID)
		if plain := pricing.ModelKey(datedModelRe.ReplaceAllString(m.ID, "")); keys[plain] {
			key = plain
		}
		i, seen := at[key]
		if !seen {
			at[key] = len(out)
			out = append(out, m)
			continue
		}
		e := &out[i]
		e.Aliases = append(e.Aliases, m.ID)
		for _, p := range m.Providers {
			if !slices.Contains(e.Providers, p) {
				e.Providers = append(e.Providers, p)
			}
		}
		if len(e.Efforts) == 0 {
			e.Efforts = m.Efforts
		}
		if e.Name == e.ID && m.Name != m.ID {
			e.Name = m.Name
		}
		e.Context, e.Output = cmp.Or(e.Context, m.Context), cmp.Or(e.Output, m.Output)
	}
	// Different models can still share a display name; their ids tell them
	// apart.
	count := make(map[string]int, len(out))
	for _, m := range out {
		count[m.Name]++
	}
	for i := range out {
		if count[out[i].Name] > 1 && out[i].Name != out[i].ID {
			out[i].Name += " (" + out[i].ID + ")"
		}
	}
	return out
}
