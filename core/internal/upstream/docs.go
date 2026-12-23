// Docs catalog: fetch model pricing + endpoint/SDK data from the public
// opencode Go docs page (https://opencode.ai/docs/go) instead of hardcoding it.
//
// The page is Astro-rendered static HTML with a handful of <table>s. We locate
// the pricing table by its "Cached Read" header and the endpoints table by its
// "AI SDK Package" header (never by position), parse rows with a lightweight
// tag-stripping approach, and group tier rows (parenthetical suffixes like
// "≤ 272K tokens", "Peak") under one normalized model id.
//
// This data is display/estimator-only. On fetch failure the caller keeps
// serving the cached copy or the built-in flat table.
package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// docsURL is the public opencode Go docs page (a var so tests can point it at
// an httptest server).
var docsURL atomic.Pointer[string]

func init() {
	u := "https://opencode.ai/docs/go"
	docsURL.Store(&u)
}

// SetDocsURL points the docs fetch somewhere else (tests). Safe while a
// background refresh reads it.
func SetDocsURL(u string) { docsURL.Store(&u) }

// DocsURL is the address the docs page is fetched from.
func DocsURL() string { return *docsURL.Load() }

// PriceTier is one pricing row for a model (per-1M-token USD). A model with a
// parenthetical suffix in the docs (e.g. "Peak", "≤ 272K tokens") gets one
// tier per row; models without a suffix get a single tier labeled "".
type PriceTier struct {
	Label      string  `json:"label"`
	In         float64 `json:"in"`
	Out        float64 `json:"out"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	U          float64 `json:"u"`
}

// ModelInfo is the docs-derived catalog entry for one model id.
type ModelInfo struct {
	ID          string      `json:"id"`
	DisplayName string      `json:"displayName"`
	Endpoint    string      `json:"endpoint"`
	SDKPackage  string      `json:"sdkPackage"`
	Protocol    string      `json:"protocol"`
	Tiers       []PriceTier `json:"tiers"`
}

// GoDocs is the parsed catalog: model id → info, in no particular order.
type GoDocs struct {
	from      string               // the address it was fetched from
	FetchedAt time.Time            `json:"fetchedAt"`
	Models    map[string]ModelInfo `json:"models"`
}

// Protocol from a Zen endpoint path (responses | messages | chat).
func protocolForEndpoint(endpoint string) string {
	switch {
	case strings.Contains(endpoint, "/v1/responses"):
		return "responses"
	case strings.Contains(endpoint, "/v1/messages"):
		return "messages"
	default:
		return "chat"
	}
}

// normalizeModelID turns a docs display name into a model id
// ("Kimi K2.7 Code" → "kimi-k2.7-code"; "MiMo V2.5" → "mimo-v2.5").
func normalizeModelID(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	return strings.ReplaceAll(s, " ", "-")
}

var (
	reTag        = regexp.MustCompile(`<[^>]+>`)
	reTierSuffix = regexp.MustCompile(`\((.*)\)$`)
)

// stripTags removes HTML tags and collapses whitespace.
func stripTags(s string) string {
	s = reTag.ReplaceAllString(s, " ")
	s = strings.Join(strings.Fields(s), " ")
	return strings.TrimSpace(s)
}

// parsePrice parses "$0.0028" / "$15" / "0.435" → float64; "-"/"" → 0.
func parsePrice(s string) float64 {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "$")
	if s == "" || s == "-" || s == "—" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

// docsCacheTTL is how long the docs catalog is cached (24h, like the model
// catalog).
const docsCacheTTL = 24 * time.Hour

// docsCache is a process-wide cache of the fetched docs catalog. A single
// cache is shared by every Client so the admin API and tests agree on the
// catalog. The cache is keyed by the docs URL only (the docs page is not
// per-account).
var (
	docsMu   sync.RWMutex
	docsData *GoDocs
	docsAt   time.Time
)

// docsHTTP is the client used for docs fetches (the docs page is fetched via
// the public internet, not the Zen API).
var docsHTTP = &http.Client{Timeout: 30 * time.Second}

// CachedGoDocs returns the cached docs catalog without fetching, or nil.
func CachedGoDocs() *GoDocs {
	docsMu.RLock()
	defer docsMu.RUnlock()
	if docsData != nil && time.Since(docsAt) < docsCacheTTL {
		return docsData
	}
	return nil
}

// PeekGoDocs returns the docs catalog held in the cache regardless of its age,
// and whether it is fresh (inside docsCacheTTL). It never fetches. A nil result
// means nothing has been fetched yet.
func PeekGoDocs() (*GoDocs, bool) {
	docsMu.RLock()
	defer docsMu.RUnlock()
	return docsData, docsData != nil && time.Since(docsAt) < docsCacheTTL
}

// fetchGoDocs fetches and parses the docs page. Fetches are rate-limited to
// one in-flight request (a concurrent refresh waits on the in-flight one).
func fetchGoDocs(ctx context.Context) (*GoDocs, error) {
	from := DocsURL()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "GoProxy-core/1.0 (catalog fetcher)")
	resp, err := docsHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch docs: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch docs: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read docs: %w", err)
	}
	docs, err := parseGoDocs(body)
	if err != nil {
		return nil, err
	}
	docs.FetchedAt = time.Now()
	docs.from = from
	return docs, nil
}

// docsFlight is one in-progress docs fetch that concurrent callers join.
type docsFlight struct {
	from string // the address asked
	done chan struct{}
	docs *GoDocs
	err  error
}

var (
	sfMu     sync.Mutex
	sfFlight *docsFlight
)

// docsFailUntil / docsFails implement the negative cache: after a failed
// refresh, no new fetch is attempted until the back-off passes. Guarded by
// docsMu.
var (
	docsFailUntil time.Time
	docsFails     int
)

// docsBackoff is min(60s * 2^fails, 15m).
func docsBackoff(fails int) time.Duration {
	d := time.Minute
	for i := 0; i < fails && d < 15*time.Minute; i++ {
		d *= 2
	}
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	return d
}

// staleGoDocs returns the cached catalog regardless of its age, or nil.
func staleGoDocs() *GoDocs {
	docsMu.RLock()
	defer docsMu.RUnlock()
	return docsData
}

// refreshGoDocs ensures the docs catalog is fresh (fetch if older than the
// TTL), returning the current catalog. Concurrent refreshes share one fetch.
// On failure the previous catalog is served (stale) and further fetches back
// off; only when nothing is cached at all is the error returned.
func refreshGoDocs(ctx context.Context) (*GoDocs, error) {
	if c := CachedGoDocs(); c != nil {
		return c, nil
	}
	docsMu.RLock()
	inBackoff := time.Now().Before(docsFailUntil)
	docsMu.RUnlock()
	if inBackoff {
		if c := staleGoDocs(); c != nil {
			return c, nil
		}
	}

	sfMu.Lock()
	from := DocsURL()
	if f := sfFlight; f != nil && f.from == from {
		sfMu.Unlock()
		select {
		case <-f.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if f.err == nil {
			return f.docs, nil
		}
		if c := staleGoDocs(); c != nil {
			return c, nil
		}
		return nil, f.err
	}
	f := &docsFlight{done: make(chan struct{}), from: from}
	sfFlight = f
	sfMu.Unlock()

	docs, err := fetchGoDocs(ctx)
	if err == nil {
		setGoDocsCache(docs)
	} else {
		docsMu.Lock()
		docsFailUntil = time.Now().Add(docsBackoff(docsFails))
		docsFails++
		docsMu.Unlock()
	}
	f.docs, f.err = docs, err
	sfMu.Lock()
	if sfFlight == f {
		sfFlight = nil
	}
	sfMu.Unlock()
	close(f.done)

	if err == nil {
		return docs, nil
	}
	if c := staleGoDocs(); c != nil {
		return c, nil
	}
	return nil, err
}

// The result of a fetch from an address that is no longer in use is dropped.
func setGoDocsCache(docs *GoDocs) {
	docsMu.Lock()
	defer docsMu.Unlock()
	if docs.from != DocsURL() {
		return
	}
	docsData = docs
	docsAt = time.Now()
	docsFailUntil = time.Time{}
	docsFails = 0
}

// parseGoDocs parses the docs HTML into a GoDocs catalog.
func parseGoDocs(html []byte) (*GoDocs, error) {
	text := string(html)
	priceRows, err := parsePriceTable(text)
	if err != nil {
		return nil, err
	}
	endpointRows, err := parseEndpointTable(text)
	if err != nil {
		return nil, err
	}

	models := make(map[string]ModelInfo, len(endpointRows))
	// Seed from the endpoints table (id + display name + endpoint + SDK).
	for id, ep := range endpointRows {
		models[id] = ModelInfo{
			ID:          id,
			DisplayName: ep.displayName,
			Endpoint:    ep.endpoint,
			SDKPackage:  ep.sdk,
			Protocol:    protocolForEndpoint(ep.endpoint),
			Tiers:       []PriceTier{},
		}
	}
	// Merge pricing tiers, keyed by normalized model id. Tiers of models that
	// appear only in the pricing table (not the endpoints table) still get an
	// entry so prices are never dropped.
	for id, tiers := range priceRows {
		m, ok := models[id]
		if !ok {
			m = ModelInfo{ID: id, DisplayName: id, Tiers: []PriceTier{}}
		}
		m.Tiers = tiers
		models[id] = m
	}
	return &GoDocs{Models: models}, nil
}

// priceRow is one parsed pricing-table row before tier grouping.
type priceRow struct {
	model string
	tier  PriceTier
}

// parsePriceTable extracts the pricing table (identified by a "Cached Read"
// header) and groups rows into per-model tier lists. Rows are kept in docs
// order so tier order is stable.
func parsePriceTable(html string) (map[string][]PriceTier, error) {
	table, ok := findTable(html, "Cached Read")
	if !ok {
		return nil, fmt.Errorf("docs: pricing table (Cached Read) not found")
	}
	rows := extractRows(table)
	out := make(map[string][]PriceTier, len(rows))
	for _, r := range rows {
		cells := extractCells(r)
		if len(cells) < 6 {
			continue
		}
		name := stripTags(cells[0])
		if name == "" {
			continue
		}
		// Tier label from a parenthetical suffix; normalize ≤ / > variants.
		model, label := splitTier(name)
		id := normalizeModelID(model)
		pr := priceRow{model: id, tier: PriceTier{
			Label:      label,
			In:         parsePrice(stripTags(cells[1])),
			Out:        parsePrice(stripTags(cells[2])),
			CacheRead:  parsePrice(stripTags(cells[3])),
			CacheWrite: parsePrice(stripTags(cells[4])),
			U:          parsePrice(stripTags(cells[5])),
		}}
		out[id] = append(out[id], pr.tier)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("docs: pricing table parsed 0 rows")
	}
	return out, nil
}

// splitTier separates "GPT 5.6 Luna (≤ 272K tokens)" into the base model name
// and the tier label ("≤ 272K tokens"); names without a parenthetical get an
// empty label. The label is trimmed of the parenthetical characters.
func splitTier(name string) (model, label string) {
	m := reTierSuffix.FindStringSubmatch(name)
	if m == nil {
		return name, ""
	}
	label = strings.TrimSpace(m[1])
	model = strings.TrimSpace(strings.TrimSuffix(name, m[0]))
	return model, label
}

// endpointRow is one parsed endpoints-table row.
type endpointRow struct {
	id          string
	displayName string
	endpoint    string
	sdk         string
}

// parseEndpointTable extracts the endpoints table (identified by an
// "AI SDK Package" header) into model id → endpoint info.
func parseEndpointTable(html string) (map[string]endpointRow, error) {
	table, ok := findTable(html, "AI SDK Package")
	if !ok {
		return nil, fmt.Errorf("docs: endpoints table (AI SDK Package) not found")
	}
	rows := extractRows(table)
	out := make(map[string]endpointRow, len(rows))
	for _, r := range rows {
		cells := extractCells(r)
		if len(cells) < 4 {
			continue
		}
		name := stripTags(cells[0])
		id := stripTags(cells[1])
		endpoint := stripTags(cells[2])
		sdk := stripTags(cells[3])
		if id == "" || endpoint == "" {
			continue
		}
		// The docs sometimes show "MiMo-V2.5" while the id is "mimo-v2.5".
		// Keep the docs' display name for the dialog, but the id is the key.
		out[id] = endpointRow{id: id, displayName: name, endpoint: endpoint, sdk: sdk}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("docs: endpoints table parsed 0 rows")
	}
	return out, nil
}

// findTable returns the first <table> whose header cells contain the given
// header text (case-insensitive), or ok=false.
func findTable(html, header string) (string, bool) {
	re := regexp.MustCompile(`(?s)<table.*?</table>`)
	for _, t := range re.FindAllString(html, -1) {
		head := regexp.MustCompile(`(?s)<th[^>]*>.*?</th>`)
		for _, th := range head.FindAllString(t, -1) {
			if strings.Contains(strings.ToLower(stripTags(th)), strings.ToLower(header)) {
				return t, true
			}
		}
	}
	return "", false
}

// extractRows returns the <tr> fragments of a table, excluding header rows
// (those whose first cell is a <th>).
func extractRows(table string) []string {
	re := regexp.MustCompile(`(?s)<tr[^>]*>(.*?)</tr>`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(table, -1) {
		if strings.HasPrefix(m[1], "<th") || strings.Contains(m[1], "<th>") {
			continue
		}
		out = append(out, m[1])
	}
	return out
}

// extractCells returns the <td> fragments of a row.
func extractCells(row string) []string {
	re := regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	ms := re.FindAllStringSubmatch(row, -1)
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m[1])
	}
	return out
}

// SortedModelIDs returns the model ids in stable (sorted) order.
func (d *GoDocs) SortedModelIDs() []string {
	ids := make([]string, 0, len(d.Models))
	for id := range d.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// GoDocs returns the docs catalog, fetching it when the cache is older than
// 24h (or on demand via ForceGoDocs). On fetch failure the cached catalog is
// kept; only when nothing is cached at all is an error returned.
func (c *Client) GoDocs(ctx context.Context) (*GoDocs, error) {
	return refreshGoDocs(ctx)
}

// ForceGoDocs re-fetches the docs page unconditionally and replaces the cache.
// On failure the previous catalog is kept and the error is returned.
func (c *Client) ForceGoDocs(ctx context.Context) (*GoDocs, error) {
	docs, err := fetchGoDocs(ctx)
	if err != nil {
		if c := CachedGoDocs(); c != nil {
			return c, err
		}
		return nil, err
	}
	setGoDocsCache(docs)
	return docs, nil
}

// ResetGoDocsCacheForTest clears the process-wide docs cache. Tests use it to
// isolate catalog state between cases.
func ResetGoDocsCacheForTest() {
	docsMu.Lock()
	defer docsMu.Unlock()
	docsData = nil
	docsAt = time.Time{}
	docsFailUntil = time.Time{}
	docsFails = 0
}
