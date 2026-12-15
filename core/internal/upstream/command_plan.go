// Entitlement (plan) memory for Command Code credentials, mirroring
// codex-router's commandcode-plan.mjs (COPY_CODEX_ROUTER.md §4).
//
// The gateway has two routes:
//
//   - /provider/v1 — the documented Provider API, PLAN-GATED. Go-plan
//     accounts get 403 upgrade_required ("Your Go plan doesn't include API
//     access"); GOAT-plan accounts get 200.
//   - /alpha/generate — the CLI route, NOT plan-gated; any account that can
//     run the CLI can call it.
//
// There is no endpoint that names the plan, so the only honest signal is the
// gateway's own 403. This file probes each credential's entitlement once via
// the plan-gated route and remembers the per-key decision (keyed by a SHA-256
// fingerprint of the key — the raw key is never stored or logged) with a 6h
// re-check window, so an upgraded account is noticed the same afternoon.
//
// Design note (v1): the cache is IN-MEMORY ONLY. codex-router persists it to
// <state>/commandcode-plan.json so a restarted daemon remembers instantly; we
// deliberately do not for v1 — daemon restarts are rare and a 403 on the first
// generation is an acceptable failure (the proxy remembers it right then). The
// API is shaped so a file-backed store can be added later without touching
// callers.
package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// planRecheck is how long a remembered entitlement decision is trusted before
// the key is probed again. Matches codex-router's ROUTE_RECHECK_MS (6h).
var planRecheck = 6 * time.Hour

// commandPlanEndpoint is the plan-gated route used to probe entitlement.
// GET /provider/v1/models is the cheapest plan-gated call (no body, no model
// probe cost); a 200 means the account's plan includes Provider API access.
const commandPlanEndpoint = "/provider/v1/models"

// planEntry is one remembered entitlement decision.
type planEntry struct {
	entitled  bool
	checkedAt time.Time
}

// planCache is the concurrency-safe per-key entitlement memory. It is
// keyed by the SHA-256 fingerprint of the API key — never the key itself.
type planCache struct {
	mu   sync.Mutex
	ents map[string]planEntry
	// cats holds the plan's decoded /provider/v1/models list per fingerprint.
	cats map[string]*Catalog
}

func newPlanCache() *planCache { return &planCache{ents: map[string]planEntry{}} }

// fingerprint hashes the key so the cache never stores it. SHA-256 is
// non-invertible for the key material in use (high-entropy bearer tokens).
func keyFingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// PlanFor returns the remembered decision for a key. known=false when the key
// was never probed or the 6h re-check window lapsed — the caller re-probes.
func (pc *planCache) PlanFor(key string) (entitled, known bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	e, ok := pc.ents[keyFingerprint(key)]
	if !ok {
		return false, false
	}
	if time.Since(e.checkedAt) >= planRecheck {
		return false, false
	}
	return e.entitled, true
}

// remember stores a decision. Only a decision from an honest gateway answer
// (200 or the plan 403) is stored; transient errors never touch the cache.
func (pc *planCache) remember(key string, entitled bool) {
	pc.mu.Lock()
	pc.ents[keyFingerprint(key)] = planEntry{entitled: entitled, checkedAt: time.Now()}
	pc.mu.Unlock()
}

// rememberCatalog stores the plan's decoded model list for a key (never the
// key itself). Empty catalogs are not stored.
func (pc *planCache) rememberCatalog(key string, cat *Catalog) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.cats == nil {
		pc.cats = map[string]*Catalog{}
	}
	pc.cats[keyFingerprint(key)] = cat
}

// ProviderCatalog returns the model list the gateway reported on the last
// successful /provider/v1/models check for key, or nil when none is known.
func (c *CommandClient) ProviderCatalog(key string) *Catalog {
	if c == nil || c.plan == nil {
		return nil
	}
	c.plan.mu.Lock()
	defer c.plan.mu.Unlock()
	return c.plan.cats[keyFingerprint(key)]
}

// CheckEntitlement probes one Command Code credential against the plan-gated
// /provider/v1/models endpoint and remembers the result:
//
//   - 200 → entitled (remembered)
//   - 403 whose error is the plan-gate shape (upgrade_required / "Your Go plan
//     doesn't include API access") → NOT entitled (remembered)
//   - any other error → transient (not remembered; the caller should treat the
//     account as unknown rather than mislabel it)
//
// It returns the remembered decision and whether it is known.
func (c *CommandClient) CheckEntitlement(ctx context.Context, key string) (entitled, known bool) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+commandPlanEndpoint, nil)
	if err != nil {
		return false, false
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return false, false // transient network error: don't remember
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		// The 200 body is the plan's own model list: keep it (typed, tolerant)
		// so the account's real catalog is visible per key. A body that does
		// not decode is ignored; entitlement is still recorded.
		if cat, err := DecodeCatalog(bytes.NewReader(body), config.ProviderCommandCode, nil); err == nil && len(cat.Models) > 0 {
			c.plan.rememberCatalog(key, cat)
		}
		c.plan.remember(key, true)
		return true, true

	case resp.StatusCode == http.StatusForbidden:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		ue := ParseCommandError(resp, body)
		if !IsPlanGatedError(ue) {
			return false, false // e.g. insufficient credits: quota, not entitlement
		}
		c.plan.remember(key, false)
		return false, true

	default:
		// 401 / 5xx / anything else: transient or auth — don't remember.
		return false, false
	}
}

// Entitlement returns the remembered entitlement for a key without probing:
// (entitled, known). known=false when never probed or the re-check window
// lapsed — the caller decides whether to re-probe.
func (c *CommandClient) Entitlement(key string) (entitled, known bool) {
	if c == nil || c.plan == nil {
		return false, false
	}
	return c.plan.PlanFor(key)
}

// IsPlanGatedError reports whether a parsed Command Code error is the
// plan-gate answer ("upgrade_required" / "Your Go plan doesn't include API
// access"). The proxy calls it on /alpha/generate 403s: the gateway is
// consistent about the upgrade_required shape on both routes.
func IsPlanGatedError(e *Error) bool {
	if e == nil {
		return false
	}
	if strings.Contains(strings.ToLower(e.Message), "upgrade_required") ||
		strings.Contains(strings.ToLower(e.Type), "upgrade_required") {
		return true
	}
	lower := strings.ToLower(e.Message)
	return strings.Contains(lower, "your go plan doesn't include api access") ||
		strings.Contains(lower, "doesn't include api access") ||
		strings.Contains(lower, "plan doesn't include")
}

// RememberNotEntitled records that the gateway answered the plan-gate shape
// for this key (seen on /alpha/generate), so the UI can surface the account
// as "no API access" without waiting for the next entitlement probe.
func (c *CommandClient) RememberNotEntitled(key string) {
	if c == nil || c.plan == nil {
		return
	}
	c.plan.remember(key, false)
}

// planResetForTest shrinks the re-check window so tests can exercise the
// window lapse without sleeping for hours.
func (c *CommandClient) planResetForTest() {
	if c.plan == nil {
		return
	}
	c.plan.mu.Lock()
	defer c.plan.mu.Unlock()
	for k, e := range c.plan.ents {
		e.checkedAt = time.Time{}
		c.plan.ents[k] = e
	}
}

// planLenForTest reports how many decisions are remembered (tests).
func (c *CommandClient) planLenForTest() int {
	if c == nil || c.plan == nil {
		return 0
	}
	c.plan.mu.Lock()
	defer c.plan.mu.Unlock()
	return len(c.plan.ents)
}
