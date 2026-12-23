// Package vision implements the vision bridge (VISION_BRIDGE_REQUIREMENTS.md):
// reading images for text-only models with a vision-capable engine and
// substituting a fenced text transcript in place of the raw image bytes.
//
// Decision ladder (mirrors codex-router's bridgeVisionInput):
//
//  1. hasImage(body) false → return unchanged, zero cost.
//  2. capability(routeModel) true → return unchanged (vision models are never
//     bridged; the capability source is injected so a probe can refine it).
//  3. bridge disabled / no engine → STRIP: replace each image part with a
//     readable text placeholder so the text-only model never receives raw
//     bytes and the client never sees a raw 400.
//  4. bridge enabled + engine → READ each image with an engine and substitute
//     fenced evidence; a failed read degrades that one image to a placeholder
//     (the rest of the turn proceeds). Up to 3 engines form a fallback chain:
//     the next is tried only after the previous exhausts its retries. Reads
//     run with at most VisionReadConcurrency in flight per turn.
package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/goproxy/goproxy-core/internal/jsonx"
)

// VisionReadConcurrency caps the number of concurrent vision-engine reads per
// turn (VISION_BRIDGE_REQUIREMENTS.md §4.5: the engine is a rate-limited
// account, not a worker pool).
const VisionReadConcurrency = 4

// BridgeStats reports what MaybeBridge did to a request body.
type BridgeStats struct {
	// Bridged is true when at least one image part was substituted with
	// evidence (a read happened) or a same-image pointer.
	Bridged bool
	// Images is the number of image parts found in the request.
	Images int
	// Stripped is true when image parts were replaced with the "could not be
	// read" placeholder (bridge off / no engine).
	Stripped bool
	// EvidenceReplaced is the number of image parts substituted with evidence.
	EvidenceReplaced int
	// Deduped is the number of image parts that were duplicates of an earlier
	// image in the same turn (rendered as a pointer, not a second read).
	Deduped int
	// Engine is the engine (model id) that succeeded for the first image, or
	// the first engine of the chain when the first image's read failed.
	Engine string
	// EngineTried lists the engine names (model ids) actually attempted this
	// turn, in the order they were first tried (for logging; a failed-then-
	// fallback read appends the next engine).
	EngineTried []string
	// Reads is the number of vision-engine calls made.
	Reads int
	// ReadErrors is the number of failed reads (degraded to placeholders).
	ReadErrors int
	// CacheHits is the number of reads served from the evidence cache
	// (no engine call, no billing).
	CacheHits int
}

// CapabilityFunc reports whether a bare model id (vendor prefix stripped,
// normalized) accepts image input. The real capability source is injected by
// the caller (static catalog metadata in Phase A, a probe later).
type CapabilityFunc func(bareModel string) bool

// EngineResolver returns the vision engine to use. It may be nil when no
// engine can be resolved. A custom resolver yields a single-engine chain (no
// automatic fallback — the resolver is the caller's full decision).
type EngineResolver func() (Engine, error)

// ImageReader performs one vision-engine read. *Reader is the production
// implementation (HTTP + retries + usage reporting); tests inject fakes.
type ImageReader interface {
	// Read sends one vision-engine call for a single image. The optional
	// onRead callback is invoked once the read completes (success or
	// failure) with the usage outcome (R6.3 — bridged reads appear as their
	// own request records).
	Read(ctx context.Context, e Engine, prompt, imageURL string, onRead func(ReadUsage)) (string, error)
}

