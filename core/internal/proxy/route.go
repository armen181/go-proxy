package proxy

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// newRequestID returns a unique request id for capture/replay (M2).
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (s *Server) logf(format string, args ...any) {
	log.Printf("proxy: "+format, args...)
}

// strAny returns v as a string ("" for non-strings).
func strAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// intAny returns v as an int (0 for non-numeric).
func intAny(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	default:
		return 0
	}
}

// estimateInputTokens returns a cheap estimate of the request's input tokens
// for the TPM rate limit: the JSON message content lengths (chars) divided by
// 4, capped at 1000 so a single request can never dominate the whole minute.
// When the body has no parseable messages the estimate falls back to 1000.
// It handles both chat.completions (messages) and responses (input) shapes.
func estimateInputTokens(body []byte) int {
	var doc struct {
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
		Input []struct {
			Content any `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 1000
	}
	var chars int
	for _, m := range doc.Messages {
		switch v := m.Content.(type) {
		case string:
			chars += len(v)
		case []any:
			for _, p := range v {
				if pm, ok := p.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok {
						chars += len(t)
					} else if t, ok := pm["input_text"].(string); ok {
						chars += len(t)
					}
				}
			}
		}
	}
	for _, m := range doc.Input {
		switch v := m.Content.(type) {
		case string:
			chars += len(v)
		case []any:
			for _, p := range v {
				if pm, ok := p.(map[string]any); ok {
					if t, ok := pm["text"].(string); ok {
						chars += len(t)
					} else if t, ok := pm["input_text"].(string); ok {
						chars += len(t)
					}
				}
			}
		}
	}
	if chars == 0 {
		return 1000
	}
	tokens := chars / 4
	if tokens > 1000 {
		tokens = 1000
	}
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// proxyToken returns the optional enforcement token.
func (s *Server) proxyToken() string {
	if snap := s.liveCfg(); snap != nil {
		return snap.Settings.ProxyToken
	}
	return ""
}

// recordVisionRead appends a synthetic request record for one bridged read
// (R6.3 / VISION_BRIDGE_REQUIREMENTS.md §4.8): model = the engine's model,
// account = the engine's account, status/latency/tokens from the read outcome.
// The record is a normal request record (replayed:false) and never re-enters
// the bridge. User attribution is copied from the main request.
func (s *Server) recordVisionRead(main store.RequestRecord, ru vision.ReadUsage) {
	// The record timestamp reflects when the read started (finish recomputes
	// LatencyMS from the start we pass it).
	start := time.Now().Add(-time.Duration(ru.LatencyMS) * time.Millisecond)
	rec := store.RequestRecord{
		Time:            start.UTC(),
		Model:           ru.Model,
		AccountID:       ru.AccountID,
		Provider:        ru.Engine,
		UserID:          main.UserID,
		UserName:        main.UserName,
		SessionID:       main.SessionID,
		ParentSessionID: main.ParentSessionID,
		Status:          ru.Status,
		Tokens:          ru.Tokens,
	}
	if ru.Error != "" {
		rec.Error = ru.Error
	}
	// Estimated cost from the parsed tokens via the per-model price table
	// (estimator-only data, same as the main request path).
	prices := livePrices(s.liveCfg())
	rec.EstimatedCost = estimateCost(ru.Model, ru.Tokens, prices)
	s.finish(rec, start)
}

// finish records the outcome to the store and SSE bus.
func (s *Server) finish(rec store.RequestRecord, start time.Time) {
	rec.LatencyMS = time.Since(start).Milliseconds()
	// M4: scrub error strings that may echo keys/paths from the upstream
	// before anything is persisted or streamed. The SSE event carries the
	// scrubbed error too (it is built from rec below).
	if rec.Error != "" {
		if r := s.redactor(s.liveCfg()); r != nil {
			rec.Error = r.Redact(rec.Error)
		}
	}
	if s.opts.Store != nil && s.opts.Store.Log != nil {
		if err := s.opts.Store.Log.Append(rec); err != nil {
			log.Printf("proxy: record request: %v", err)
		}
	}
	// The durable ledger gets every finished request (budgets, local usage).
	if s.opts.Store != nil {
		s.opts.Store.Ledger.Add(rec)
	}
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(Event{Type: EventRequestDone, Request: &rec})
	}
}
