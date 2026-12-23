package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Catalog is one provider's model list as decoded from an upstream
// /v1/models body. Entries that cannot be used are skipped (recorded in
// Issues) instead of failing the whole list.
type Catalog struct {
	Provider  config.ProviderKind
	Models    []CatalogModel
	FetchedAt time.Time
	Stale     bool          // served after a failed refresh
	Issues    []DecodeIssue // skipped entries / bad fields; surfaced in /api/state
}

// DecodeIssue describes one problem found while decoding a catalog.
// Field == "" means the whole entry was skipped.
type DecodeIssue struct {
	Index int
	ID    string
	Field string
	Err   string
}

// CatalogModel is one decoded model with the facts the proxy needs.
type CatalogModel struct {
	ID, Name, CanonicalID, Family, OwnedBy, Type, Recommended string // Type ""⇒"chat"
	Created                                                   int64
	InputMIME, OutputMIME                                     []string
	Vision                                                    bool
	Limit                                                     struct{ Context, Input, Output int } // 0 = unknown
	Efforts                                                   []string                             // capabilities.reasoning.effort
	Tools                                                     bool
	Cost                                                      *Cost // nil = unknown (NOT free)
	APIs                                                      map[string]APIInfo
	PlanUsage                                                 map[string]float64 // go.monthly_usage
	Endpoints                                                 []string           // supported_endpoints (Command Code)
}

// Cost is the per-million-token price sheet of one model.
type Cost struct {
	Input, Output Rate
	Multipliers   []Multiplier
}

// Rate is one price point. CacheWrite is a flat number, or the shortest-TTL
// value when upstream sends an object such as {"30m":x,"12h":y}.
type Rate struct {
	Price, CacheRead, CacheWrite float64
	Overrides                    []RateOverride // when.context.gt
}

// RateOverride applies to requests whose context exceeds ContextGT tokens.
type RateOverride struct {
	ContextGT                    int
	Price, CacheRead, CacheWrite float64
}

// At returns the effective rate for a request with contextTokens of context:
// the override with the largest threshold below contextTokens, else the base.
func (r Rate) At(contextTokens int) Rate {
	best := -1
	for i, o := range r.Overrides {
		if contextTokens > o.ContextGT && (best < 0 || o.ContextGT > r.Overrides[best].ContextGT) {
			best = i
		}
	}
	if best < 0 {
		return Rate{Price: r.Price, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}
	}
	o := r.Overrides[best]
	return Rate{Price: o.Price, CacheRead: o.CacheRead, CacheWrite: o.CacheWrite}
}

// Multiplier scales the price while its time window is active.
type Multiplier struct {
	Factor   float64
	Weekdays uint8                    // bit i = time.Weekday(i); 0 = every day
	Windows  []struct{ From, To int } // minutes since 00:00 UTC, [From,To)
	Unknown  bool                     // unknown "when" operator ⇒ never applied
}

// FactorAt returns the product of the multipliers active at t (UTC).
func (c Cost) FactorAt(t time.Time) float64 {
	t = t.UTC()
	f := 1.0
	for _, m := range c.Multipliers {
		if m.active(t) {
			f *= m.Factor
		}
	}
	return f
}

func (m Multiplier) active(t time.Time) bool {
	if m.Unknown {
		return false
	}
	if m.Weekdays != 0 && m.Weekdays&(1<<uint(t.Weekday())) == 0 {
		return false
	}
	if len(m.Windows) == 0 {
		return true
	}
	minute := t.Hour()*60 + t.Minute()
	for _, w := range m.Windows {
		if w.From <= w.To {
			if minute >= w.From && minute < w.To {
				return true
			}
		} else if minute >= w.From || minute < w.To { // wraps midnight
			return true
		}
	}
	return false
}

// APIInfo describes one wire API a model can be called through.
type APIInfo struct{ BaseURL, ReasoningField string }

// entryDecoder records field-level decode problems for one catalog entry.
type entryDecoder struct {
	index  int
	id     string
	issues *[]DecodeIssue
}

func (d entryDecoder) fail(field string, err error) {
	*d.issues = append(*d.issues, DecodeIssue{Index: d.index, ID: d.id, Field: field, Err: err.Error()})
}

