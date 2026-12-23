package upstream

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
)

// catalogFacts adapts one decoded Catalog to config.FactsSource. Entries are
// indexed by their bare, lowercase id (vendor prefix dropped).
type catalogFacts struct {
	label string
	byID  map[string]config.Facts
}

// FactsFromCatalog builds the facts source of one catalog snapshot.
func FactsFromCatalog(cat *Catalog) config.FactsSource {
	src := &catalogFacts{
		label: fmt.Sprintf("live:%s@%s", cat.Provider, cat.FetchedAt.UTC().Format("2006-01-02T15:04:05Z")),
		byID:  make(map[string]config.Facts, len(cat.Models)),
	}
	for _, m := range cat.Models {
		src.byID[bareKey(m.ID)] = factsOfModel(m, src.label)
	}
	return src
}

// Facts implements config.FactsSource.
func (c *catalogFacts) Facts(model string) (config.Facts, bool) {
	f, ok := c.byID[bareKey(model)]
	return f, ok
}

func bareKey(model string) string {
	m := strings.TrimSpace(model)
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	return strings.ToLower(m)
}

// factsOfModel maps one catalog entry onto the proxy's facts. Protocols come
// from the upstream "api" map, with the recommended API first. A model whose
// APIs are all non-proxyable is Unsupported. Absent api data leaves the
// protocols unknown so the static tables apply.
func factsOfModel(m CatalogModel, label string) config.Facts {
	f := config.Facts{
		ContextWindow: m.Limit.Context,
		InputLimit:    m.Limit.Input,
		MaxOutput:     m.Limit.Output,
		Efforts:       m.Efforts,
		Source:        label,
	}
	if len(m.InputMIME) > 0 || m.Vision {
		v := m.Vision
		f.Vision = &v
	}
	if len(m.APIs) == 0 {
		f.Unsupported = len(m.Endpoints) > 0 && !slices.ContainsFunc(m.Endpoints, chatEndpoint)
		return f
	}
	seen := map[config.ModelProtocol]bool{}
	add := func(key string) {
		if p, ok := config.ProtocolForAPI(key); ok && !seen[p] {
			seen[p] = true
			f.Protocols = append(f.Protocols, p)
		}
	}
	add(m.Recommended)
	keys := make([]string, 0, len(m.APIs))
	for k := range m.APIs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(k)
	}
	f.Unsupported = len(f.Protocols) == 0
	return f
}

// chatEndpoint reports whether a "supported_endpoints" entry (Command Code) is
// one that answers a conversation.
func chatEndpoint(e string) bool {
	return strings.HasSuffix(e, "/chat/completions") || strings.HasSuffix(e, "/responses") || strings.HasSuffix(e, "/messages") ||
		e == "chat/completions" || e == "responses" || e == "messages"
}

// setLiveFactsSink returns the onUpdate callback of a catalog store: every
// successful refresh (and the persisted boot copy) becomes the provider's live
// facts.
func setLiveFactsSink(p config.ProviderKind) func(*Catalog) {
	return func(cat *Catalog) {
		config.SetLiveFacts(p, FactsFromCatalog(cat))
		pricing.SetLiveCatalog(p, catalogPrices(cat))
		config.SetModelNames(p, modelNames(cat))
	}
}

// modelNames are the models of a list that can answer a conversation.
func modelNames(cat *Catalog) []config.ModelName {
	var out []config.ModelName
	for _, m := range cat.Models {
		if m.Type == "chat" && !factsOfModel(m, "").Unsupported && !goatByName[NormalizeModelName(m.ID)].Decision {
			out = append(out, config.ModelName{ID: m.ID, Canonical: m.CanonicalID})
		}
	}
	return out
}

// catalogPrices adapts one decoded Catalog to pricing.LiveSource. The request's
// context tier picks the input and output rates (Rate.At); a catalog that
// publishes multipliers gives the time factor (Cost.FactorAt), which replaces
// the built-in peak doubling. An entry without a price sheet is not priced.
func catalogPrices(cat *Catalog) pricing.LiveSource {
	sheets := make(map[string]*Cost, len(cat.Models))
	for _, m := range cat.Models {
		if m.Cost != nil {
			sheets[bareKey(m.ID)] = m.Cost
		}
	}
	return func(model string, contextTokens int, at time.Time) (pricing.LivePrice, bool) {
		c, ok := sheets[bareKey(model)]
		if !ok {
			return pricing.LivePrice{}, false
		}
		in, out := c.Input.At(contextTokens), c.Output.At(contextTokens)
		lp := pricing.LivePrice{
			Input:  pricing.LiveRate{Price: in.Price, CacheRead: in.CacheRead, CacheWrite: in.CacheWrite},
			Output: pricing.LiveRate{Price: out.Price, CacheRead: out.CacheRead, CacheWrite: out.CacheWrite},
		}
		if len(c.Multipliers) > 0 {
			lp.Factor = c.FactorAt(at)
		}
		return lp, true
	}
}

// commandBuiltinFacts is the static Command Code GOAT layer: vision and context
// per slug. It is installed as the Command Code builtin layer at startup.
type commandBuiltinFacts struct{}

// CommandBuiltinFacts returns the builtin facts source of the Command Code
// GOAT catalog (vision flags and context windows).
func CommandBuiltinFacts() config.FactsSource { return commandBuiltinFacts{} }

// Facts implements config.FactsSource. Slugs match on the normalized name.
func (commandBuiltinFacts) Facts(model string) (config.Facts, bool) {
	if m, ok := goatByName[NormalizeModelName(model)]; ok {
		v := catalogVision(m.Slug)
		return config.Facts{ContextWindow: m.Context, Vision: &v, Unsupported: m.Decision, Source: "builtin"}, true
	}
	return config.Facts{}, false
}
