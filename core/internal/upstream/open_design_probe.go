package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Open-Design limit probe constants. The runtime key (sk-amr-*) has no
// server-side usage endpoint, so the only live limit data obtainable with the
// key alone comes from error probing:
//   - the membership concurrency cap (10 concurrent streaming requests on the
//     "go" tier) with a live counter + reset timestamp, surfaced when the cap
//     is exceeded;
//   - the membership tier, named in the entitlement error for a disabled
//     model.
const (
	// openDesignProbeStreams is how many concurrent streaming requests the
	// probe fires. The observed Go-tier cap is 10, so 12 reliably trips it.
	openDesignProbeStreams = 12
	// openDesignProbeModel is the cheap model used for the burst.
	openDesignProbeModel = "deepseek-v4.1-flash"
	// openDesignProbeTierAttempts bounds the extra single (non-streaming)
	// calls spent trying to obtain the membership tier from a disabled model.
	openDesignProbeTierAttempts = 2
)

// LimitProbeResult is the outcome of an on-demand Open-Design limit probe
// (ProbeLimits). Undetermined fields are left empty/zero.
type LimitProbeResult struct {
	// Tier is the membership tier parsed from the entitlement error
	// (`membership tier "go" is not entitled ...`); empty when no disabled
	// model was available/probed or it produced no tier error.
	Tier string `json:"tier"`
	// ModelsEnabled / ModelsTotal count the full catalog
	// (GET /v1/models?all=true&include_internal=true): entries with
	// enabled==true vs all entries.
	ModelsEnabled int `json:"modelsEnabled"`
	ModelsTotal   int `json:"modelsTotal"`
	// ConcurrencyUsed/Limit/ResetsAt come from the membership concurrency
	// rejection body (`... concurrency limit exceeded: 11/10 resets
	// 2026-10-13T16:16:30Z`); zero/empty when the burst never tripped the
	// limit.
	ConcurrencyUsed     int    `json:"concurrencyUsed"`
	ConcurrencyLimit    int    `json:"concurrencyLimit"`
	ConcurrencyResetsAt string `json:"concurrencyResetsAt"`
	// ProbeRequests is how many streaming burst requests were sent;
	// OKCount/LimitedCount split the responses into 2xx / non-2xx.
	ProbeRequests int `json:"probeRequests"`
	OKCount       int `json:"okCount"`
	LimitedCount  int `json:"limitedCount"`
	// Note carries a human-readable caveat (burst never hit the limit, a
	// catalog failure, ...).
	Note string `json:"note,omitempty"`
}

// ProbeLimits performs an on-demand limit probe against the link API using
// only the runtime key:
//
//  1. It fires openDesignProbeStreams (12) concurrent tiny streaming chat
//     requests (deepseek-v4.1-flash, max_tokens 1). 2xx vs non-2xx responses
//     are counted, and any tier_limit_exceeded body yields the membership
//     concurrency counter + reset time. When every request succeeds the limit
//     was not reached (Note reports ">=12 concurrent OK").
//  2. It reads the full catalog (all=true&include_internal=true) for the
//     enabled/total model counts and tries up to two disabled models to parse
//     the membership tier from the entitlement error.
//
// It is deliberately on-demand only (admin action) — never wired to a poller.
func (c *OpenDesignClient) ProbeLimits(ctx context.Context, key string) (*LimitProbeResult, error) {
	res := &LimitProbeResult{}

	// 1) Concurrency burst.
	type probeResponse struct {
		status int
		body   []byte
		err    error
	}
	n := openDesignProbeStreams
	out := make([]probeResponse, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			status, body, err := c.probeChat(ctx, key, openDesignProbeModel, true)
			out[i] = probeResponse{status: status, body: body, err: err}
		}(i)
	}
	wg.Wait()

	res.ProbeRequests = n
	var firstErr error
	responses := 0
	authFailed := false
	for i := range out {
		r := &out[i]
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		responses++
		if r.status == http.StatusUnauthorized {
			authFailed = true
		}
		if r.status >= 200 && r.status < 300 {
			res.OKCount++
			continue
		}
		res.LimitedCount++
		if used, limit, resetsAt, ok := parseOpenDesignConcurrency(r.body); ok {
			if used > res.ConcurrencyUsed {
				res.ConcurrencyUsed = used
			}
			if limit > 0 {
				res.ConcurrencyLimit = limit
			}
			if resetsAt != "" {
				res.ConcurrencyResetsAt = resetsAt
			}
		}
	}
	if responses == 0 {
		if firstErr == nil {
			firstErr = fmt.Errorf("open-design probe: no responses")
		}
		return nil, firstErr
	}
	if authFailed {
		return nil, fmt.Errorf("open-design probe: invalid API key (HTTP 401)")
	}
	if responses < n {
		res.Note = fmt.Sprintf("%d of %d burst requests failed before a response", n-responses, n)
	}
	if res.ConcurrencyLimit == 0 {
		if res.LimitedCount == 0 {
			res.Note = appendProbeNote(res.Note,
				fmt.Sprintf(">=%d concurrent streaming OK (limit not reached)", res.OKCount))
		} else if res.ConcurrencyResetsAt == "" {
			res.Note = appendProbeNote(res.Note,
				"streaming rejections observed without a parseable membership concurrency limit")
		}
	}

	// 2) Catalog (enabled/total) + tier from one/two disabled models.
	models, err := c.probeCatalog(ctx, key)
	if err != nil {
		res.Note = appendProbeNote(res.Note, "catalog probe failed: "+err.Error())
		return res, nil
	}
	res.ModelsTotal = len(models)
	for i := range models {
		if models[i].Enabled {
			res.ModelsEnabled++
		}
	}
	attempts := 0
	for i := range models {
		m := &models[i]
		if m.Enabled {
			continue
		}
		if attempts >= openDesignProbeTierAttempts {
			break
		}
		attempts++
		status, body, err := c.probeChat(ctx, key, m.ID, false)
		if err != nil || (status >= 200 && status < 300) {
			continue
		}
		if tier, ok := parseOpenDesignTier(body); ok {
			res.Tier = tier
			break
		}
	}
	return res, nil
}

