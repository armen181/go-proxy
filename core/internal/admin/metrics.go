// Prometheus text exposition for the admin API (M3, observability export).
//
// GET /api/metrics renders the Prometheus text format (version 0.0.4): counters
// of the requests since the start, plus a handful of runtime gauges (accounts,
// poller subscribers, per-account state). The request log is trimmed again and
// again, so the counters are kept here: every scrape adds the requests that were
// logged since the last one (requestMetrics).
//
// All metric names are prefixed goproxy_. The latency series uses the
// Prometheus histogram representation (goproxy_latency_ms_bucket{le=...} +
// _sum + _count, with fixed millisecond buckets) rather than a single average
// gauge, so scrapers can compute percentiles; see metricsTotals.text below.
package admin

import (
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/usagepool"
)

// metricsContentType is the Prometheus text exposition content type.
const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// latencyBuckets are the goproxy_latency_ms histogram bucket upper bounds in
// milliseconds. The final +Inf bucket is implicit.
var latencyBuckets = []float64{5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000, 300000, 600000}

// firstTokenBuckets are the goproxy_first_token_ms histogram upper bounds,
// also reaching 10 minutes.
var firstTokenBuckets = []float64{10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000, 300000, 600000}

// metricsInput carries the runtime gauges that are not derivable from the
// request log. It is separate from the counters so metricsTotals.text stays a
// pure function (unit-testable without a server).
type metricsInput struct {
	// Up is the process liveness gauge (1 when the core is serving).
	Up int
	// ActiveAccounts is the number of accounts in the registry.
	ActiveAccounts int
	// PollerSubscribers is the current SSE subscriber count (drives the
	// poller's fast mode).
	PollerSubscribers int
	// AccountStates maps the account label (accountLabels) → current quota state
	// ("ok" | "near-limit" | "rate-limited" | "unknown" | "invalid").
	AccountStates map[string]string
	// InFlight / Held are open requests (active registry); Benched is the
	// number of accounts currently in cooldown/invalid.
	InFlight int
	Held     int
	Benched  int
	// QuotaPercents carries each account's quota window percentages.
	QuotaPercents []metricsQuota
}

type metricsQuota struct {
	Account, Window string
	Percent         float64
}

// statusClass buckets an HTTP status into the coarse Prometheus label classes
// (2xx/3xx/4xx/5xx); statuses outside 200–599 (0 for locally-failed requests)
// fall into "error".
func statusClass(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "2xx"
	case status >= 300 && status < 400:
		return "3xx"
	case status >= 400 && status < 500:
		return "4xx"
	case status >= 500 && status < 600:
		return "5xx"
	default:
		return "error"
	}
}

// escapeLabel escapes a Prometheus label value: backslash, double quote and
// newline (backslash first so the replacements aren't re-escaped).
func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

// promLabel renders one "key=\"value\"" label pair with escaping.
func promLabel(k, v string) string {
	return fmt.Sprintf("%s=\"%s\"", k, escapeLabel(v))
}

// promLine renders one sample line, joining sorted label pairs.
func promLine(name string, labels []string, value string) string {
	if len(labels) == 0 {
		return name + " " + value
	}
	return fmt.Sprintf("%s{%s} %s", name, strings.Join(labels, ","), value)
}

// metricFamily is one # HELP/# TYPE block plus its sorted sample lines.
type metricFamily struct {
	name    string
	help    string
	typ     string
	samples []string
}

func (f *metricFamily) render(b *strings.Builder) {
	fmt.Fprintf(b, "# HELP %s %s\n", f.name, f.help)
	fmt.Fprintf(b, "# TYPE %s %s\n", f.name, f.typ)
	sort.Strings(f.samples)
	for _, s := range f.samples {
		b.WriteString(s)
		b.WriteByte('\n')
	}
}

type reqKey struct{ model, provider, class string }