// Bridge decides whether a request body needs the vision bridge and performs
// the substitution. The zero value is a bridge that is always off.
type Bridge struct {
	// Enabled mirrors the operator's setting.
	Enabled bool
	// Engine is the operator's pinned engine (account id; empty = auto).
	Engine string
	// Effort is the operator's reasoning-effort choice ("" | low|medium|high).
	Effort string
	// Local is the operator's local endpoint (base URL + model; never
	// auto-selected).
	Local *LocalVision
	// Provider selects the preferred provider ("opencode" | "commandcode" | "").
	Provider string `json:"provider"`
	// VisionModel is the selected vision model id (bare or slug).
	VisionModel string `json:"visionModel"`
	// Capability is the injected per-model vision capability lookup. When
	// nil, no model is vision-capable.
	Capability CapabilityFunc
	// CapabilityRoute, when set, is consulted with the full route model
	// (provider prefix kept) and takes precedence over Capability, so the
	// answer can be provider-scoped.
	CapabilityRoute func(routeModel string) bool
	// Reader performs the actual vision-engine reads (nil → strip path).
	Reader ImageReader
	// Resolve returns the engine to use; when nil, the bridge falls back to
	// the built-in resolution (pin/local/auto chain).
	Resolve EngineResolver
	// RankedVision returns the ranked engine chain (cheapest first, up to 3)
	// for auto-selection. Injected by the caller; when nil the bridge falls
	// back to CheapestVision (single engine) or cannot auto-resolve.
	RankedVision func() []Engine
	// CheapestVision returns the account id of the cheapest vision-capable
	// enabled account ("" when none). Backward-compatible single-engine form
	// of RankedVision (kept for callers that only know "the cheapest one").
	CheapestVision func() (accountID, model string)
	// Cache is the evidence record cache (may be nil — reads then always
	// call the engine).
	Cache *RecordCache

	// rank makes the RankedVision of the chosen provider and model.
	rank func(provider, model string) func() []Engine
	// mu guards all of the above against UpdateSettings: a request works with
	// the copy that now returns.
	mu    sync.Mutex
	reads *turnReads
}

// now is the bridge as it is set at this moment. A settings change does not
// reach a request that is under way.
func (b *Bridge) now() *Bridge {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reads == nil {
		b.reads = &turnReads{byKey: map[string]*turnInflight{}}
	}
	return &Bridge{
		Enabled: b.Enabled, Engine: b.Engine, Effort: b.Effort, Local: b.Local, Provider: b.Provider, VisionModel: b.VisionModel,
		Capability: b.Capability, CapabilityRoute: b.CapabilityRoute, Reader: b.Reader, Resolve: b.Resolve,
		RankedVision: b.RankedVision, CheapestVision: b.CheapestVision, Cache: b.Cache, reads: b.reads,
	}
}

// turnReads dedups concurrent identical reads across turns (imageURL +
// question + effort): one leader runs the whole engine chain per image;
// waiters share its result.
type turnReads struct {
	mu    sync.Mutex
	byKey map[string]*turnInflight
}

// turnInflight is one in-flight turn-level read: the leader closes done with
// the final evidence ("" on total failure); waiters block on it.
type turnInflight struct {
	done   chan struct{}
	result string
}

// turnKey is the turn-level in-flight dedup key: image + question + effort.
// It deliberately excludes the engine — the whole chain attempt is the unit,
// so a failed-then-fallback read is one shared unit, never re-read.
func turnKey(imageURL, question, effort string) string {
	return strings.Join([]string{effort, imageURL, question}, "\x00")
}

// LocalVision mirrors config.LocalVision (avoid importing config here).
type LocalVision struct {
	BaseURL string
	Model   string
}

// UpdateSettings applies live settings from admin PUT without restart.
func (b *Bridge) UpdateSettings(enabled bool, engine, effort, provider, visionModel string, local *LocalVision) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.Enabled = enabled
	b.Engine = engine
	b.Effort = effort
	b.Provider = provider
	b.VisionModel = visionModel
	b.Local = local
	if b.rank != nil {
		b.RankedVision = b.rank(provider, visionModel)
	}
}

// ResolvedEngines returns the resolved engine chain (cheapest first, up to 3)
// for the admin snapshot, or nil when none can be resolved. It never fails
// the turn — MaybeBridge strips when this is empty.
func (b *Bridge) ResolvedEngines() []Engine {
	b = b.now()
	if !b.Enabled {
		return nil
	}
	engines, err := b.resolveEngines()
	if err != nil {
		return nil
	}
	return engines
}