// DecodeCatalog decodes an OpenAI-style {"data":[...]} model list. Both the
// nested OpenCode shape and the flat Open-Design shape are accepted. Only a
// body without a data array is an error; bad entries are skipped and bad
// fields are recorded in Issues. logf (optional) receives one summary line.
func DecodeCatalog(r io.Reader, p config.ProviderKind, logf func(string, ...any)) (*Catalog, error) {
	var env struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(r).Decode(&env); err != nil {
		return nil, fmt.Errorf("decode catalog: %w", err)
	}
	if env.Data == nil {
		return nil, errors.New("decode catalog: no data array")
	}
	cat := &Catalog{Provider: p}
	seen := make(map[string]bool, len(env.Data))
	for i, item := range env.Data {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item, &fields); err != nil {
			cat.Issues = append(cat.Issues, DecodeIssue{Index: i, Err: "entry is not an object"})
			continue
		}
		var id string
		if err := json.Unmarshal(fields["id"], &id); err != nil || id == "" {
			cat.Issues = append(cat.Issues, DecodeIssue{Index: i, Err: "missing id"})
			continue
		}
		if seen[id] {
			cat.Issues = append(cat.Issues, DecodeIssue{Index: i, ID: id, Err: "duplicate id"})
			continue
		}
		seen[id] = true
		d := entryDecoder{index: i, id: id, issues: &cat.Issues}
		cat.Models = append(cat.Models, decodeCatalogModel(fields, id, d))
	}
	if logf != nil {
		logf("catalog %s: decoded=%d issues=%d", p, len(cat.Models), len(cat.Issues))
	}
	return cat, nil
}

func decodeCatalogModel(f map[string]json.RawMessage, id string, d entryDecoder) CatalogModel {
	m := CatalogModel{ID: id, Type: "chat"}
	str := func(key string, dst *string) {
		raw, ok := f[key]
		if !ok {
			return
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			d.fail(key, err)
		}
	}
	str("name", &m.Name)
	str("canonical_id", &m.CanonicalID)
	str("family", &m.Family)
	str("owned_by", &m.OwnedBy)
	str("recommended_api", &m.Recommended)
	var typ string
	if raw, ok := f["type"]; ok {
		if err := json.Unmarshal(raw, &typ); err != nil {
			d.fail("type", err)
		} else if typ != "" {
			m.Type = typ
		}
	}
	if raw, ok := f["created"]; ok {
		if err := json.Unmarshal(raw, &m.Created); err != nil {
			d.fail("created", err)
		}
	}

	// Modalities: object form {"input":[...],"output":[...]} or the legacy
	// list form (input only). Flat Open-Design keys are accepted too.
	if raw, ok := f["modalities"]; ok {
		in, out, ok := parseModalities(raw)
		if !ok {
			d.fail("modalities", errors.New("unsupported shape"))
		}
		m.InputMIME, m.OutputMIME = in, out
	}
	for _, key := range []string{"input_modalities", "inputModalities"} {
		if raw, ok := f[key]; ok {
			var in []string
			if err := json.Unmarshal(raw, &in); err != nil {
				d.fail(key, err)
			}
			m.InputMIME = append(m.InputMIME, in...)
		}
	}
	for _, v := range m.InputMIME {
		if isImageModality(v) {
			m.Vision = true
		}
	}
	if raw, ok := f["vision"]; ok {
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			d.fail("vision", err)
		} else if v {
			m.Vision = true
		}
	}

	// Limits: nested limit{} (OpenCode) or flat context_length /
	// max_output_tokens (Open-Design). Nested values win when present.
	if raw, ok := f["context_length"]; ok {
		if err := json.Unmarshal(raw, &m.Limit.Context); err != nil {
			d.fail("context_length", err)
		}
	}
	if raw, ok := f["max_output_tokens"]; ok {
		if err := json.Unmarshal(raw, &m.Limit.Output); err != nil {
			d.fail("max_output_tokens", err)
		}
	}
	if raw, ok := f["limit"]; ok {
		var l struct{ Context, Input, Output int }
		if err := json.Unmarshal(raw, &l); err != nil {
			d.fail("limit", err)
		} else {
			if l.Context > 0 {
				m.Limit.Context = l.Context
			}
			if l.Input > 0 {
				m.Limit.Input = l.Input
			}
			if l.Output > 0 {
				m.Limit.Output = l.Output
			}
		}
	}

	if raw, ok := f["capabilities"]; ok {
		var c struct {
			Tools     json.RawMessage `json:"tools"`
			Reasoning struct {
				Effort []string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			d.fail("capabilities", err)
		} else {
			m.Efforts = c.Reasoning.Effort
			m.Tools = parseToolsFlag(c.Tools)
		}
	}
	if raw, ok := f["cost"]; ok {
		cost, err := decodeCost(raw)
		if err != nil {
			d.fail("cost", err)
		}
		m.Cost = cost
	}
	if raw, ok := f["api"]; ok {
		var apis map[string]struct {
			BaseURL       string `json:"base_url"`
			Compatibility struct {
				ReasoningField string `json:"reasoning_field"`
			} `json:"compatibility"`
		}
		if err := json.Unmarshal(raw, &apis); err != nil {
			d.fail("api", err)
		} else if len(apis) > 0 {
			m.APIs = make(map[string]APIInfo, len(apis))
			for k, v := range apis {
				m.APIs[k] = APIInfo{BaseURL: v.BaseURL, ReasoningField: v.Compatibility.ReasoningField}
			}
		}
	}
	if raw, ok := f["supported_endpoints"]; ok {
		if err := json.Unmarshal(raw, &m.Endpoints); err != nil {
			d.fail("supported_endpoints", err)
		}
	}
	if raw, ok := f["go"]; ok {
		var g struct {
			MonthlyUsage map[string]float64 `json:"monthly_usage"`
		}
		if err := json.Unmarshal(raw, &g); err != nil {
			d.fail("go", err)
		} else {
			m.PlanUsage = g.MonthlyUsage
		}
	}
	return m
}

