package vision

import (
	"regexp"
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
}

// NewBridge builds a bridge from daemon wiring. The zero/disabled case (no
// engine, no reader) still strips — the safe default.
func NewBridge(o Options) *Bridge {
	b := &Bridge{
		Enabled: o.Enabled,
		Engine:  o.Engine,
		Effort:  o.Effort,
	}
	if o.Local != nil && o.Local.BaseURL != "" {
		b.Local = &LocalVision{BaseURL: o.Local.BaseURL, Model: o.Local.Model}
	}
	b.Capability = o.VisionCapable
	if o.Accounts != nil {
		b.Reader = NewReader(o.Client, o.Command, o.Accounts)
		b.CheapestVision = cheapestVision(o.Accounts, o.VisionCapable)
	}
	return b
}

// cheapestVision returns the account id + model of the cheapest vision-capable
// enabled account ("" when none). Ranking uses the cheap-tier hint regex on
// the model id, mirroring codex-router's engineCostRank.
func cheapestVision(reg *accounts.Registry, capable func(bareModel string) bool) func() (string, string) {
	return func() (string, string) {
		if reg == nil {
			return "", ""
		}
		bestID, bestModel, bestScore := "", "", 999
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
			score := engineCostRank(model)
			if score < bestScore {
				bestID, bestModel, bestScore = a.ID, model, score
			}
		}
		return bestID, bestModel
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