// probeChat fires one tiny chat-completion probe and returns the raw HTTP
// status + body. max_tokens is 1 so the request is as cheap as possible, and
// the body is always fully drained — a streaming request abandoned early
// would release the upstream concurrency slot before the burst overlaps.
func (c *OpenDesignClient) probeChat(ctx context.Context, key, model string, stream bool) (int, []byte, error) {
	payload := map[string]any{
		"model":      model,
		"max_tokens": 1,
		"messages":   []map[string]string{{"role": "user", "content": "1"}},
	}
	if stream {
		payload["stream"] = true
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}
	req, err := c.NewInferenceRequest(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body), key, AuthBearer)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, rb, err
	}
	return resp.StatusCode, rb, nil
}

// openDesignProbeModelEntry is one catalog entry as needed by the probe.
type openDesignProbeModelEntry struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

// probeCatalog fetches the full (all + internal) model catalog.
func (c *OpenDesignClient) probeCatalog(ctx context.Context, key string) ([]openDesignProbeModelEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL("/v1/models?all=true&include_internal=true"), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.keyFor(key))
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, ParseError(resp, body)
	}
	var list struct {
		Data []openDesignProbeModelEntry `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode open-design probe catalog: %w", err)
	}
	return list.Data, nil
}

func appendProbeNote(note, add string) string {
	if note == "" {
		return add
	}
	return note + "; " + add
}

var (
	// openDesignConcurrencyRe matches the membership concurrency rejection
	// message: "... concurrency limit exceeded: 11/10 resets
	// 2026-10-13T16:16:30Z".
	openDesignConcurrencyRe = regexp.MustCompile(`membership concurrency limit exceeded:\s*(\d+)/(\d+)\s*resets\s+([0-9A-Za-z:+\-.]+)`)
	// openDesignTierRe matches the entitlement message: `membership tier
	// "go" is not entitled ...`. The optional backslashes cover a raw JSON
	// body that was never unmarshalled.
	openDesignTierRe = regexp.MustCompile(`membership tier \\?"([^"\\]+)\\?"`)
)

// parseOpenDesignConcurrency extracts the live membership concurrency counter
// from a tier_limit_exceeded error body:
//
//	{"error":{"code":"tier_limit_exceeded","message":"[code=tier_limit_exceeded]
//	 membership concurrency limit exceeded: 11/10 resets 2026-10-13T16:16:30Z",
//	 "type":"tier_limit_exceeded"}}
func parseOpenDesignConcurrency(body []byte) (used, limit int, resetsAt string, ok bool) {
	s := string(body)
	code, msg := openDesignErrorParts(body)
	if code != "tier_limit_exceeded" && !strings.Contains(s, "tier_limit_exceeded") &&
		!strings.Contains(s, "concurrency limit exceeded") {
		return 0, 0, "", false
	}
	m := openDesignConcurrencyRe.FindStringSubmatch(msg)
	if m == nil {
		m = openDesignConcurrencyRe.FindStringSubmatch(s)
	}
	if m == nil {
		return 0, 0, "", false
	}
	used, errUsed := strconv.Atoi(m[1])
	limit, errLimit := strconv.Atoi(m[2])
	if errUsed != nil || errLimit != nil {
		return 0, 0, "", false
	}
	return used, limit, m[3], true
}

// parseOpenDesignTier extracts the membership tier from a
// tier_request_kind_not_entitled error body:
//
//	{"error":{"code":"tier_request_kind_not_entitled","message":"[code=...]
//	 membership tier \"go\" is not entitled to use this model for
//	 chat_completions: ...","type":"tier_request_kind_not_entitled"}}
func parseOpenDesignTier(body []byte) (string, bool) {
	s := string(body)
	code, msg := openDesignErrorParts(body)
	if code != "tier_request_kind_not_entitled" && !strings.Contains(s, "tier_request_kind_not_entitled") &&
		!strings.Contains(s, "membership tier") {
		return "", false
	}
	m := openDesignTierRe.FindStringSubmatch(msg)
	if m == nil {
		m = openDesignTierRe.FindStringSubmatch(s)
	}
	if m == nil || m[1] == "" {
		return "", false
	}
	return m[1], true
}

// openDesignErrorParts decodes the {error:{code,type,message}} envelope,
// tolerating absent/malformed JSON.
func openDesignErrorParts(body []byte) (code, msg string) {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return "", ""
	}
	code = env.Error.Code
	if code == "" {
		code = env.Error.Type
	}
	return code, env.Error.Message
}
