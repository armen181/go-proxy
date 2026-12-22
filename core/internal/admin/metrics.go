// Prometheus text exposition for the admin API (M3, observability export).
//
// GET /api/metrics renders the Prometheus text format (version 0.0.4) computed
// on demand from the request log (Store.Log.Recent(0)) — the same source as
// GET /api/stats — plus a handful of runtime gauges (accounts, poller
// subscribers, per-account state). No new state is kept; the endpoint is
// intentionally stateless and cheap enough to scrape every few seconds.
//
// All metric names are prefixed goproxy_. The latency series uses the
// Prometheus histogram representation (goproxy_latency_ms_bucket{le=...} +
// _sum + _count, with fixed millisecond buckets) rather than a single average
// gauge, so scrapers can compute percentiles; see metricsText below.
package admin

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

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
// request log. It is separate from the records so metricsText stays a pure
// function (unit-testable without a server).
type metricsInput struct {
	// Up is the process liveness gauge (1 when the core is serving).
	Up int
	// ActiveAccounts is the number of accounts in the registry.
	ActiveAccounts int
	// PollerSubscribers is the current SSE subscriber count (drives the
	// poller's fast mode).
	PollerSubscribers int
	// AccountStates maps the displayed account name → current quota state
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

// metricsText renders the full Prometheus text output for recs + in. Output is
// deterministic: families are emitted in a fixed order and every family's
// sample lines are sorted.
func metricsText(recs []store.RequestRecord, in metricsInput) string {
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

	// Aggregate the request log.
	type reqKey struct{ model, provider, class string }
	reqCounts := map[reqKey]int{}
	userCounts := map[string]int{}
	tokensIn, tokensOut, tokensCached, tokensCacheWrite, tokensTotal := 0, 0, 0, 0, 0
	cacheObserved, cacheSynthesized, cacheUnknown, cacheObservedInput, cacheObservedRead := 0, 0, 0, 0, 0
	errors, replays := 0, 0
	cost := 0.0
	histCount := 0
	histSum := int64(0)
	histBuckets := make([]int, len(latencyBuckets)+1) // last = +Inf
	var firstSum int64
	firstCount := 0
	firstBuckets := make([]int, len(firstTokenBuckets)+1)
	failovers := 0
	for i := range recs {
		rec := &recs[i]
		reqCounts[reqKey{rec.Model, rec.Provider, statusClass(rec.Status)}]++
		if rec.UserID != "" {
			userCounts[rec.UserID]++
		}
		tokensIn += rec.Tokens.Input
		tokensOut += rec.Tokens.Output
		tokensCached += rec.Tokens.Cached
		tokensCacheWrite += rec.Tokens.CacheWrite
		// Canonical total: cache read/write are subsets of input, never added twice.
		tokensTotal += rec.Tokens.AccountingTotal()
		switch rec.Tokens.CacheProvenance {
		case store.CacheObserved:
			cacheObserved++
			cacheObservedInput += rec.Tokens.Input
			cacheObservedRead += rec.Tokens.Cached
		case store.CacheSynthesized:
			cacheSynthesized++
		default:
			cacheUnknown++
		}
		if rec.Status < 200 || rec.Status >= 400 {
			errors++
		}
		if rec.ReplayID != "" {
			replays++
		}
		cost += rec.EstimatedCost
		histSum += rec.LatencyMS
		histCount++
		for i, limit := range latencyBuckets {
			if float64(rec.LatencyMS) <= limit {
				histBuckets[i]++
			}
		}
		histBuckets[len(histBuckets)-1]++ // +Inf
		if rec.FirstTokenMS > 0 {
			firstSum += rec.FirstTokenMS
			firstCount++
			for i, limit := range firstTokenBuckets {
				if float64(rec.FirstTokenMS) <= limit {
					firstBuckets[i]++
				}
			}
			firstBuckets[len(firstBuckets)-1]++
		}
		if len(rec.Tries) > 1 {
			failovers += len(rec.Tries) - 1
		}
	}

	// Requests by model/provider/status_class + per-user counts. Both label
	// shapes share one counter family so the HELP/TYPE block appears once.
	reqs := add("goproxy_requests_total",
		"Proxied requests, split by model/provider/status-class and per user.",
		"counter")
	keys := make([]reqKey, 0, len(reqCounts))
	for k := range reqCounts {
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
			promLine("goproxy_requests_total", labels, strconv.Itoa(reqCounts[k])))
	}
	for _, u := range sortedStringKeys(userCounts) {
		reqs.samples = append(reqs.samples,
			promLine("goproxy_requests_total",
				[]string{promLabel("user", u)}, strconv.Itoa(userCounts[u])))
	}

	// Token totals (sums across all log records).
	tokens := add("goproxy_tokens_total",
		"Total tokens (input+output) across all logged requests; cache read/write are subsets of input.", "counter")
	tokens.samples = append(tokens.samples, promLine("goproxy_tokens_total", nil, strconv.Itoa(tokensTotal)))
	tokensInF := add("goproxy_tokens_input_total",
		"Total input tokens across all logged requests.", "counter")
	tokensInF.samples = append(tokensInF.samples, promLine("goproxy_tokens_input_total", nil, strconv.Itoa(tokensIn)))
	tokensOutF := add("goproxy_tokens_output_total",
		"Total output tokens across all logged requests.", "counter")
	tokensOutF.samples = append(tokensOutF.samples, promLine("goproxy_tokens_output_total", nil, strconv.Itoa(tokensOut)))
	tokensCachedF := add("goproxy_tokens_cached_total",
		"Total cached (cache-read) tokens across all logged requests.", "counter")
	tokensCachedF.samples = append(tokensCachedF.samples, promLine("goproxy_tokens_cached_total", nil, strconv.Itoa(tokensCached)))

	tokensCacheWriteF := add("goproxy_tokens_cache_write_total",
		"Total cache-write (cache-creation) tokens across all logged requests.", "counter")
	tokensCacheWriteF.samples = append(tokensCacheWriteF.samples,
		promLine("goproxy_tokens_cache_write_total", nil, strconv.Itoa(tokensCacheWrite)))

	telemetryF := add("goproxy_cache_telemetry_requests_total",
		"Logged requests by cache telemetry provenance; only observed rows inform the cache hit ratio.", "counter")
	telemetryF.samples = append(telemetryF.samples,
		promLine("goproxy_cache_telemetry_requests_total", []string{promLabel("state", store.CacheObserved)}, strconv.Itoa(cacheObserved)),
		promLine("goproxy_cache_telemetry_requests_total", []string{promLabel("state", store.CacheSynthesized)}, strconv.Itoa(cacheSynthesized)),
		promLine("goproxy_cache_telemetry_requests_total", []string{promLabel("state", store.CacheUnknown)}, strconv.Itoa(cacheUnknown)),
	)

	hitF := add("goproxy_cache_hit_ratio",
		"Cache-read tokens over observed input tokens (cache-observed requests only).", "gauge")
	if cacheObservedInput > 0 {
		ratio := float64(cacheObservedRead) / float64(cacheObservedInput)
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
		"Non-2xx request outcomes across all logged requests.", "counter")
	errs.samples = append(errs.samples, promLine("goproxy_errors_total", nil, strconv.Itoa(errors)))

	replaysF := add("goproxy_replays_total",
		"Requests replayed from a captured body (M2).", "counter")
	replaysF.samples = append(replaysF.samples, promLine("goproxy_replays_total", nil, strconv.Itoa(replays)))

	costF := add("goproxy_estimated_cost_usd_total",
		"Estimated USD cost of all logged requests (estimator-only data).", "counter")
	costF.samples = append(costF.samples,
		promLine("goproxy_estimated_cost_usd_total", nil, strconv.FormatFloat(cost, 'g', -1, 64)))

	// Latency histogram: cumulative buckets + sum + count (histogram-pair
	// representation so scrapers can derive percentiles).
	hist := add("goproxy_latency_ms",
		"Request latency in milliseconds (histogram).", "histogram")
	for i, limit := range latencyBuckets {
		hist.samples = append(hist.samples, promLine("goproxy_latency_ms_bucket",
			[]string{promLabel("le", strconv.FormatFloat(limit, 'g', -1, 64))},
			strconv.Itoa(histBuckets[i])))
	}
	hist.samples = append(hist.samples, promLine("goproxy_latency_ms_bucket",
		[]string{promLabel("le", "+Inf")}, strconv.Itoa(histCount)))
	hist.samples = append(hist.samples,
		promLine("goproxy_latency_ms_sum", nil, strconv.FormatInt(histSum, 10)),
		promLine("goproxy_latency_ms_count", nil, strconv.Itoa(histCount)))

	// First-token histogram (same up-to-10-minute range).
	ft := add("goproxy_first_token_ms",
		"Time to first token in milliseconds (histogram).", "histogram")
	for i, limit := range firstTokenBuckets {
		ft.samples = append(ft.samples, promLine("goproxy_first_token_ms_bucket",
			[]string{promLabel("le", strconv.FormatFloat(limit, 'g', -1, 64))},
			strconv.Itoa(firstBuckets[i])))
	}
	ft.samples = append(ft.samples, promLine("goproxy_first_token_ms_bucket",
		[]string{promLabel("le", "+Inf")}, strconv.Itoa(firstCount)))
	ft.samples = append(ft.samples,
		promLine("goproxy_first_token_ms_sum", nil, strconv.FormatInt(firstSum, 10)),
		promLine("goproxy_first_token_ms_count", nil, strconv.Itoa(firstCount)))

	fo := add("goproxy_failovers_total",
		"Upstream failover attempts beyond the first try across logged requests.", "counter")
	fo.samples = append(fo.samples, promLine("goproxy_failovers_total", nil, strconv.Itoa(failovers)))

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
		in.ActiveAccounts = len(accts)
		in.AccountStates = make(map[string]string, len(accts))
		for _, a := range accts {
			name := a.Name
			if name == "" {
				name = a.ID
			}
			st := string(a.State)
			if a.Invalid {
				st = "invalid"
			}
			// Accounts with the same display name collapse to one gauge — the
			// id is not exposed to keep the metric human-readable.
			in.AccountStates[name] = st
			if a.Enabled && (a.Invalid || a.CooldownUntil.After(now) || a.State == quota.StateRateLimited) {
				in.Benched++
			}
			aw := usagepool.FromAccount(a, now)
			for slot, w := range aw.Windows {
				if w.AllowanceUSD <= 0 {
					continue
				}
				win := "rolling"
				if slot == usagepool.Weekly {
					win = "weekly"
				} else if slot == usagepool.Monthly {
					win = "monthly"
				}
				pct := w.UsedUSD / w.AllowanceUSD * 100
				if pct > 100 {
					pct = 100
				}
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
	recs := s.recentRequests(0)
	w.Header().Set("Content-Type", metricsContentType)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, metricsText(recs, in))
}