// metricsTotals are the counters over the requests added to it.
type metricsTotals struct {
	requests                                                       map[reqKey]int
	users                                                          map[string]int
	tokensIn, tokensOut, tokensCached, tokensCacheWrite, tokensAll int
	cacheObserved, cacheSynthesized, cacheUnknown                  int
	cacheObservedInput, cacheObservedRead                          int
	errors, replays, failovers                                     int
	cost                                                           float64
	latency, firstToken                                            metricsHistogram
}

func newMetricsTotals() *metricsTotals {
	return &metricsTotals{requests: map[reqKey]int{}, users: map[string]int{},
		latency: newMetricsHistogram(latencyBuckets), firstToken: newMetricsHistogram(firstTokenBuckets)}
}

// metricsHistogram counts milliseconds in cumulative buckets.
type metricsHistogram struct {
	limits  []float64
	buckets []int
	sum     int64
	count   int
}

func newMetricsHistogram(limits []float64) metricsHistogram {
	return metricsHistogram{limits: limits, buckets: make([]int, len(limits))}
}

func (h *metricsHistogram) add(ms int64) {
	h.sum += ms
	h.count++
	for i, limit := range h.limits {
		if float64(ms) <= limit {
			h.buckets[i]++
		}
	}
}

func (h *metricsHistogram) samples(name string) []string {
	out := make([]string, 0, len(h.limits)+3)
	for i, limit := range h.limits {
		out = append(out, promLine(name+"_bucket",
			[]string{promLabel("le", strconv.FormatFloat(limit, 'g', -1, 64))}, strconv.Itoa(h.buckets[i])))
	}
	return append(out,
		promLine(name+"_bucket", []string{promLabel("le", "+Inf")}, strconv.Itoa(h.count)),
		promLine(name+"_sum", nil, strconv.FormatInt(h.sum, 10)),
		promLine(name+"_count", nil, strconv.Itoa(h.count)))
}

func (t *metricsTotals) add(rec *store.RequestRecord) {
	t.requests[reqKey{rec.Model, rec.Provider, statusClass(rec.Status)}]++
	if rec.UserID != "" {
		t.users[rec.UserID]++
	}
	t.tokensIn += rec.Tokens.Input
	t.tokensOut += rec.Tokens.Output
	t.tokensCached += rec.Tokens.Cached
	t.tokensCacheWrite += rec.Tokens.CacheWrite
	// Canonical total: cache read/write are subsets of input, never added twice.
	t.tokensAll += rec.Tokens.AccountingTotal()
	switch rec.Tokens.CacheProvenance {
	case store.CacheObserved:
		t.cacheObserved++
		t.cacheObservedInput += rec.Tokens.Input
		t.cacheObservedRead += rec.Tokens.Cached
	case store.CacheSynthesized:
		t.cacheSynthesized++
	default:
		t.cacheUnknown++
	}
	if rec.Status < 200 || rec.Status >= 400 {
		t.errors++
	}
	if rec.ReplayID != "" {
		t.replays++
	}
	t.cost += rec.EstimatedCost
	t.latency.add(rec.LatencyMS)
	if rec.FirstTokenMS > 0 {
		// Time on hold is not a slow first token, as in the statistics.
		t.firstToken.add(max(rec.FirstTokenMS-rec.PausedMS, 0))
	}
	if len(rec.Tries) > 1 {
		t.failovers += len(rec.Tries) - 1
	}
}

// requestMetrics keeps the counters while the daemon runs.
type requestMetrics struct {
	mu     sync.Mutex
	totals *metricsTotals
	last   recordMark // the newest request that is counted
}

// recordMark tells one logged request from the others.
type recordMark struct {
	at, latencyMS int64
	id            string
}

func markOf(rec *store.RequestRecord) recordMark {
	return recordMark{at: rec.Time.UnixNano(), latencyMS: rec.LatencyMS, id: rec.ID}
}

