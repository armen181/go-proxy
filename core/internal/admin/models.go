package admin

import (
	"cmp"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
)

// The model list of the web UI and the phone app: the providers' own lists
// joined to one row per model, with the facts and prices that requests are
// sent and billed with, and the account the router would choose.

const (
	modelsDefaultDays = 30
	modelsMaxDays     = 90
	// maxPopular models are shown first; on a GoProxy that was hardly used,
	// the newest of the well-known families fill up to minPopular.
	maxPopular, minPopular = 12, 6
	// modelUseTTL is how long the counted requests are kept: counting reads
	// the whole request log.
	modelUseTTL = time.Minute
)

type modelsReply struct {
	Days     int               `json:"days"`
	Families []modelFamilyView `json:"families"`
}

type modelFamilyView struct {
	Name     string      `json:"name"`
	Requests int         `json:"requests"`
	Models   []modelView `json:"models"`
}

type modelView struct {
	Key    string `json:"key"`
	ID     string `json:"id"` // what a client writes
	Name   string `json:"name"`
	Family string `json:"family"`
	// Requests and LastUsed count the last Days days.
	Requests int        `json:"requests"`
	LastUsed *time.Time `json:"lastUsed,omitempty"`
	Pinned   bool       `json:"pinned"`
	Popular  bool       `json:"popular"` // shown first
	// Context, MaxOutput and Vision are the best a usable provider offers.
	Context   int          `json:"context,omitempty"`
	MaxOutput int          `json:"maxOutput,omitempty"`
	Vision    bool         `json:"vision"`
	Offers    []modelOffer `json:"offers"`
	// Next is the account the router would choose now, Because the reason;
	// Unavailable says why there is none.
	Next        *router.NextAccount `json:"next,omitempty"`
	Because     string              `json:"because,omitempty"`
	Unavailable string              `json:"unavailable,omitempty"`
	// OpencodeIDs are the model's ids in opencode's list, InOpencode whether
	// opencode shows it.
	OpencodeIDs []string `json:"opencodeIds"`
	InOpencode  bool     `json:"inOpencode"`

	created int64
}

type modelOffer struct {
	Provider config.ProviderKind `json:"provider"`
	ID       string              `json:"id"` // with the provider in front: always goes there first
	// Build is the date (month and day) of the build this provider serves.
	Build     string      `json:"build,omitempty"`
	Context   int         `json:"context,omitempty"`
	MaxOutput int         `json:"maxOutput,omitempty"`
	Vision    bool        `json:"vision"`
	Free      bool        `json:"free,omitempty"`
	Price     *modelPrice `json:"price,omitempty"` // nil: the provider publishes none
	Cheapest  bool        `json:"cheapest,omitempty"`
	// MonthlyUSD is what the Command Code plan allows for this model in a
	// month, Plans the same per OpenCode Go plan, PlanShare the part of the
	// list price that counts against the Open-Design plan.
	MonthlyUSD float64            `json:"monthlyUsd,omitempty"`
	Plans      map[string]float64 `json:"plans,omitempty"`
	PlanShare  float64            `json:"planShare,omitempty"`
	// Accounts are the accounts of the provider that are turned on. Usable is
	// false when none could serve, and Why says it.
	Accounts int    `json:"accounts"`
	Usable   bool   `json:"usable"`
	Why      string `json:"why,omitempty"`
}

// modelPrice is USD per 1M tokens; the peak prices are 0 when the provider
// charges nothing extra in peak hours.
type modelPrice struct {
	Input      float64     `json:"input"`
	Output     float64     `json:"output"`
	CacheRead  float64     `json:"cacheRead"`
	CacheWrite float64     `json:"cacheWrite"`
	PeakInput  float64     `json:"peakInput,omitempty"`
	PeakOutput float64     `json:"peakOutput,omitempty"`
	Long       []longPrice `json:"long,omitempty"`
}

// longPrice is the price of a request with more context than Over tokens.
type longPrice struct {
	Over   int     `json:"over"`
	Input  float64 `json:"input"`
	Output float64 `json:"output"`
}

// handleModels serves GET /api/models?days=1..90.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	days := modelsDefaultDays
	if q := r.URL.Query().Get("days"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 || n > modelsMaxDays {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "days must be 1 to " + strconv.Itoa(modelsMaxDays)})
			return
		}
		days = n
	}
	s.kickCatalogRefresh()
	writeJSON(w, http.StatusOK, modelsReply{Days: days, Families: families(s.modelViews(days))})
}