// PinError returns "" when the pinned engine resolves, or a descriptive error
// when the operator pinned an engine that does not resolve (account id not
// found / not vision-capable). The bridge never fails the turn on an
// unresolvable pin — it strips instead — but the admin surface exposes this so
// the operator sees the misconfiguration (R3.2).
func (b *Bridge) PinError() string {
	b = b.now()
	if !b.Enabled || b.Local != nil && b.Local.BaseURL != "" {
		return "" // disabled, or a local pin (always resolvable)
	}
	// Provider+VisionModel preferred pin validation: model must be vision-capable.
	if b.Provider != "" && b.VisionModel != "" {
		if b.Capability != nil && !b.Capability(stripProviderPrefix(b.VisionModel)) {
			return fmt.Sprintf("vision model %q is not vision-capable", b.VisionModel)
		}
	}
	if b.Engine == "" && b.Provider == "" {
		return ""
	}
	// Legacy Engine pin still validated.
	if b.Engine != "" {
		engines, err := b.resolveEngines()
		if err != nil {
			return err.Error()
		}
		if len(engines) == 0 || (engines[0].AccountID != b.Engine && engines[0].Model != b.Engine) {
			return fmt.Sprintf("pinned vision engine %q does not resolve (account not found or not vision-capable)", b.Engine)
		}
	}
	// Provider+VisionModel: RankedVision returns nil on invalid model, so
	// resolveEngines will error — surface it.
	if b.Provider != "" && b.VisionModel != "" {
		if _, err := b.resolveEngines(); err != nil {
			return err.Error()
		}
	}
	return ""
}

// MaybeBridge runs the decision ladder over the request body. It returns the
// body to forward and the stats describing what happened. The returned body
// is the same slice when nothing changed; it is a fresh JSON encoding when
// image parts were stripped or replaced with evidence.
func (b *Bridge) MaybeBridge(ctx context.Context, routeModel string, body []byte) ([]byte, BridgeStats) {
	var stats BridgeStats
	if len(body) == 0 {
		return body, stats
	}
	// 1. Cheap scan: no images → passthrough, zero cost.
	images := hasImage(body)
	if images == 0 {
		return body, stats
	}
	stats.Images = images
	b = b.now()

	// 2. Vision-capable model → passthrough (never bridged). The lookup
	// receives the bare model id (provider prefix stripped; the injected
	// source normalizes further as needed).
	capable := false
	if b.CapabilityRoute != nil {
		capable = b.CapabilityRoute(routeModel)
	} else if b.Capability != nil {
		capable = b.Capability(stripProviderPrefix(routeModel))
	}
	if capable {
		return body, stats
	}

	// 3+4. Bridge off or no reader → strip. Bridge on → read + substitute.
	if b.Enabled && b.Reader != nil {
		return b.readAndBridge(ctx, body, &stats)
	}

	reason := "vision bridge is off"
	if b.Enabled {
		reason = "no vision engine is available"
	}
	stripped, err := stripImages(body, reason)
	if err != nil {
		// On a parse failure the body is forwarded unchanged — the upstream
		// error path is the honest answer rather than a corrupted payload.
		return body, stats
	}
	stats.Stripped = true
	return stripped, stats
}

// imgTask is one image part to process in the turn.
type imgTask struct {
	n   int // 1-based image number across the whole request
	url string
	dup bool // duplicate of an earlier image in this turn → sameImageBlock
}

// readOutcome is one image's contribution to the stats. Counters are merged
// after the worker pool drains so the shared BridgeStats is never written
// concurrently (no races under -race).
type readOutcome struct {
	reads            int
	readErrors       int
	evidenceReplaced int
	cacheHits        int
	tried            []string // engines actually attempted, in order
	engine           string   // model of the engine that succeeded ("" on failure)
}

