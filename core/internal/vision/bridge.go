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
//  4. bridge enabled + engine → READ each image with the engine and substitute
//     fenced evidence; a failed read degrades that one image to a placeholder
//     (the rest of the turn proceeds).
package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
)

// BridgeStats reports what MaybeBridge did to a request body.
type BridgeStats struct {
	// Bridged is true when at least one image part was substituted with
	// evidence (a read happened).
	Bridged bool
	// Images is the number of image parts found in the request.
	Images int
	// Stripped is true when image parts were replaced with the "could not be
	// read" placeholder (bridge off / no engine).
	Stripped bool
	// EvidenceReplaced is the number of image parts substituted with evidence.
	EvidenceReplaced int
	// Engine is the resolved engine (model id) used for reads, if any.
	Engine string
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
// engine can be resolved (auto-selection found nothing / pin didn't resolve).
type EngineResolver func() (Engine, error)

// Bridge decides whether a request body needs the vision bridge and performs
// the substitution. The zero value is a bridge that is always off.
type Bridge struct {
	// Enabled mirrors the operator's setting.
	Enabled bool
	// Engine is the operator's pinned engine (account id or model id; empty
	// = auto).
	Engine string
	// Effort is the operator's reasoning-effort choice ("" | low|medium|high).
	Effort string
	// Local is the operator's local endpoint (base URL + model; never
	// auto-selected).
	Local *LocalVision
	// Capability is the injected per-model vision capability lookup. When
	// nil, no model is vision-capable.
	Capability CapabilityFunc
	// Reader performs the actual vision-engine reads (nil → strip path).
	Reader *Reader
	// Resolve returns the engine to use; when nil, the bridge falls back to
	// the built-in resolution (cheapest vision-capable enabled account).
	Resolve EngineResolver
	// CheapestVision returns the account id of the cheapest vision-capable
	// enabled account ("" when none). Injected by the caller; when nil the
	// bridge cannot auto-resolve.
	CheapestVision func() (accountID, model string)
	// Cache is the evidence record cache (may be nil — reads then always
	// call the engine).
	Cache *RecordCache
}

// LocalVision mirrors config.LocalVision (avoid importing config here).
type LocalVision struct {
	BaseURL string
	Model   string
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

	// 2. Vision-capable model → passthrough (never bridged). The lookup
	// receives the bare model id (provider prefix stripped; the injected
	// source normalizes further as needed).
	if b.Capability != nil && b.Capability(stripProviderPrefix(routeModel)) {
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

// readAndBridge resolves the engine, reads every image, and substitutes fenced
// evidence. A failed read degrades that one image to a placeholder. Reads are
// cached per (engine, effort, account, image-url) + question; concurrent
// identical reads share one in-flight call.
func (b *Bridge) readAndBridge(ctx context.Context, body []byte, stats *BridgeStats) ([]byte, BridgeStats) {
	engine, err := b.resolveEngine()
	if err != nil || engine.Model == "" {
		// Unresolvable engine (pin didn't resolve / no cheap candidate) →
		// strip with the engine-unavailable reason; never fail the turn.
		stripped, serr := stripImages(body, "no vision engine is available")
		if serr != nil {
			return body, *stats
		}
		stats.Stripped = true
		return stripped, *stats
	}
	stats.Engine = engine.Model

	// Question semantics (§4.4): only the newest image follows the newest
	// question; older images keep the question of the message they're in.
	questions := imageQuestions(body)

	out, err := replaceImages(body, func(n int, imageURL string) string {
		question := questions[imageURL]
		// Cache hit → no engine call, no billing (R4.5).
		if b.Cache != nil {
			if ev := b.Cache.Get(engine.Model, b.Effort, engine.AccountID, imageURL, question); ev != "" {
				stats.CacheHits++
				return ev
			}
		}
		stats.Reads++
		// In-flight dedup: concurrent identical reads share one call.
		var ent *inflightEntry
		var leader bool
		if b.Cache != nil {
			ent, leader = b.Cache.ReadOrWait(engine.Model, b.Effort, engine.AccountID, imageURL, question)
			if !leader {
				ev := b.Cache.WaitResult(ent)
				if ev != "" {
					return ev
				}
				return placeholder(n, "vision read failed")
			}
		}
		desc, rerr := b.Reader.Read(ctx, engine, BuildPrompt(question), imageURL)
		if rerr != nil {
			if b.Cache != nil {
				b.Cache.Finish(engine.Model, b.Effort, engine.AccountID, imageURL, question, "")
			}
			stats.ReadErrors++
			return placeholder(n, "vision read failed: "+rerr.Error())
		}
		if ok, _ := ValidateEvidence(desc); !ok {
			// Non-conforming reply: flag it, still pass it (the downstream
			// model treats absent detail as unread, not absent).
			desc = "Transcribed image content (incomplete — did not come back in the shape it was asked for):\n" + desc
		}
		stats.EvidenceReplaced++
		stats.Bridged = true
		ev := FenceEvidence(TruncateEvidence(desc, DefaultEvidenceCap))
		if b.Cache != nil {
			// Cache the FINAL fenced text so a later turn is byte-identical.
			b.Cache.Put(engine.Model, b.Effort, engine.AccountID, imageURL, question, ev)
			b.Cache.Finish(engine.Model, b.Effort, engine.AccountID, imageURL, question, ev)
		}
		return ev
	})
	if err != nil {
		return body, *stats
	}
	return out, *stats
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

// resolveEngine picks the engine: pinned local, pinned account, or cheapest
// vision-capable enabled account. A pin that doesn't resolve is an error
// (never a silent re-selection); auto-selection returning nothing is also an
// error → caller strips.
func (b *Bridge) resolveEngine() (Engine, error) {
	if b.Resolve != nil {
		return b.Resolve()
	}
	// Local pin (or local as the only configured engine) — never falls back.
	if b.Local != nil && b.Local.BaseURL != "" {
		return Engine{Model: b.Local.Model, LocalBase: b.Local.BaseURL}, nil
	}
	// Pinned account engine.
	if b.Engine != "" {
		return Engine{AccountID: b.Engine, Model: b.Engine}, nil
	}
	// Auto: cheapest vision-capable enabled account.
	if b.CheapestVision != nil {
		if id, model := b.CheapestVision(); id != "" {
			return Engine{AccountID: id, Model: model}, nil
		}
	}
	return Engine{}, errNoEngine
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
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0
	}
	count := 0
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
			repl, err := json.Marshal(parts)
			if err != nil {
				return nil, err
			}
			doc.Messages[mi]["content"] = repl
		}
	}
	if !changed {
		return body, nil
	}
	return marshalDoc(doc, body)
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
	msgs, err := json.Marshal(doc.Messages)
	if err != nil {
		return nil, err
	}
	out["messages"] = msgs
	return json.Marshal(out)
}
