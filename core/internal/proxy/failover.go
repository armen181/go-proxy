package proxy

import (
	"net/http"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// attemptVerdict is the classification of one failed upstream attempt. Its
// flags are independent: one error can be several things at once (an
// Open-Design plan gate that also says "quota exhausted" is both). The
// failover loop reads them in a fixed order, so a flag that is set but
// not acted on (for example PlanGatedOD with no further candidate) falls
// through to the next check exactly as before.
type attemptVerdict struct {
	// PlanGatedOD: the Open-Design per-model plan gate. Fails over without
	// benching the account (Task 18).
	PlanGatedOD bool
	// Limit: the account is out of quota or rate-limited (benched).
	Limit upstream.LimitKind
	// ModelNotFound: this provider does not carry the model. A fallback
	// provider answering this is skipped without a bench.
	ModelNotFound bool
	// Auth: the upstream rejected the account key (401 / AuthError).
	Auth bool
	// CommandPlanGated: the Command Code gateway's plan-gate answer.
	CommandPlanGated bool
	// ServerError: any 5xx status (the generic retry budget applies).
	ServerError bool
}

// classifyAttempt parses a pre-stream error response for the provider that
// served it and classifies it. It is pure: it has no side effects. The
// caller still owns the side effects (the Command Code entitlement memory,
// benching, invalidation, events).
func classifyAttempt(kind config.ProviderKind, resp *http.Response, errBody []byte) (attemptVerdict, *upstream.Error) {
	var uerr *upstream.Error
	switch kind {
	case config.ProviderCommandCode:
		uerr = upstream.ParseCommandError(resp, errBody)
	case config.ProviderOpenDesign:
		uerr = upstream.ParseOpenDesignError(resp, errBody)
	default:
		uerr = upstream.ParseError(resp, errBody)
	}
	v := attemptVerdict{
		PlanGatedOD:   kind == config.ProviderOpenDesign && uerr.Cause == "plan_gated",
		Limit:         upstream.ClassifyLimit(uerr),
		ModelNotFound: upstream.IsModelNotFound(uerr),
		Auth:          uerr.IsAuthError(),
		ServerError:   resp.StatusCode >= http.StatusInternalServerError,
	}
	if kind == config.ProviderCommandCode {
		v.CommandPlanGated = upstream.IsPlanGatedError(uerr)
	}
	return v, uerr
}