// readAndBridge resolves the engine chain, reads every image (bounded
// concurrency), and substitutes fenced evidence. A failed read degrades that
// one image to a placeholder. Reads are cached per (engine, effort, account,
// image-url) + question; concurrent identical reads share one in-flight call;
// duplicate images within a turn render a pointer to the first reading.
func (b *Bridge) readAndBridge(ctx context.Context, body []byte, stats *BridgeStats) ([]byte, BridgeStats) {
	engines, err := b.resolveEngines()
	if err != nil || len(engines) == 0 {
		// Unresolvable engine (pin didn't resolve / no cheap candidate) →
		// strip with the engine-unavailable reason; never fail the turn.
		stripped, serr := stripImages(body, "no vision engine is available")
		if serr != nil {
			return body, *stats
		}
		stats.Stripped = true
		return stripped, *stats
	}
	// The engine that will be reported is the first of the chain; the read
	// loop refines it to the engine that actually succeeded for image 1.
	stats.Engine = engines[0].Model

	// Question semantics (§4.4): only the newest image follows the newest
	// question; older images keep the question of the message they're in.
	questions := imageQuestions(body)

	// Enumerate image parts once; duplicates of an earlier image in the same
	// turn become sameImageBlock pointers (R5.5) — a read happens only for
	// the first occurrence.
	tasks := make([]imgTask, 0, stats.Images)
	seenImage := map[string]bool{}
	for _, im := range enumerateImages(body) {
		if seenImage[im.url] {
			tasks = append(tasks, imgTask{n: im.n, url: im.url, dup: true})
			stats.Deduped++
			continue
		}
		tasks = append(tasks, imgTask{n: im.n, url: im.url})
		seenImage[im.url] = true
	}

	// Bounded worker pool: at most VisionReadConcurrency reads in flight;
	// results are collected by index so the substitution order is preserved.
	results := make([]string, len(tasks))
	outcomes := make([]readOutcome, len(tasks))
	sem := make(chan struct{}, VisionReadConcurrency)
	var wg sync.WaitGroup
	for i := range tasks {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// A panic in the read path must degrade this one image, never
			// crash the daemon (or hang the turn's wg.Wait).
			defer func() {
				if r := recover(); r != nil {
					results[i] = placeholder(tasks[i].n, "vision read failed")
					outcomes[i] = readOutcome{readErrors: 1}
				}
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			t := tasks[i]
			if t.dup {
				results[i] = sameImageBlock(t.n)
				return
			}
			text, oc := b.readOne(ctx, t.n, t.url, questions[t.url], engines)
			results[i] = text
			outcomes[i] = oc
		}(i)
	}
	wg.Wait()

	// Merge per-image outcomes into the shared stats (single-threaded now).
	engineSet := map[string]bool{}
	for i, oc := range outcomes {
		stats.Reads += oc.reads
		stats.ReadErrors += oc.readErrors
		stats.EvidenceReplaced += oc.evidenceReplaced
		stats.CacheHits += oc.cacheHits
		for _, e := range oc.tried {
			if !engineSet[e] {
				engineSet[e] = true
				stats.EngineTried = append(stats.EngineTried, e)
			}
		}
		if i == 0 && oc.engine != "" {
			stats.Engine = oc.engine // the engine that succeeded for image 1
		}
	}
	stats.Bridged = stats.Bridged || stats.EvidenceReplaced > 0 || stats.Deduped > 0 || stats.CacheHits > 0

	out, err := replaceImages(body, func(n int, _ string) string {
		for i, t := range tasks {
			if t.n == n {
				return results[i]
			}
		}
		return placeholder(n, "vision read failed")
	})
	if err != nil {
		return body, *stats
	}
	return out, *stats
}

// readOne reads a single image through the engine chain with turn-level
// in-flight dedup: the leader runs the WHOLE chain (first engine, then
// fallbacks up to 3); concurrent identical reads (same image + question)
// share its final result. This mirrors codex-router's readWithAnyEngine — the
// chain attempt is the unit, so a failed-then-fallback read is shared, never
// re-read. The persistent record cache stays per-engine: a failed engine is
// never cached, so a future turn re-tries it honestly.
func (b *Bridge) readOne(ctx context.Context, n int, imageURL, question string, engines []Engine) (string, readOutcome) {
	// 1. Persistent cache check in chain order (a cached reading for any
	// engine is a free answer, R4.5).
	if ev, oc, ok := b.cacheHit(engines, imageURL, question); ok {
		return ev, oc
	}

	key := turnKey(imageURL, question, b.Effort)
	b.reads.mu.Lock()
	if ent, ok := b.reads.byKey[key]; ok {
		b.reads.mu.Unlock()
		return b.waitInflight(ctx, ent, n, engines)
	}
	b.reads.mu.Unlock()

	// 2b. The in-flight entry is absent — the leader may have JUST finished
	// (caching its result under reads.mu before deleting the entry, so our
	// lock/unlock above happens-before the cache read). Re-check the cache
	// before becoming a fresh leader: a warm cache means no chain re-run.
	if ev, oc, ok := b.cacheHit(engines, imageURL, question); ok {
		return ev, oc
	}

	b.reads.mu.Lock()
	if ent, ok := b.reads.byKey[key]; ok {
		// Lost the race to another leader (registered between our checks).
		b.reads.mu.Unlock()
		return b.waitInflight(ctx, ent, n, engines)
	}
	ent := &turnInflight{done: make(chan struct{})}
	b.reads.byKey[key] = ent
	b.reads.mu.Unlock()

	// Leader: run the engine chain. Cleanup runs from a defer so a panic in
	// runChain can never wedge current/future waiters for this key or leak
	// the inflight entry (a failed read degrades the image, never the turn).
	var (
		text string
		oc   readOutcome
	)
	defer func() {
		b.reads.mu.Lock()
		if oc.evidenceReplaced > 0 {
			ent.result = text
		}
		delete(b.reads.byKey, key)
		b.reads.mu.Unlock()
		close(ent.done)
	}()
	text, oc = b.runChain(ctx, n, imageURL, question, engines)
	return text, oc
}