// newRequestMetrics starts the counters at zero: newest, the last request that
// was logged before the start, is not counted.
func newRequestMetrics(newest []store.RequestRecord) *requestMetrics {
	m := &requestMetrics{totals: newMetricsTotals()}
	if len(newest) > 0 {
		m.last = markOf(&newest[0])
	}
	return m
}

// text adds the requests logged since the last call and renders everything.
// logged reads the request log, newest first; it runs under the lock, so that
// two scrapes at once do not count a request twice. When the last counted
// request was trimmed from the log, all that is left in it is newer.
func (m *requestMetrics) text(logged func() []store.RequestRecord, in metricsInput) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	recs := logged()
	for i := range recs {
		if markOf(&recs[i]) == m.last {
			break
		}
		m.totals.add(&recs[i])
	}
	if len(recs) > 0 {
		m.last = markOf(&recs[0])
	}
	return m.totals.text(in)
}

// text renders the full Prometheus text output for the counters + in. Output is
// deterministic: families are emitted in a fixed order and every family's
// sample lines are sorted.
func (t *metricsTotals) text(in metricsInput) string {
	var b strings.Builder

	families := []*metricFamily{}
	add := func(name, help, typ string) *metricFamily {
		f := &metricFamily{name: name, help: help, typ: typ}
		families = append(families, f)
		return f
	}

	// Liveness gauge — always present, even on an empty log.
	up := add("goproxy_up", "Whether the GoProxy core is serving (always 1).", "gauge")
	up.samples = append(up.samples, promLine("goproxy_up", nil, strconv.Itoa(in.Up)))

	// Requests by model/provider/status_class + per-user counts. Both label
	// shapes share one counter family so the HELP/TYPE block appears once.
	reqs := add("goproxy_requests_total",
		"Proxied requests since GoProxy started, split by model/provider/status-class and per user.",
		"counter")
	keys := make([]reqKey, 0, len(t.requests))
	for k := range t.requests {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.model != b.model {
			return a.model < b.model
		}
		if a.provider != b.provider {
			return a.provider < b.provider
		}
		return a.class < b.class
	})
	for _, k := range keys {
		labels := []string{
			promLabel("model", k.model),
			promLabel("provider", k.provider),
			promLabel("status_class", k.class),
		}
		reqs.samples = append(reqs.samples,
			promLine("goproxy_requests_total", labels, strconv.Itoa(t.requests[k])))
	}
	for _, u := range sortedStringKeys(t.users) {
		reqs.samples = append(reqs.samples,
			promLine("goproxy_requests_total",
				[]string{promLabel("user", u)}, strconv.Itoa(t.users[u])))
	}

	// Token totals.
	tokens := add("goproxy_tokens_total",
		"Total tokens (input+output) since GoProxy started; cache read/write are subsets of input.", "counter")
	tokens.samples = append(tokens.samples, promLine("goproxy_tokens_total", nil, strconv.Itoa(t.tokensAll)))
	tokensInF := add("goproxy_tokens_input_total",
		"Total input tokens since GoProxy started.", "counter")
	tokensInF.samples = append(tokensInF.samples, promLine("goproxy_tokens_input_total", nil, strconv.Itoa(t.tokensIn)))
	tokensOutF := add("goproxy_tokens_output_total",
		"Total output tokens since GoProxy started.", "counter")
	tokensOutF.samples = append(tokensOutF.samples, promLine("goproxy_tokens_output_total", nil, strconv.Itoa(t.tokensOut)))
	tokensCachedF := add("goproxy_tokens_cached_total",
		"Total cached (cache-read) tokens since GoProxy started.", "counter")
	tokensCachedF.samples = append(tokensCachedF.samples, promLine("goproxy_tokens_cached_total", nil, strconv.Itoa(t.tokensCached)))

	tokensCacheWriteF := add("goproxy_tokens_cache_write_total",
		"Total cache-write (cache-creation) tokens since GoProxy started.", "counter")
	tokensCacheWriteF.samples = append(tokensCacheWriteF.samples,
		promLine("goproxy_tokens_cache_write_total", nil, strconv.Itoa(t.tokensCacheWrite)))

	telemetryF := add("goproxy_cache_telemetry_requests_total",
		"Requests since GoProxy started by cache telemetry provenance; only observed rows inform the cache hit ratio.", "counter")
	telemetryF.samples = append(telemetryF.samples,
		promLine("goproxy_cache_telemetry_requests_total", []string{promLabel("state", store.CacheObserved)}, strconv.Itoa(t.cacheObserved)),
		promLine("goproxy_cache_telemetry_requests_total", []string{promLabel("state", store.CacheSynthesized)}, strconv.Itoa(t.cacheSynthesized)),
		promLine("goproxy_cache_telemetry_requests_total", []string{promLabel("state", store.CacheUnknown)}, strconv.Itoa(t.cacheUnknown)),
	)

	hitF := add("goproxy_cache_hit_ratio",
		"Cache-read tokens over observed input tokens (cache-observed requests only).", "gauge")
	if t.cacheObservedInput > 0 {
		ratio := float64(t.cacheObservedRead) / float64(t.cacheObservedInput)
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		hitF.samples = append(hitF.samples,
			promLine("goproxy_cache_hit_ratio", nil, strconv.FormatFloat(ratio, 'g', -1, 64)))
	}

	errs := add("goproxy_errors_total",
		"Non-2xx request outcomes since GoProxy started.", "counter")
	errs.samples = append(errs.samples, promLine("goproxy_errors_total", nil, strconv.Itoa(t.errors)))

	replaysF := add("goproxy_replays_total",
		"Requests replayed from a captured body since GoProxy started.", "counter")
	replaysF.samples = append(replaysF.samples, promLine("goproxy_replays_total", nil, strconv.Itoa(t.replays)))

	costF := add("goproxy_estimated_cost_usd_total",
		"Estimated USD cost since GoProxy started (estimator-only data).", "counter")
	costF.samples = append(costF.samples,
		promLine("goproxy_estimated_cost_usd_total", nil, strconv.FormatFloat(t.cost, 'g', -1, 64)))

	hist := add("goproxy_latency_ms", "Request latency in milliseconds (histogram).", "histogram")
	hist.samples = t.latency.samples("goproxy_latency_ms")
	ft := add("goproxy_first_token_ms",
		"Time to first token in milliseconds, without the time on hold (histogram).", "histogram")
	ft.samples = t.firstToken.samples("goproxy_first_token_ms")

	fo := add("goproxy_failovers_total",
		"Upstream failover attempts beyond the first try since GoProxy started.", "counter")
	fo.samples = append(fo.samples, promLine("goproxy_failovers_total", nil, strconv.Itoa(t.failovers)))

	// Runtime gauges.
	inFlight := add("goproxy_in_flight_requests", "Open requests right now.", "gauge")
	inFlight.samples = append(inFlight.samples, promLine("goproxy_in_flight_requests", nil, strconv.Itoa(in.InFlight)))
	held := add("goproxy_held_requests", "Open requests held for peak hours or quota.", "gauge")
	held.samples = append(held.samples, promLine("goproxy_held_requests", nil, strconv.Itoa(in.Held)))
	benched := add("goproxy_benched_accounts", "Accounts benched (cooldown or invalid).", "gauge")
	benched.samples = append(benched.samples, promLine("goproxy_benched_accounts", nil, strconv.Itoa(in.Benched)))
	if len(in.QuotaPercents) > 0 {
		q := add("goproxy_account_quota_percent", "Per-account quota window usage percentage.", "gauge")
		qs := append([]metricsQuota(nil), in.QuotaPercents...)
		sort.Slice(qs, func(i, j int) bool {
			if qs[i].Account != qs[j].Account {
				return qs[i].Account < qs[j].Account
			}
			return qs[i].Window < qs[j].Window
		})
		for _, qp := range qs {
			q.samples = append(q.samples, promLine("goproxy_account_quota_percent",
				[]string{promLabel("account", qp.Account), promLabel("window", qp.Window)},
				strconv.FormatFloat(qp.Percent, 'g', -1, 64)))
		}
	}
	accts := add("goproxy_active_accounts",
		"Number of accounts in the registry.", "gauge")
	accts.samples = append(accts.samples, promLine("goproxy_active_accounts", nil, strconv.Itoa(in.ActiveAccounts)))

	subs := add("goproxy_poller_subscribers",
		"Current SSE subscriber count (poller fast mode).", "gauge")
	subs.samples = append(subs.samples, promLine("goproxy_poller_subscribers", nil, strconv.Itoa(in.PollerSubscribers)))

	states := add("goproxy_account_state",
		"Per-account quota state (1 = current state).", "gauge")
	for _, acct := range sortedStringMapKeys(in.AccountStates) {
		states.samples = append(states.samples, promLine("goproxy_account_state",
			[]string{promLabel("account", acct), promLabel("state", in.AccountStates[acct])}, "1"))
	}

	for _, f := range families {
		f.render(&b)
	}
	return b.String()
}

func sortedStringKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedStringMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// accountLabels gives each account id a label of its own: the name, with the id
// when another account has the same name. Prometheus rejects a scrape that has
// the same series twice.
func accountLabels(accts []accounts.Account) map[string]string {
	named := map[string]int{}
	for _, a := range accts {
		named[a.Name]++
	}
	out := make(map[string]string, len(accts))
	for _, a := range accts {
		switch {
		case a.Name == "":
			out[a.ID] = a.ID
		case named[a.Name] > 1:
			out[a.ID] = a.Name + " (" + a.ID + ")"
		default:
			out[a.ID] = a.Name
		}
	}
	return out
}

// handleMetrics implements GET /api/metrics — the Prometheus text exposition
// endpoint. It is behind the normal admin auth (Authorization: Bearer), so
// scrapers authenticate with an Authorization header carrying the admin token.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	now := time.Now()
	in := metricsInput{Up: 1}
	if s.opts.Registry != nil {
		accts := s.opts.Registry.List()
		labels := accountLabels(accts)
		in.ActiveAccounts = len(accts)
		in.AccountStates = make(map[string]string, len(accts))
		for _, a := range accts {
			name := labels[a.ID]
			st := string(a.State)
			if a.Invalid {
				st = "invalid"
			}
			in.AccountStates[name] = st
			if a.Enabled && (a.Invalid || a.CooldownUntil.After(now) || a.State == quota.StateRateLimited) {
				in.Benched++
			}
			aw := usagepool.Readings(a, now)
			for slot, w := range aw.Windows {
				if w.AllowanceUSD <= 0 {
					continue
				}
				win := "rolling"
				switch slot {
				case usagepool.Weekly:
					win = "weekly"
				case usagepool.Monthly:
					win = "monthly"
				}
				pct := math.Round(min(w.UsedUSD/w.AllowanceUSD*100, 100)*10) / 10
				in.QuotaPercents = append(in.QuotaPercents, metricsQuota{Account: name, Window: win, Percent: pct})
			}
		}
	}
	if s.opts.Proxy != nil {
		for _, ar := range s.opts.Proxy.ActiveRequests() {
			in.InFlight++
			if ar.Phase == "paused_peak" || ar.Phase == "quota_wait" {
				in.Held++
			}
		}
	}
	if s.opts.Bus != nil {
		in.PollerSubscribers = s.opts.Bus.Subscribers()
	}
	w.Header().Set("Content-Type", metricsContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, s.metrics.text(func() []store.RequestRecord { return s.recentRequests(0) }, in))
}
