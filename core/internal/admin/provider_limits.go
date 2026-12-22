package admin

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/usagepool"
)

// limitWindow is one provider limit window of an account: when it started
// (or "the last N hours" for a sliding window), when it resets, what the
// provider last reported, and GoProxy's own count of the same requests.
type limitWindow struct {
	Label    string     `json:"label"`
	Seconds  int64      `json:"seconds"`
	Start    time.Time  `json:"start"`
	ResetsAt *time.Time `json:"resetsAt,omitempty"`
	// Sliding: the window is "the last N hours", not a block with a start.
	Sliding  bool                `json:"sliding"`
	Provider *providerFigure     `json:"provider,omitempty"`
	GoProxy  *store.WindowTotals `json:"goproxy"`
	// GoProxyCredits is GoProxy's charged amount in the provider's credits
	// (Open-Design), to compare with Provider.Used directly.
	GoProxyCredits float64 `json:"goproxyCredits,omitempty"`
}

// providerFigure is the provider's own reading of a window (from its usage
// API, as polled): used and limit in credits (Open-Design) or USD.
type providerFigure struct {
	Percent float64    `json:"percent"`
	Used    float64    `json:"used"`
	Limit   float64    `json:"limit"`
	Unit    string     `json:"unit"`
	ReadAt  *time.Time `json:"readAt,omitempty"`
}

type limitAccount struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Provider string        `json:"provider"`
	Tier     string        `json:"tier,omitempty"`
	Windows  []limitWindow `json:"windows"`
}

// timePtr is nil for the zero time (so JSON omits it).
func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// pricer prices requests from the configured prices (over the built-in
// table) and the live peak schedule.
func (s *Server) pricer() pricing.Pricer {
	var configured config.PriceTable
	if s.opts.Live != nil {
		if cfg := s.opts.Live.Get(); cfg != nil {
			configured = cfg.Prices
		}
	}
	sched := peak.DeepSeek()
	if s.opts.PeakSchedule != nil {
		sched = s.opts.PeakSchedule()
	}
	return pricing.Pricer{Prices: pricing.Table(configured), Peak: sched}
}

// costFunc prices a record (list value, charged amount, known price).
func (s *Server) costFunc() store.CostFunc {
	p := s.pricer()
	return func(rec *store.RequestRecord) (float64, float64, bool) {
		return p.CostOf(config.ProviderKind(rec.Provider), rec.Model, rec.Tokens, rec.Requests(), rec.Sent())
	}
}

// statsCost re-prices records for Statistics: the charged amount, or the
// stored estimate for models without a price.
func (s *Server) statsCost() func(*store.RequestRecord) float64 {
	cf := s.costFunc()
	return func(rec *store.RequestRecord) float64 {
		t := rec.Tokens
		if t.Input+t.Output+t.Cached+t.CacheWrite == 0 {
			return rec.EstimatedCost // nothing to re-price from
		}
		if _, charged, known := cf(rec); known {
			return charged
		}
		return rec.EstimatedCost
	}
}

// windowsFor derives an account's limit windows from its last provider
// reading. A window whose reset time is unknown or past is shown as sliding
// ("the last N hours").
func windowsFor(a accounts.Account, now time.Time) []limitWindow {
	block := func(label string, d time.Duration, resets time.Time, start func(time.Time) time.Time) limitWindow {
		w := limitWindow{Label: label, Seconds: int64(d / time.Second)}
		if resets.IsZero() || !resets.After(now) {
			w.Sliding, w.Start = true, now.Add(-d)
			return w
		}
		w.ResetsAt = timePtr(resets)
		w.Start = start(resets)
		if w.Start.After(now) {
			w.Sliding, w.Start, w.ResetsAt = true, now.Add(-d), nil
		}
		return w
	}
	minus := func(d time.Duration) func(time.Time) time.Time {
		return func(t time.Time) time.Time { return t.Add(-d) }
	}
	if a.Provider == config.ProviderOpenDesign {
		var out []limitWindow
		if c := a.Quota.Control; c != nil {
			for _, cw := range c.Windows {
				if cw.DurationSeconds <= 0 {
					continue
				}
				d := time.Duration(cw.DurationSeconds) * time.Second
				label := cw.Name
				switch cw.DurationSeconds {
				case 18000:
					label = "5-hour limit"
				case 604800:
					label = "7-day limit"
				}
				w := block(label, d, cw.ResetsAt, minus(d))
				fig := &providerFigure{Used: cw.UsedCredits, Limit: cw.LimitCredits, Unit: "credits", ReadAt: timePtr(c.ReadAt)}
				if cw.LimitCredits > 0 {
					fig.Percent = cw.UsedCredits / cw.LimitCredits * 100
				}
				w.Provider = fig
				out = append(out, w)
			}
		}
		if len(out) == 0 {
			out = []limitWindow{
				{Label: "Last 5 hours", Seconds: 18000, Start: now.Add(-5 * time.Hour), Sliding: true},
				{Label: "Last 7 days", Seconds: 604800, Start: now.Add(-7 * 24 * time.Hour), Sliding: true},
			}
		}
		return out
	}
	allow := usagepool.DefaultAllowances[a.Provider]
	if allow == [3]float64{} {
		allow = usagepool.DefaultAllowances[config.ProviderOpenCode]
	}
	figure := func(w quota.Window, def float64) *providerFigure {
		if w.Status == "" && w.Percent == 0 && w.ResetsAt.IsZero() {
			return nil
		}
		limit := w.Allowance
		if limit <= 0 {
			limit = def
		}
		return &providerFigure{Percent: w.Percent, Used: w.Percent / 100 * limit, Limit: limit, Unit: "usd"}
	}
	// The 5-hour window is rolling: the requests of the last 5 hours count.
	rolling := limitWindow{Label: "5-hour limit (rolling)", Seconds: 18000, Start: now.Add(-5 * time.Hour), Sliding: true,
		ResetsAt: timePtr(a.Quota.Rolling.ResetsAt), Provider: figure(a.Quota.Rolling, allow[0])}
	weekly := block("Weekly limit", 7*24*time.Hour, a.Quota.Weekly.ResetsAt, minus(7*24*time.Hour))
	weekly.Provider = figure(a.Quota.Weekly, allow[1])
	monthly := block("Monthly limit", 30*24*time.Hour, a.Quota.Monthly.ResetsAt,
		func(t time.Time) time.Time { return t.AddDate(0, -1, 0) })
	monthly.Provider = figure(a.Quota.Monthly, allow[2])
	return []limitWindow{rolling, weekly, monthly}
}