// waitInflight blocks until the leader finishes or ctx is done (a waiter must
// not stay pinned to a slow leader after its client disconnected). The leader
// sets ent.result BEFORE close(ent.done), so reading it after the channel
// closes is race-free.
func (b *Bridge) waitInflight(ctx context.Context, ent *turnInflight, n int, engines []Engine) (string, readOutcome) {
	var oc readOutcome
	oc.tried = []string{engines[0].Model}
	select {
	case <-ent.done:
	case <-ctx.Done():
		oc.readErrors = 1
		return placeholder(n, "vision read canceled"), oc
	}
	ev := ent.result
	if ev == "" {
		oc.readErrors = 1
		return placeholder(n, "vision read failed"), oc
	}
	oc.evidenceReplaced = 1
	oc.engine = engines[0].Model // the leader's chain head (approximation)
	return ev, oc
}

// cacheHit consults the persistent record cache for each engine in chain
// order (cheapest first): the first engine with a cached reading wins. It
// returns (evidence, outcome, true) on a hit, ("", zero, false) otherwise.
func (b *Bridge) cacheHit(engines []Engine, imageURL, question string) (string, readOutcome, bool) {
	if b.Cache == nil {
		return "", readOutcome{}, false
	}
	for _, engine := range engines {
		if ev := b.Cache.Get(engine.Model, b.Effort, engine.AccountID, imageURL, question); ev != "" {
			return ev, readOutcome{cacheHits: 1, tried: []string{engine.Model}, engine: engine.Model}, true
		}
	}
	return "", readOutcome{}, false
}

// runChain tries each engine in the chain in order; the next is tried only
// after the previous exhausts its retries (R3.4). Each engine's persistent
// cache is consulted in order FIRST (a cache hit = no spend, R4.5) — the
// chain ordering (cheapest first) is preserved: engine-1 is tried fresh before
// engine-2's cached reading is served. The cache key stays per-engine: a
// failed engine is never cached, so a future turn re-tries it honestly.
func (b *Bridge) runChain(ctx context.Context, n int, imageURL, question string, engines []Engine) (string, readOutcome) {
	var oc readOutcome
	seen := map[string]bool{}
	for i, engine := range engines {
		if seen[engineKey(engine)] {
			continue // same engine listed twice — don't re-try it
		}
		seen[engineKey(engine)] = true
		// Per-engine cache hit → no engine call, no billing (R4.5).
		if b.Cache != nil {
			if ev := b.Cache.Get(engine.Model, b.Effort, engine.AccountID, imageURL, question); ev != "" {
				oc.cacheHits++
				oc.tried = append(oc.tried, engine.Model)
				oc.engine = engine.Model
				return ev, oc
			}
		}
		oc.reads++
		oc.tried = append(oc.tried, engine.Model)
		desc, rerr := b.readEngine(ctx, engine, question, imageURL)
		if rerr != nil {
			if i == len(engines)-1 {
				// All engines exhausted → degrade this one image.
				oc.readErrors++
				return placeholder(n, "vision read failed: "+rerr.Error()), oc
			}
			continue // next engine in the chain
		}
		if ok, _ := ValidateEvidence(desc); !ok {
			// Non-conforming reply: flag it, still pass it (the downstream
			// model treats absent detail as unread, not absent).
			desc = "Transcribed image content (incomplete — did not come back in the shape it was asked for):\n" + desc
		}
		oc.evidenceReplaced++
		oc.engine = engine.Model
		ev := FenceEvidence(TruncateEvidence(desc, DefaultEvidenceCap))
		if b.Cache != nil {
			// Cache the FINAL fenced text so a later turn is byte-identical.
			b.Cache.Put(engine.Model, b.Effort, engine.AccountID, imageURL, question, ev)
		}
		return ev, oc
	}
	// Defensive: no engines (caller ensures non-empty).
	oc.readErrors++
	return placeholder(n, "vision read failed"), oc
}

