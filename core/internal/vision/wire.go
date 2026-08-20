package vision

import (
	"regexp"
	"sort"
	"strings"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// cheapHint matches cheap-tier model ids (transcription is mechanical — a
// small tier suffices), mirroring codex-router's CHEAP_ENGINE_HINTS.
var cheapHint = regexp.MustCompile(`flash|haiku|mini|lite|small|turbo`)

// Options wires the bridge to the rest of the daemon.
type Options struct {
	// Enabled mirrors the operator's setting (from config).
	Enabled bool
	// Engine is the operator's pinned engine (account id or model id).
	Engine string
	// Effort is the operator's reasoning-effort choice.
	Effort string
	// Local is the operator's local endpoint (optional).
	Local *config.LocalVision
	// Client/Command/Accounts are used for account-backed engine reads.
	Client   *upstream.Client
	Command  *upstream.CommandClient
	Accounts *accounts.Registry
	// VisionCapable reports whether a normalized bare model id can see images.
	// When nil, nothing is vision-capable (all text-only models bridged).
	VisionCapable func(bareModel string) bool
	// Cache is the persistent evidence record cache (may be nil — reads then
	// always call the engine). Production wiring sets NewRecordCache() so an
	// image+question is read (and billed) once, not every turn (R4.1).
	Cache *RecordCache
}

// NewBridge builds a bridge from daemon wiring. The zero/disabled case (no
// engine, no reader) still strips — the safe default.
func NewBridge(o Options) *Bridge {
	b := &Bridge{
		Enabled: o.Enabled,
		Engine:  o.Engine,
		Effort:  o.Effort,
		Cache:   o.Cache,
	}
	if o.Local != nil && o.Local.BaseURL != "" {
		b.Local = &LocalVision{BaseURL: o.Local.BaseURL, Model: o.Local.Model}
	}
	b.Capability = o.VisionCapable
	if o.Accounts != nil {
		b.Reader = NewReader(o.Client, o.Command, o.Accounts)
		b.RankedVision = rankedVision(o.Accounts, o.VisionCapable)
		// Backward-compatible single-engine form of RankedVision.
		b.CheapestVision = func() (string, string) {
			if chain := b.RankedVision(); len(chain) > 0 {
				return chain[0].AccountID, chain[0].Model
			}
			return "", ""
		}
	}
	return b
}

// rankedVision returns the ranked chain of vision-capable enabled accounts
// (cheapest first, up to 3). Ranking uses the cheap-tier hint regex on the
// model id, mirroring codex-router's engineCostRank; ties keep the registry
// order (stable sort).
func rankedVision(reg *accounts.Registry, capable func(bareModel string) bool) func() []Engine {
	return func() []Engine {
		if reg == nil {
			return nil
		}
		var out []Engine
		for _, a := range reg.List() {
			if !a.Enabled {
				continue
			}
			model := visionModelForAccount(a.Name)
			if model == "" {
				continue
			}
			if capable != nil && !capable(model) {
				continue
			}
			out = append(out, Engine{AccountID: a.ID, Model: model})
		}
		if len(out) <= 1 {
			return out
		}
		// Stable sort by cost rank (cheap hint first); ties keep registry
		// order. The slice is fresh (built above), so sorting it is safe.
		sort.SliceStable(out, func(i, j int) bool {
			return engineCostRank(out[i].Model) < engineCostRank(out[j].Model)
		})
		if len(out) > 3 {
			out = out[:3]
		}
		return out
	}
}

// visionModelForAccount guesses a vision model for an account. Accounts don't
// carry a model binding, so this is best-effort: it checks whether the
// account name mentions a known vision model id, else falls back to the
// documented default vision model. Returns "" when nothing matches — the
// auto path then finds nothing and the bridge strips (honest, never guesses).
func visionModelForAccount(accountName string) string {
	name := strings.ToLower(accountName)
	for _, m := range knownVisionModels {
		if strings.Contains(name, strings.ToLower(m)) {
			return m
		}
	}
	// No account-name signal: no reliable model → "" (strip).
	return ""
}

// knownVisionModels is the set of vision-capable models the auto-resolver
// recognizes. Kept in sync with the capability map in command_goat.go.
var knownVisionModels = []string{"gpt-5.6-luna"}

// engineCostRank scores a model id: the cheap-tier hint regex ranks first
// (transcription is mechanical — a small tier suffices). Lower is cheaper.
func engineCostRank(model string) int {
	if cheapHint.MatchString(strings.ToLower(model)) {
		return 0
	}
	return 1
}