// handleModelPin serves PUT /api/models/pin {model, pinned}.
func (s *Server) handleModelPin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Model  string `json:"model"`
		Pinned bool   `json:"pinned"`
	}
	if err := decodeJSON(r, &body); err != nil || body.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "model is required"})
		return
	}
	key := config.ModelKey(body.Model)
	if body.Pinned && !slices.ContainsFunc(s.modelViews(modelsDefaultDays), func(m modelView) bool { return m.Key == key }) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "no provider has this model"})
		return
	}
	_, err := s.opts.Live.Update(func(c *config.Config) error {
		pins := slices.DeleteFunc(slices.Clone(c.Settings.PinnedModels), func(k string) bool { return k == key })
		if body.Pinned {
			pins = append(pins, key)
		}
		c.Settings.PinnedModels = pins
		return nil
	})
	if err == nil {
		err = s.persistConfig()
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// modelViews joins the three lists. Every row has at least one offer.
func (s *Server) modelViews(days int) []modelView {
	cfg := s.opts.Live.Get()
	use := s.modelUse(days)
	rows := map[string]*modelView{}
	var order []string
	add := func(name string, created int64, o modelOffer) {
		key := config.ModelKey(o.ID)
		m := rows[key]
		if m == nil {
			m = &modelView{Key: key, Family: modelFamily(o.ID)}
			rows[key] = m
			order = append(order, key)
		}
		if n := strings.TrimSpace(strings.TrimSuffix(name, o.Build)); m.Name == "" || m.Name == o.ID {
			m.Name = n
		}
		m.created = max(m.created, created)
		m.Offers = append(m.Offers, o)
	}
	s.openCodeOffers(cfg, add)
	s.commandOffers(cfg, add)
	s.openDesignOffers(cfg, add)

	out := make([]modelView, 0, len(order))
	for _, key := range order {
		m := rows[key]
		m.ID = clientID(m.Offers)
		markCheapest(m.Offers)
		usable := slices.ContainsFunc(m.Offers, func(o modelOffer) bool { return o.Usable })
		m.InOpencode = true
		for _, o := range m.Offers {
			if o.Usable || !usable {
				m.Context, m.MaxOutput, m.Vision = max(m.Context, o.Context), max(m.MaxOutput, o.MaxOutput), m.Vision || o.Vision
			}
			m.OpencodeIDs = append(m.OpencodeIDs, strings.TrimPrefix(o.ID, "opencode-go/"))
		}
		if oc := cfg.Settings.Opencode; oc.ModelsSet {
			m.InOpencode = slices.ContainsFunc(m.OpencodeIDs, func(id string) bool { return slices.Contains(oc.Models, id) })
		}
		if u, ok := use[key]; ok {
			m.Requests, m.LastUsed = u.requests, &u.last
		}
		m.Pinned = slices.Contains(cfg.Settings.PinnedModels, key)
		p := s.opts.Router.Preview(m.ID)
		m.Next, m.Because = p.Next, p.Because
		if p.Paused {
			m.Unavailable = "routing is paused"
		} else if p.Error != nil {
			m.Unavailable = p.Error.Message
		}
		out = append(out, *m)
	}
	markPopular(out)
	return out
}

type addOffer func(name string, created int64, o modelOffer)

func (s *Server) openCodeOffers(cfg *config.Config, add addOffer) {
	if s.opts.Client == nil {
		return
	}
	cat := s.opts.Client.Catalog()
	if cat == nil {
		return
	}
	table := pricing.Table(cfg.Prices)
	for _, m := range cat.Models {
		if !config.CanChat(config.ProviderOpenCode, m.ID) {
			continue
		}
		o := newOffer(cfg, config.ProviderOpenCode, m.ID, buildOf(m.CanonicalID, m.ID), table)
		o.Plans = m.PlanUsage
		if o.Price != nil && m.Cost != nil {
			for _, over := range m.Cost.Input.Overrides {
				out := m.Cost.Output.At(over.ContextGT + 1)
				o.Price.Long = append(o.Price.Long, longPrice{Over: over.ContextGT, Input: over.Price, Output: out.Price})
			}
		}
		add(cmp.Or(m.Name, m.ID), m.Created, o)
	}
}

func (s *Server) commandOffers(cfg *config.Config, add addOffer) {
	if s.opts.Command == nil {
		return
	}
	for _, e := range s.opts.Command.CommandCatalog() {
		o := newOffer(cfg, config.ProviderCommandCode, e.Slug, buildOf(e.Slug), nil)
		// Not e.MaxOutput: that is GoProxy's own default when no limit is published.
		o.Context, o.Vision = cmp.Or(e.ContextWindow, o.Context), e.Vision
		o.MonthlyUSD, o.Free = e.Monthly, e.Free
		add(cmp.Or(e.Name, e.Slug), 0, o)
	}
}

func (s *Server) openDesignOffers(cfg *config.Config, add addOffer) {
	if s.opts.OpenDesign == nil {
		return
	}
	cat := s.opts.OpenDesign.Catalog()
	if cat == nil {
		return
	}
	table := pricing.Table(cfg.Prices)
	for _, m := range cat.Models {
		// The plain id and its dated build are one model: the one a request gets.
		if !config.CanChat(config.ProviderOpenDesign, m.ID) || proxy.WireModel(config.ProviderOpenDesign, config.PlainModelName(m.ID)) != m.ID {
			continue
		}
		o := newOffer(cfg, config.ProviderOpenDesign, m.ID, buildOf(m.CanonicalID, m.ID), table)
		o.PlanShare = pricing.Multiplier(config.ProviderOpenDesign, m.ID)
		add(cmp.Or(m.Name, pricing.OpenDesignDisplayName(m.ID), m.ID), m.Created, o)
	}
}

// newOffer fills in what all providers have in common.
func newOffer(cfg *config.Config, p config.ProviderKind, id, build string, table config.PriceTable) modelOffer {
	f := config.FactsFor(p, id)
	prefix := string(p) + "/"
	if p == config.ProviderOpenCode {
		prefix = "opencode-go/"
	}
	o := modelOffer{Provider: p, ID: prefix + id, Build: build, Context: f.ContextWindow, MaxOutput: f.MaxOutput, Vision: f.Vision != nil && *f.Vision}
	if sh, ok := pricing.SheetFor(p, id, table); ok {
		o.Price = &modelPrice{Input: sh.In, Output: sh.Out, CacheRead: sh.CacheRead, CacheWrite: sh.CacheWrite, PeakInput: sh.PeakIn, PeakOutput: sh.PeakOut}
	}
	have := 0
	for _, a := range cfg.Accounts {
		if cmp.Or(a.Provider, config.ProviderOpenCode) == p {
			have++
			if a.Enabled {
				o.Accounts++
			}
		}
	}
	title := router.ProviderTitle(p)
	switch {
	case o.Accounts > 0:
		o.Usable = true
	case have == 1:
		o.Why = "your " + title + " account is turned off"
	case have > 1:
		o.Why = "all your " + title + " accounts are turned off"
	default:
		o.Why = "you have no " + title + " account"
	}
	return o
}

// clientID is the id to use in a client: the plain name when several
// providers have the model, so that GoProxy chooses, else the only one's.
func clientID(offers []modelOffer) string {
	if len(offers) == 1 && offers[0].Provider != config.ProviderOpenCode {
		return offers[0].ID
	}
	id := offers[0].ID
	return strings.ToLower(config.PlainModelName(id[strings.LastIndexByte(id, '/')+1:]))
}

// buildOf returns the date at the end of the first id that has one.
func buildOf(ids ...string) string {
	for _, id := range ids {
		if plain := config.PlainModelName(id); plain != id {
			return id[len(plain)+1:]
		}
	}
	return ""
}

// markCheapest marks the usable offers with the lowest price, when another one
// costs more.
func markCheapest(offers []modelOffer) {
	const same = 0.001
	var sums []float64
	counts := func(o modelOffer) bool { return o.Usable && o.Price != nil }
	sum := func(o modelOffer) float64 { return o.Price.Input + o.Price.Output }
	for _, o := range offers {
		if counts(o) {
			sums = append(sums, sum(o))
		}
	}
	if len(sums) == 0 || slices.Max(sums)-slices.Min(sums) < same {
		return
	}
	for i, o := range offers {
		offers[i].Cheapest = counts(o) && sum(o)-slices.Min(sums) < same
	}
}

type modelUse struct {
	requests int
	last     time.Time
}

// modelUseCache keeps the counted requests per number of days.
type modelUseCache struct {
	mu   sync.Mutex
	at   time.Time
	days int
	use  map[string]modelUse
}

// modelUse counts the requests per model over the last days.
func (s *Server) modelUse(days int) map[string]modelUse {
	if s.opts.Store == nil {
		return nil
	}
	c := &s.modelUses
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.use == nil || c.days != days || time.Since(c.at) > modelUseTTL {
		c.use, c.days, c.at = countModels(s.opts.Store.HistorySince(time.Now().AddDate(0, 0, -days))), days, time.Now()
	}
	return c.use
}

func countModels(list []store.RequestRecord) map[string]modelUse {
	out := map[string]modelUse{}
	for _, r := range list {
		if r.Model == "" {
			continue
		}
		key := config.ModelKey(r.Model)
		u := out[key]
		u.requests++
		if r.Time.After(u.last) {
			u.last = r.Time
		}
		out[key] = u
	}
	return out
}

// markPopular chooses the models that are shown first.
func markPopular(list []modelView) {
	idx := make([]int, len(list))
	for i := range idx {
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return cmp.Compare(list[b].Requests, list[a].Requests) })
	n := 0
	for _, i := range idx {
		if list[i].Pinned || (list[i].Requests > 0 && n < maxPopular) {
			list[i].Popular = true
			n++
		}
	}
	for _, name := range knownFamilies {
		if n >= minPopular {
			return
		}
		best := -1
		for i := range list {
			if list[i].Family == name && !list[i].Popular && (best < 0 || newer(list[i], list[best]) < 0) {
				best = i
			}
		}
		if best >= 0 && !slices.ContainsFunc(list, func(m modelView) bool { return m.Family == name && m.Popular }) {
			list[best].Popular = true
			n++
		}
	}
}