// readEngine performs the actual read through the reader, forwarding the
// per-read usage recorder attached to the context (R6.3).
func (b *Bridge) readEngine(ctx context.Context, engine Engine, question, imageURL string) (string, error) {
	if b.Reader == nil {
		return "", fmt.Errorf("no vision reader")
	}
	return b.Reader.Read(ctx, engine, BuildPrompt(question), imageURL, readRecorder(ctx))
}

// enumerateImages lists every image part in the request in substitution order
// (1-based image numbers across the whole request).
func enumerateImages(body []byte) []imgTask {
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	var out []imgTask
	n := 0
	for _, m := range doc.Messages {
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []map[string]any
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if t, _ := p["type"].(string); t != "image_url" {
				continue
			}
			n++
			out = append(out, imgTask{n: n, url: imageURLOf(p)})
		}
	}
	return out
}

// imageQuestions maps each image URL in the request to the question it should
// be read for: the newest image follows the newest user text; older images
// keep the question of the message they appear in ("" when none).
func imageQuestions(body []byte) map[string]string {
	var doc struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil
	}
	out := map[string]string{}
	// Pass 1: newest user text (the current question).
	latest := ""
	for _, m := range doc.Messages {
		if m.Role != "user" || len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []map[string]any
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			if t, _ := p["type"].(string); t == "text" {
				if s, _ := p["text"].(string); s != "" {
					latest = s
				}
			}
		}
	}
	// Pass 2: assign — the LAST image in the whole request gets the newest
	// question; earlier images get their message's own text.
	for _, m := range doc.Messages {
		if m.Role != "user" || len(m.Content) == 0 || m.Content[0] != '[' {
			continue
		}
		var parts []map[string]any
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		var msgText string
		for _, p := range parts {
			if t, _ := p["type"].(string); t == "text" {
				if s, _ := p["text"].(string); s != "" {
					msgText = s
				}
			}
		}
		for _, p := range parts {
			if t, _ := p["type"].(string); t == "image_url" {
				url := imageURLOf(p)
				if url == "" {
					continue
				}
				q := msgText
				if q == "" {
					q = latest // newest image follows the newest question
				}
				out[url] = q
			}
		}
	}
	return out
}

// engineKey uniquely identifies an engine for the per-turn dedup of engines
// listed twice in a chain (same account+model).
func engineKey(e Engine) string {
	if e.LocalBase != "" {
		return "local:" + e.LocalBase + ":" + e.Model
	}
	return "acct:" + e.AccountID + ":" + e.Model
}

// resolveEngines resolves the ordered engine chain (up to 3):
//
//   - a custom Resolve → its single engine (the caller owns the decision).
//   - a local pin → [local] only (never falls back off itself).
//   - an account pin → [pinned] only (a pin is the operator's explicit
//     choice; if it fails, degrade — never silently re-select).
//   - auto → the ranked chain from RankedVision (cheapest first, up to 3),
//     falling back to CheapestVision (single) when RankedVision is nil.
func (b *Bridge) resolveEngines() ([]Engine, error) {
	if b.Resolve != nil {
		e, err := b.Resolve()
		if err != nil {
			return nil, err
		}
		if e.Model == "" {
			return nil, errNoEngine
		}
		return []Engine{e}, nil
	}
	// Local pin (or local as the only configured engine) — never falls back.
	if b.Local != nil && b.Local.BaseURL != "" {
		return []Engine{{Model: b.Local.Model, LocalBase: b.Local.BaseURL}}, nil
	}
	// Pinned account engine — never falls back off itself.
	if b.Engine != "" {
		e, err := b.pinnedEngine(b.Engine)
		if err != nil {
			return nil, err
		}
		return []Engine{e}, nil
	}
	// Auto: ranked vision-capable enabled accounts, cheapest first, up to 3.
	if b.RankedVision != nil {
		if chain := b.RankedVision(); len(chain) > 0 {
			if len(chain) > 3 {
				chain = chain[:3]
			}
			return chain, nil
		}
	}
	if b.CheapestVision != nil {
		if id, model := b.CheapestVision(); id != "" {
			return []Engine{{AccountID: id, Model: model}}, nil
		}
	}
	return nil, errNoEngine
}

