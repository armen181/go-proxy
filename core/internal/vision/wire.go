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
	// Provider selects the preferred provider for vision reads
	// ("opencode" | "commandcode" | "" = auto across providers).
	Provider config.ProviderKind
	// VisionModel is the model id that supports images in that provider
	// (e.g. "gpt-5.6-luna", normalized bare or slug). Empty = auto cheapest.
	VisionModel string
	// Client/Command/Accounts are used for account-backed engine reads.
	Client   *upstream.Client
	Command  *upstream.CommandClient
	Accounts *accounts.Registry
	// VisionCapable reports whether a normalized bare model id can see images.
	// When nil, nothing is vision-capable (all text-only models bridged).
	VisionCapable func(bareModel string) bool
	// VisionCapableRoute, when set, takes precedence over VisionCapable and
	// receives the full route model (provider-scoped answer).
	VisionCapableRoute func(routeModel string) bool
	// Cache is the persistent evidence record cache (may be nil — reads then
	// always call the engine). Production wiring sets NewRecordCache() so an
	// image+question is read (and billed) once, not every turn (R4.1).
	Cache *RecordCache
}

// NewBridge builds a bridge from daemon wiring. The zero/disabled case (no
// engine, no reader) still strips — the safe default.
func NewBridge(o Options) *Bridge {
	b := &Bridge{
		Enabled:     o.Enabled,
		Engine:      o.Engine,
		Effort:      o.Effort,
		Provider:    string(o.Provider),
		VisionModel: o.VisionModel,
		Cache:       o.Cache,
	}
	if o.Local != nil && o.Local.BaseURL != "" {
		b.Local = &LocalVision{BaseURL: o.Local.BaseURL, Model: o.Local.Model}
	}
	b.Capability = o.VisionCapable
	b.CapabilityRoute = o.VisionCapableRoute
	if o.Accounts != nil {
		b.Reader = NewReader(o.Client, o.Command, o.Accounts)
		b.RankedVision = rankedVisionWithProvider(o.Accounts, o.VisionCapable, o.Provider, o.VisionModel)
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
//
// Provider-aware: every enabled account maps to the cheapest vision-capable
// model (from knownVisionModels filtered by capable), not to a name guess.
// A name-based override is kept only when the account name explicitly mentions
// a known vision model that is also capable — otherwise the name is ignored
// (live accounts are command.181 / akna / hovhannis, so name-guessing always
// returned "" and the bridge stripped).
func rankedVision(reg *accounts.Registry, capable func(bareModel string) bool) func() []Engine {
	return rankedVisionWithProvider(reg, capable, "", "")
}

// rankedVisionWithProvider is provider-affine: when preferredProvider != ""
// the primary bucket (that provider's enabled accounts) is exhausted before
// the secondary bucket (other providers). preferredModel, when vision-capable,
// is used for all accounts of the preferred provider.
func rankedVisionWithProvider(reg *accounts.Registry, capable func(bareModel string) bool, preferredProvider config.ProviderKind, preferredModel string) func() []Engine {
	return func() []Engine {
		if reg == nil {
			return nil
		}
		// Validate preferred model: only use it when vision-capable.
		usePreferredModel := ""
		if preferredModel != "" && preferredProvider != "" {
			// Normalize via upstream-style: strip provider prefix, check capable.
			bare := strings.TrimSpace(preferredModel)
			for _, p := range []string{"opencode-go/", "commandcode/"} {
				bare = strings.TrimPrefix(bare, p)
			}
			if capable == nil || capable(bare) {
				usePreferredModel = bare
			} else {
				// Preferred model not vision-capable: PinError surfaces this
				// via resolveEngines; here we return nil so PinError triggers.
				// Return empty to signal misconfiguration.
				return nil
			}
		}
		cheapest := cheapestVisionModel(capable)
		if cheapest == "" && usePreferredModel == "" {
			return nil
		}
		modelForAccount := func(a accounts.Account) string {
			if usePreferredModel != "" && a.Provider == preferredProvider {
				return usePreferredModel
			}
			if m := visionModelForAccount(a.Name, capable); m != "" {
				return m
			}
			if usePreferredModel != "" && a.Provider == preferredProvider {
				return usePreferredModel
			}
			if cheapest != "" {
				return cheapest
			}
			return usePreferredModel
		}
		if preferredProvider == "" {
			// Legacy: global cheapest ordering.
			var out []Engine
			for _, a := range reg.List() {
				if !a.Enabled {
					continue
				}
				model := modelForAccount(a)
				if model == "" {
					continue
				}
				out = append(out, Engine{AccountID: a.ID, Model: model, Provider: string(a.Provider)})
			}
			if len(out) <= 1 {
				return out
			}
			sort.SliceStable(out, func(i, j int) bool {
				return engineCostRank(out[i].Model) < engineCostRank(out[j].Model)
			})
			if len(out) > 3 {
				out = out[:3]
			}
			return out
		}
		// Provider-affine: two buckets.
		var primary, secondary []Engine
		for _, a := range reg.List() {
			if !a.Enabled {
				continue
			}
			model := modelForAccount(a)
			if model == "" {
				continue
			}
			e := Engine{AccountID: a.ID, Model: model, Provider: string(a.Provider)}
			if a.Provider == preferredProvider {
				primary = append(primary, e)
			} else {
				secondary = append(secondary, e)
			}
		}
		sortBucket := func(bucket []Engine) {
			if len(bucket) <= 1 {
				return
			}
			sort.SliceStable(bucket, func(i, j int) bool {
				return engineCostRank(bucket[i].Model) < engineCostRank(bucket[j].Model)
			})
		}
		sortBucket(primary)
		sortBucket(secondary)
		out := append(primary, secondary...)
		if len(out) > 3 {
			out = out[:3]
		}
		return out
	}
}

// cheapestVisionModel returns the cheapest vision-capable model from
// knownVisionModels that satisfies capable (nil means all are capable).
// The cheapest is lowest engineCostRank; ties keep knownVisionModels order.
func cheapestVisionModel(capable func(bareModel string) bool) string {
	best := ""
	bestRank := int(^uint(0) >> 1) // max int
	for _, m := range knownVisionModels {
		if capable != nil && !capable(m) {
			continue
		}
		r := engineCostRank(m)
		if r < bestRank {
			bestRank = r
			best = m
		}
	}
	return best
}

// visionModelForAccount returns a vision model hinted by the account name
// when the name explicitly mentions a known vision model that is also
// capable. Otherwise it returns "" so the caller falls back to the cheapest
// capable model (provider-aware, not name-guessing).
func visionModelForAccount(accountName string, capable func(bareModel string) bool) string {
	name := strings.ToLower(accountName)
	for _, m := range knownVisionModels {
		if strings.Contains(name, strings.ToLower(m)) {
			if capable == nil || capable(m) {
				return m
			}
		}
	}
	return ""
}

// knownVisionModels is the set of vision-capable models the auto-resolver
// recognizes. Kept in sync with the capability map in command_goat.go.
// Bare ids (no vendor prefix) so they match both providers after
// NormalizeModelName (e.g. "glm-5.3" ≡ "zai/glm-5.3").
var knownVisionModels = []string{
	"gpt-5.6-luna",
	"gemini-3.7-flash",
	"qwen3.7-flash",
	"qwen3.8-max",
	"glm-5.3",
	"mimo-v2.5",
	"mimo-v2.5-pro",
}

// RankedVisionFor is exported for live admin PUT rebuild.
func RankedVisionFor(reg *accounts.Registry, capable func(string) bool, preferredProvider config.ProviderKind, preferredModel string) func() []Engine {
	return rankedVisionWithProvider(reg, capable, preferredProvider, preferredModel)
}

// engineCostRank scores a model id: the cheap-tier hint regex ranks first
// (transcription is mechanical — a small tier suffices). Lower is cheaper.
func engineCostRank(model string) int {
	if cheapHint.MatchString(strings.ToLower(model)) {
		return 0
	}
	return 1
}