// families groups the models: most used family first, then the well-known
// ones, then by name. In a family the pinned models lead, then the most used.
func families(list []modelView) []modelFamilyView {
	var out []modelFamilyView
	at := map[string]int{}
	for _, m := range list {
		i, ok := at[m.Family]
		if !ok {
			i = len(out)
			at[m.Family] = i
			out = append(out, modelFamilyView{Name: m.Family})
		}
		out[i].Models = append(out[i].Models, m)
		out[i].Requests += m.Requests
	}
	first := func(b bool) int {
		if b {
			return 0
		}
		return 1
	}
	known := func(name string) int {
		if i := slices.Index(knownFamilies, name); i >= 0 {
			return i
		}
		return len(knownFamilies)
	}
	for _, f := range out {
		slices.SortStableFunc(f.Models, func(a, b modelView) int {
			return cmp.Or(cmp.Compare(first(a.Pinned), first(b.Pinned)), cmp.Compare(first(a.Popular), first(b.Popular)),
				cmp.Compare(b.Requests, a.Requests), newer(a, b))
		})
	}
	slices.SortStableFunc(out, func(a, b modelFamilyView) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), cmp.Compare(known(a.Name), known(b.Name)), cmp.Compare(a.Name, b.Name))
	})
	return out
}

var versionRe = regexp.MustCompile(`\d+(\.\d+)?`)