// pinnedEngine resolves a pinned engine reference (an account id): the
// account must exist and be vision-capable (matched against the auto chain —
// the account's resolved vision model). It returns an error when the pin does
// not resolve (the operator must see it — never a silent re-selection). When
// no engine resolver is injected (standalone bridge), the pin is used
// verbatim as the account id + model (best-effort, cannot be verified).
func (b *Bridge) pinnedEngine(ref string) (Engine, error) {
	if ref == "" {
		return Engine{}, errNoEngine
	}
	if b.RankedVision != nil || b.CheapestVision != nil {
		for _, e := range b.autoChain() {
			if e.AccountID == ref || e.Model == ref {
				return e, nil
			}
		}
		return Engine{}, fmt.Errorf("pinned vision engine %q does not resolve (account not found or not vision-capable)", ref)
	}
	return Engine{AccountID: ref, Model: ref}, nil
}

// autoChain returns the auto-selected engine chain (may be empty).
func (b *Bridge) autoChain() []Engine {
	if b.RankedVision != nil {
		return b.RankedVision()
	}
	if b.CheapestVision != nil {
		if id, model := b.CheapestVision(); id != "" {
			return []Engine{{AccountID: id, Model: model}}
		}
	}
	return nil
}

// errNoEngine is returned when no engine could be resolved.
var errNoEngine = &noEngineError{}

type noEngineError struct{}

func (e *noEngineError) Error() string { return "no vision engine available" }

// stripProviderPrefix removes the known provider scopes ("opencode-go/",
// "commandcode/") from a route model id so capability lookups see the bare
// model (mirrors proxy.normalizeModel).
func stripProviderPrefix(m string) string {
	for _, p := range []string{"opencode-go/", "commandcode/"} {
		m = strings.TrimPrefix(m, p)
	}
	return m
}

// hasImage scans the request JSON for image_url content parts (cheap scan —
// no full parse). It returns the number of image parts found. Only top-level
// "messages" are considered; a message "content" that is a string (no parts)
// cannot carry an image.
func hasImage(body []byte) int {
	// Every image part spells "image" (image_url, input_image) in the body;
	// without it, or a \u escape that could hide it, there is nothing to find.
	if !bytes.Contains(body, []byte("image")) && !bytes.Contains(body, []byte(`\u`)) {
		return 0
	}
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0
	}
	count := countResponsesImages(body)
	for _, m := range doc.Messages {
		if len(m.Content) == 0 || m.Content[0] != '[' {
			continue // string content or absent — no parts
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(m.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			var t string
			if len(p["type"]) > 0 && json.Unmarshal(p["type"], &t) == nil && t == "image_url" {
				count++
			}
		}
	}
	return count
}