// handleStatsProviders implements GET /api/stats/providers[?userId=U]: every
// account's limit windows with GoProxy's own count of its requests in each
// (only U's requests when userId is set; the provider's figures stay
// account-wide).
func (s *Server) handleStatsProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := time.Now()
	userID := r.URL.Query().Get("userId")
	cost := s.costFunc()
	accts := s.opts.Registry.List()
	// Read the history once, from the oldest window start: hourly rows older
	// than that are never needed.
	windows := make([][]limitWindow, len(accts))
	var since time.Time
	for i, a := range accts {
		windows[i] = windowsFor(a, now)
		for _, lw := range windows[i] {
			if since.IsZero() || lw.Start.Before(since) {
				since = lw.Start
			}
		}
	}
	recs := s.history(since)
	out := []limitAccount{}
	for i, a := range accts {
		la := limitAccount{ID: a.ID, Name: a.Name, Provider: string(a.Provider)}
		if la.Provider == "" {
			la.Provider = string(config.ProviderOpenCode)
		}
		if a.Quota.Control != nil {
			la.Tier = a.Quota.Control.Tier
		}
		for _, lw := range windows[i] {
			lw.GoProxy = store.BuildWindowTotals(recs, a.ID, userID, lw.Start, now, cost)
			lw.GoProxyCredits = pricing.Credits(a.Provider, lw.GoProxy.Charged)
			la.Windows = append(la.Windows, lw)
		}
		out = append(out, la)
	}
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out, "now": now, "userFiltered": userID != ""})
}

// handleStatsProviderRequests implements GET /api/stats/providers/requests
// ?account=ID&from=RFC3339&to=RFC3339[&format=csv]: every request of the
// account in the window (newest first, at most 20000) with its tokens and
// GoProxy's price, for comparing with the provider's own records.
func (s *Server) handleStatsProviderRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	id := q.Get("account")
	from, err1 := time.Parse(time.RFC3339, q.Get("from"))
	to, err2 := time.Parse(time.RFC3339, q.Get("to"))
	if id == "" || err1 != nil || err2 != nil || !to.After(from) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "need account, from and to (RFC3339, to after from)"})
		return
	}
	cost := s.costFunc()
	recs := store.WindowRecords(s.recentRequests(0), id, from, to)
	if len(recs) > 20000 {
		recs = recs[:20000]
	}
	type row struct {
		Time         time.Time `json:"time"`
		Model        string    `json:"model"`
		Status       int       `json:"status"`
		Session      string    `json:"session,omitempty"`
		Input        int       `json:"input"`
		Cached       int       `json:"cached"`
		FreshInput   int       `json:"freshInput"`
		Output       int       `json:"output"`
		ListUSD      float64   `json:"listUsd"`
		Charged      float64   `json:"charged"`
		Priced       bool      `json:"priced"`
		LatencyMS    int64     `json:"latencyMs"`
		FirstTokenMS int64     `json:"firstTokenMs,omitempty"`
		Error        string    `json:"error,omitempty"`
		// Credits is Charged in Open-Design plan credits.
		Credits float64 `json:"credits,omitempty"`
	}
	rows := make([]row, 0, len(recs))
	for i := range recs {
		rec := &recs[i]
		list, charged, known := cost(rec)
		fresh := rec.Tokens.Input - rec.Tokens.Cached
		if fresh < 0 {
			fresh = 0
		}
		rows = append(rows, row{rec.Time, rec.Model, rec.Status, store.SessionKey(rec), rec.Tokens.Input, rec.Tokens.Cached,
			fresh, rec.Tokens.Output, list, charged, known, rec.LatencyMS, rec.FirstTokenMS, rec.Error,
			pricing.Credits(config.ProviderKind(rec.Provider), charged)})
	}
	if q.Get("format") != "csv" {
		writeJSON(w, http.StatusOK, map[string]any{"requests": rows})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="goproxy-%s-%s.csv"`, id, from.UTC().Format("20060102-1504")))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"time", "model", "status", "session", "input", "cached", "fresh_input", "output",
		"list_usd", "charged", "priced", "latency_ms", "first_token_ms", "error", "credits"})
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 6, 64) }
	for _, x := range rows {
		_ = cw.Write([]string{x.Time.UTC().Format(time.RFC3339), x.Model, strconv.Itoa(x.Status), x.Session,
			strconv.Itoa(x.Input), strconv.Itoa(x.Cached), strconv.Itoa(x.FreshInput), strconv.Itoa(x.Output),
			f(x.ListUSD), f(x.Charged), strconv.FormatBool(x.Priced), strconv.FormatInt(x.LatencyMS, 10),
			strconv.FormatInt(x.FirstTokenMS, 10), x.Error, strconv.FormatFloat(x.Credits, 'f', -1, 64)})
	}
	cw.Flush()
}