// newer orders models by their version number, highest first, then by name.
func newer(a, b modelView) int {
	version := func(m modelView) float64 {
		v, _ := strconv.ParseFloat(versionRe.FindString(m.Name), 64)
		return v
	}
	return cmp.Or(cmp.Compare(version(b), version(a)), cmp.Compare(a.Name, b.Name))
}

// knownFamilies in the order they are shown while nothing was used.
var knownFamilies = []string{"DeepSeek", "GLM", "Kimi", "Qwen", "MiniMax", "Claude", "GPT", "Gemini", "Grok"}

var familyNames = []struct{ start, name string }{
	{"deepseek", "DeepSeek"}, {"glm", "GLM"}, {"kimi", "Kimi"}, {"qwen", "Qwen"}, {"qwq", "Qwen"}, {"minimax", "MiniMax"},
	{"mimo", "MiMo"}, {"claude", "Claude"}, {"gpt", "GPT"}, {"gemini", "Gemini"}, {"gemma", "Gemma"}, {"grok", "Grok"},
	{"hy", "Hunyuan"}, {"hunyuan", "Hunyuan"}, {"longcat", "LongCat"}, {"llama", "Llama"}, {"mistral", "Mistral"},
	{"devstral", "Mistral"}, {"codestral", "Mistral"}, {"nemotron", "Nemotron"},
}

var letters = regexp.MustCompile(`^[a-z]+`)

// modelFamily names the family a model id belongs to: the known name of its
// first word, else that word.
func modelFamily(id string) string {
	word := letters.FindString(strings.ToLower(id[strings.LastIndexByte(id, '/')+1:]))
	for _, f := range familyNames {
		if word == f.start {
			return f.name
		}
	}
	if word == "" {
		return "Other"
	}
	return strings.ToUpper(word[:1]) + word[1:]
}