// countResponsesImages counts input_image parts in a Responses-shape body:
// input[].content[] with type "input_image".
func countResponsesImages(body []byte) int {
	var doc struct {
		Input []struct {
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0
	}
	count := 0
	for _, it := range doc.Input {
		if len(it.Content) == 0 || it.Content[0] != '[' {
			continue
		}
		var parts []map[string]json.RawMessage
		if json.Unmarshal(it.Content, &parts) != nil {
			continue
		}
		for _, p := range parts {
			var t string
			if len(p["type"]) > 0 && json.Unmarshal(p["type"], &t) == nil && t == "input_image" {
				count++
			}
		}
	}
	return count
}

// replaceResponsesImages rewrites input_image parts of a Responses-shape body
// (numbering continues from *n), returning the body unchanged when none exist.
func replaceResponsesImages(body []byte, n *int, fn func(n int, imageURL string) string) ([]byte, error) {
	var doc struct {
		Input []map[string]json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Input) == 0 {
		return body, nil
	}
	changed := false
	for ii := range doc.Input {
		raw, ok := doc.Input[ii]["content"]
		if !ok || len(raw) == 0 || raw[0] != '[' {
			continue
		}
		var parts []map[string]any
		if err := json.Unmarshal(raw, &parts); err != nil {
			continue
		}
		msgChanged := false
		for pi := range parts {
			if t, _ := parts[pi]["type"].(string); t != "input_image" {
				continue
			}
			*n++
			parts[pi] = map[string]any{
				"type": "input_text",
				"text": fn(*n, responsesImageURL(parts[pi])),
			}
			msgChanged = true
			changed = true
		}
		if msgChanged {
			repl, err := jsonx.Marshal(parts)
			if err != nil {
				return nil, err
			}
			doc.Input[ii]["content"] = repl
		}
	}
	if !changed {
		return body, nil
	}
	out := make(map[string]json.RawMessage)
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	items, err := jsonx.Marshal(doc.Input)
	if err != nil {
		return nil, err
	}
	out["input"] = items
	return jsonx.Marshal(out)
}

// responsesImageURL extracts the URL of a Responses input_image part, which
// carries either a plain string or an {url} object.
func responsesImageURL(part map[string]any) string {
	switch v := part["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		u, _ := v["url"].(string)
		return u
	}
	return ""
}

// replaceImages rewrites the body, calling fn for each image part (numbered
// across the whole request) and substituting the returned text part. Non-image
// parts, ordering, roles, tools and top-level fields are preserved.
func replaceImages(body []byte, fn func(n int, imageURL string) string) ([]byte, error) {
	var doc struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	n := 0
	changed := false
	for mi := range doc.Messages {
		raw, ok := doc.Messages[mi]["content"]
		if !ok || len(raw) == 0 || raw[0] != '[' {
			continue
		}
		var parts []map[string]any
		if err := json.Unmarshal(raw, &parts); err != nil {
			continue
		}
		msgChanged := false
		for pi := range parts {
			t, _ := parts[pi]["type"].(string)
			if t != "image_url" {
				continue
			}
			n++
			url := imageURLOf(parts[pi])
			parts[pi] = map[string]any{
				"type": "text",
				"text": fn(n, url),
			}
			msgChanged = true
			changed = true
		}
		if msgChanged {
			repl, err := jsonx.Marshal(parts)
			if err != nil {
				return nil, err
			}
			doc.Messages[mi]["content"] = repl
		}
	}
	if changed {
		rewritten, err := marshalDoc(doc, body)
		if err != nil {
			return nil, err
		}
		body = rewritten
	}
	// Responses-shape input_image parts continue the same numbering.
	return replaceResponsesImages(body, &n, fn)
}

// imageURLOf extracts the image_url from an image part.
func imageURLOf(part map[string]any) string {
	iu, ok := part["image_url"].(map[string]any)
	if !ok {
		return ""
	}
	if u, _ := iu["url"].(string); u != "" {
		return u
	}
	if u, _ := part["image_url"].(string); u != "" {
		return u
	}
	return ""
}

// stripImages rewrites the body replacing every image_url part with a text
// part carrying the placeholder, preserving the rest of the message structure.
func stripImages(body []byte, reason string) ([]byte, error) {
	return replaceImages(body, func(n int, _ string) string {
		return placeholder(n, reason)
	})
}

// placeholder renders the strip text for image N.
func placeholder(n int, reason string) string {
	var buf bytes.Buffer
	buf.WriteString("[Image ")
	buf.WriteString(itoa(n))
	buf.WriteString(" could not be read: ")
	buf.WriteString(reason)
	buf.WriteString("]")
	return buf.String()
}

// sameImageBlock renders the pointer text for a duplicate image (R5.5).
func sameImageBlock(n int) string {
	return fmt.Sprintf("[Image %d is a duplicate of an earlier image in this turn; see the first reading above.]", n)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

// marshalDoc re-marshals the message list back into a request body, keeping
// every top-level field the client sent (model, stream, tools, …). When
// marshaling somehow fails the original body is returned (never a corrupted
// payload).
func marshalDoc(doc struct {
	Messages []map[string]json.RawMessage `json:"messages"`
}, fallback []byte) ([]byte, error) {
	out := make(map[string]json.RawMessage)
	if err := json.Unmarshal(fallback, &out); err != nil {
		return nil, err
	}
	msgs, err := jsonx.Marshal(doc.Messages)
	if err != nil {
		return nil, err
	}
	out["messages"] = msgs
	return jsonx.Marshal(out)
}