func parseModalities(raw json.RawMessage) (in, out []string, ok bool) {
	var obj struct {
		Input  []string `json:"input"`
		Output []string `json:"output"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.Input, obj.Output, true
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil, true
	}
	return nil, nil, false
}

// parseToolsFlag accepts tools: true|false or tools: {"supported": bool}.
func parseToolsFlag(raw json.RawMessage) bool {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var o struct {
		Supported bool `json:"supported"`
	}
	return json.Unmarshal(raw, &o) == nil && o.Supported
}

// wireCache is a cache block: read is a number, write is a number or a
// TTL-keyed object.
type wireCache struct {
	Read  *float64        `json:"read"`
	Write json.RawMessage `json:"write"`
}

type wireRate struct {
	Price     *float64   `json:"price"`
	Cache     *wireCache `json:"cache"`
	Overrides []struct {
		When  json.RawMessage `json:"when"`
		Price *float64        `json:"price"`
		Cache *wireCache      `json:"cache"`
	} `json:"overrides"`
}

func decodeCost(raw json.RawMessage) (*Cost, error) {
	var w struct {
		Text *struct {
			Input  *wireRate `json:"input"`
			Output *wireRate `json:"output"`
		} `json:"text"`
		Multipliers []struct {
			When   json.RawMessage `json:"when"`
			Factor float64         `json:"factor"`
		} `json:"multipliers"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, err
	}
	if w.Text == nil || w.Text.Input == nil || w.Text.Output == nil {
		return nil, errors.New("cost.text.input and cost.text.output are required")
	}
	c := &Cost{Input: w.Text.Input.toRate(), Output: w.Text.Output.toRate()}
	for _, mu := range w.Multipliers {
		days, wins, unknown := parseWhen(mu.When)
		c.Multipliers = append(c.Multipliers, Multiplier{
			Factor: mu.Factor, Weekdays: days, Windows: wins, Unknown: unknown,
		})
	}
	return c, nil
}

func (w *wireRate) toRate() Rate {
	var r Rate
	if w.Price != nil {
		r.Price = *w.Price
	}
	if w.Cache != nil {
		if w.Cache.Read != nil {
			r.CacheRead = *w.Cache.Read
		}
		r.CacheWrite = parseCacheWrite(w.Cache.Write)
	}
	for _, o := range w.Overrides {
		gt, ok := contextGT(o.When)
		if !ok {
			continue
		}
		ov := RateOverride{ContextGT: gt, Price: r.Price, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}
		if o.Price != nil {
			ov.Price = *o.Price
		}
		if o.Cache != nil {
			if o.Cache.Read != nil {
				ov.CacheRead = *o.Cache.Read
			}
			if len(o.Cache.Write) > 0 {
				ov.CacheWrite = parseCacheWrite(o.Cache.Write)
			}
		}
		r.Overrides = append(r.Overrides, ov)
	}
	return r
}

// parseCacheWrite returns a flat number, or the value of the shortest TTL in
// an object such as {"30m":0.25,"12h":0.5}.
func parseCacheWrite(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var byTTL map[string]float64
	if json.Unmarshal(raw, &byTTL) != nil {
		return 0
	}
	var best float64
	var bestTTL time.Duration
	found := false
	for k, v := range byTTL {
		d, ok := parseTTL(k)
		if !ok {
			continue
		}
		if !found || d < bestTTL {
			best, bestTTL, found = v, d, true
		}
	}
	return best
}

func parseTTL(s string) (time.Duration, bool) {
	if strings.HasSuffix(s, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if err != nil {
			return 0, false
		}
		return time.Duration(n) * 24 * time.Hour, true
	}
	d, err := time.ParseDuration(s)
	return d, err == nil
}

// contextGT extracts N from when: {"context":{"gt":N}}.
func contextGT(raw json.RawMessage) (int, bool) {
	var w struct {
		Context *struct {
			GT *int `json:"gt"`
		} `json:"context"`
	}
	if json.Unmarshal(raw, &w) != nil || w.Context == nil || w.Context.GT == nil {
		return 0, false
	}
	return *w.Context.GT, true
}

// minuteWindow is [From,To) in minutes since 00:00 UTC.
type minuteWindow = struct{ From, To int }

// cond is one conjunction of day and hour conditions.
type cond struct {
	days    uint8
	win     *minuteWindow // nil = whole day
	unknown bool
}

func (a cond) and(b cond) cond {
	out := cond{unknown: a.unknown || b.unknown}
	switch {
	case a.days == 0:
		out.days = b.days
	case b.days == 0:
		out.days = a.days
	default:
		out.days = a.days & b.days
	}
	switch {
	case a.win == nil:
		out.win = b.win
	case b.win == nil:
		out.win = a.win
	default:
		w := minuteWindow{From: max(a.win.From, b.win.From), To: min(a.win.To, b.win.To)}
		if w.To < w.From {
			w.To = w.From
		}
		out.win = &w
	}
	return out
}

var weekdayBits = map[string]uint8{
	"sun": 1 << 0, "mon": 1 << 1, "tue": 1 << 2, "wed": 1 << 3,
	"thu": 1 << 4, "fri": 1 << 5, "sat": 1 << 6,
}

func parseDays(raw json.RawMessage) (uint8, bool) {
	var w struct {
		In []string `json:"in"`
	}
	if json.Unmarshal(raw, &w) != nil || len(w.In) == 0 {
		return 0, false
	}
	var bits uint8
	for _, name := range w.In {
		b, ok := weekdayBits[strings.ToLower(name)]
		if !ok {
			return 0, false
		}
		bits |= b
	}
	return bits, true
}

func parseHours(raw json.RawMessage) (*minuteWindow, bool) {
	var ops map[string]string
	if json.Unmarshal(raw, &ops) != nil || len(ops) == 0 {
		return nil, false
	}
	w := minuteWindow{From: 0, To: 24 * 60}
	for op, v := range ops {
		m, ok := parseHHMM(v)
		if !ok {
			return nil, false
		}
		switch op {
		case "gte":
			w.From = m
		case "gt":
			w.From = m + 1
		case "lt":
			w.To = m
		case "lte":
			w.To = m + 1
		default:
			return nil, false
		}
	}
	return &w, true
}

func parseHHMM(s string) (int, bool) {
	h, m, ok := strings.Cut(s, ":")
	if !ok {
		return 0, false
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 24 || mm < 0 || mm > 59 || (hh == 24 && mm != 0) {
		return 0, false
	}
	return hh*60 + mm, true
}

// parseCond reads one object of conditions (utc_days, utc_hours, all). Any
// other key makes the condition unknown.
func parseCond(obj map[string]json.RawMessage) cond {
	c := cond{}
	for k, v := range obj {
		switch k {
		case "utc_days":
			d, ok := parseDays(v)
			c = c.and(cond{days: d, unknown: !ok})
		case "utc_hours":
			w, ok := parseHours(v)
			c = c.and(cond{win: w, unknown: !ok})
		case "all":
			var items []map[string]json.RawMessage
			if json.Unmarshal(v, &items) != nil {
				c.unknown = true
				continue
			}
			for _, it := range items {
				c = c.and(parseCond(it))
			}
		default:
			c.unknown = true
		}
	}
	return c
}

// parseWhen turns a multiplier's "when" into a weekday mask and hour windows.
// "any" is a list of alternatives that must all share one weekday set;
// anything else unknown makes the whole multiplier unknown (never applied).
func parseWhen(raw json.RawMessage) (days uint8, windows []minuteWindow, unknown bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return 0, nil, true
	}
	anyRaw, hasAny := obj["any"]
	rest := make(map[string]json.RawMessage, len(obj))
	for k, v := range obj {
		if k != "any" {
			rest[k] = v
		}
	}
	base := parseCond(rest)
	if !hasAny {
		if base.unknown {
			return 0, nil, true
		}
		if base.win != nil {
			windows = []minuteWindow{*base.win}
		}
		return base.days, windows, false
	}
	var alts []map[string]json.RawMessage
	if json.Unmarshal(anyRaw, &alts) != nil || len(alts) == 0 {
		return 0, nil, true
	}
	for i, alt := range alts {
		c := base.and(parseCond(alt))
		if c.unknown {
			return 0, nil, true
		}
		if i == 0 {
			days = c.days
		} else if c.days != days {
			return 0, nil, true
		}
		if c.win == nil {
			windows = append(windows, minuteWindow{From: 0, To: 24 * 60})
		} else {
			windows = append(windows, *c.win)
		}
	}
	return days, windows, false
}
