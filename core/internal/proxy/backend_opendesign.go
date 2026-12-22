package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// openDesignModelUpgrades maps a model id clients send onto the Open-Design
// build that should serve it. Open-Design publishes dated refreshes under
// their own id (deepseek-v4.1-flash-1214, 2026-12-14) and leaves the plain id
// on the previous build; clients keep the plain id and get the new build.
// Open-Design only: on OpenCode Go the plain id already serves the 1214 build.
var openDesignModelUpgrades = map[string]string{
	"deepseek-v4.1-flash": "deepseek-v4.1-flash-1214",
}

// openDesignRequest builds the outbound request for an open-design account:
// the Open-Design client resolves the provider base URL and always presents
// the account token as `Authorization: Bearer` (the API is OpenAI-compatible;
// there is no x-api-key variant). The account key wins over the client's
// configured default token.
func (s *Server) openDesignRequest(ctx context.Context, acct *accounts.Account, body []byte, path, method string) (*http.Request, error) {
	if s.opts.OpenDesign == nil {
		return nil, fmt.Errorf("open-design provider not configured")
	}
	req, err := s.opts.OpenDesign.NewInferenceRequest(ctx, method, path, bytes.NewReader(body), acct.Key, upstream.AuthBearer)
	if err != nil {
		return nil, err
	}
	copyForwardHeaders(req.Header, s.lastIncomingHeaders(ctx, path))
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// openDesignEffortAliases maps client effort names onto the Open-Design
// backend's name for the same tier.
var openDesignEffortAliases = map[string]string{
	"xhigh": "max",
	"ultra": "max",
}

// openDesignReasoningEfforts is the known accepted effort set per bare model
// for the Open-Design AMR link API. Probed live 2026-10-14; rerun with a tiny
// max_tokens request when a model starts rejecting a listed value. Models
// absent from this table rely on the reactive repair only.
var openDesignReasoningEfforts = map[string][]string{
	"glm-5.3-flash": {"low", "high", "max"},
}

// openDesignEffortRejectionRe matches the backend's reasoning-effort
// rejection and captures the accepted list ("use one of low, high, max").
var openDesignEffortRejectionRe = regexp.MustCompile(
	`(?i)reasoning effort is unsupported[^;]*;\s*use one of ([a-z0-9]+(?:,\s*[a-z0-9]+)*)`)

// parseOpenDesignAllowedEfforts extracts the accepted effort values from a
// reasoning-effort rejection body (the backend's own enumeration). Reports
// false when the body is not such a rejection.
func parseOpenDesignAllowedEfforts(errBody []byte) ([]string, bool) {
	m := openDesignEffortRejectionRe.FindSubmatch(errBody)
	if m == nil {
		return nil, false
	}
	parts := strings.Split(string(m[1]), ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// repairReasoningEffort rewrites the request's reasoning_effort against the
// accepted set: an alias when the client's value has a backend name
// (xhigh → max), otherwise the field is removed. Reports false when the body
// carries no effort or already carries an accepted value (nothing to repair).
func repairReasoningEffort(body []byte, allowed []string) ([]byte, string, bool) {
	env, err := parseEnvelope(body)
	if err != nil {
		return nil, "", false
	}
	// Chat shape: top-level reasoning_effort. Responses shape: reasoning.effort,
	// edited inside its own envelope so only the effort value changes.
	holder, field := env, "reasoning_effort"
	var outer *reqEnvelope
	if raw, ok := env.fields["reasoning"]; ok {
		if r, err := parseEnvelope(raw); err == nil {
			if _, has := r.fields["effort"]; has {
				outer, holder, field = env, r, "effort"
			}
		}
	}
	var cur string
	if raw, ok := holder.fields[field]; !ok || json.Unmarshal(raw, &cur) != nil {
		return nil, "", false
	}
	cur = strings.ToLower(strings.TrimSpace(cur))
	if cur == "" {
		return nil, "", false
	}
	if slices.Contains(allowed, cur) {
		return nil, "", false
	}
	var next, action string
	if alias := openDesignEffortAliases[cur]; alias != "" && slices.Contains(allowed, alias) {
		next, action = alias, "aliased effort "+cur+"->"+alias
	} else {
		action = "dropped unsupported effort " + cur
	}
	if next == "" {
		holder.Delete(field)
	} else if holder.Set(field, next) != nil {
		return nil, "", false
	}
	if outer != nil {
		if outer.Set("reasoning", json.RawMessage(holder.Bytes())) != nil {
			return nil, "", false
		}
		return outer.Bytes(), action, true
	}
	return holder.Bytes(), action, true
}

// repairOpenDesignReasoningEffort is the reactive path: parse the accepted set
// from the backend's rejection and repair the body against it.
func repairOpenDesignReasoningEffort(body, errBody []byte) ([]byte, string, bool) {
	allowed, ok := parseOpenDesignAllowedEfforts(errBody)
	if !ok {
		return nil, "", false
	}
	return repairReasoningEffort(body, allowed)
}

// normalizeOpenDesignReasoningEffort is the proactive path for models whose
// accepted set is already known: rewrite the effort before forwarding so the
// request does not eat a failed round-trip first. Returns the original body
// and an empty action when nothing needed rewriting.
func normalizeOpenDesignReasoningEffort(model string, body []byte) ([]byte, string) {
	key := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(key, "/"); i >= 0 {
		key = key[i+1:]
	}
	allowed := openDesignReasoningEfforts[key]
	if len(allowed) == 0 {
		return body, ""
	}
	nb, action, ok := repairReasoningEffort(body, allowed)
	if !ok {
		return body, ""
	}
	return nb, action
}

// openDesignBackend is the Open-Design coding plan (OpenAI-compatible plane).
type openDesignBackend struct{}

func (openDesignBackend) Kind() config.ProviderKind { return config.ProviderOpenDesign }

func (openDesignBackend) Prefix() string { return "open-design/" }

func (openDesignBackend) Classify(resp *http.Response, errBody []byte) *upstream.Error {
	return upstream.ParseOpenDesignError(resp, errBody)
}

func (openDesignBackend) PlanGate(uerr *upstream.Error) planGate {
	if uerr.Cause == "plan_gated" {
		return gateOpenDesignModel
	}
	return gateNone
}

func (openDesignBackend) Repair(body, errBody []byte) ([]byte, string, bool) {
	return repairOpenDesignReasoningEffort(body, errBody)
}

func (openDesignBackend) Normalize(model string, body []byte) ([]byte, string) {
	return normalizeOpenDesignReasoningEffort(model, body)
}

// WireBody strips a vendor prefix and applies the Open-Design model upgrade
// in one envelope parse (the upgrade used to be a second parse per try).
func (openDesignBackend) WireBody(body []byte) []byte { return prepareOpenDesignBody(body) }

func prepareOpenDesignBody(body []byte) []byte {
	env, err := parseEnvelope(body)
	if err != nil {
		return body
	}
	m := env.Model
	changed := false
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
		if env.Set("model", m) != nil {
			return body
		}
		changed = true
	}
	if to, ok := openDesignModelUpgrades[m]; ok {
		if env.Set("model", to) != nil {
			return body
		}
		changed = true
	}
	if !changed {
		return body
	}
	return env.Bytes()
}

func (openDesignBackend) StyleFor(_ string, style upstream.AuthStyle) upstream.AuthStyle {
	return style
}

func (openDesignBackend) Accepts(string, bool) bool { return true }

func (openDesignBackend) GatewayReply() bool { return false }

func (openDesignBackend) NewRequest(s *Server, ctx context.Context, acct *accounts.Account, body []byte, path, method string, _ upstream.AuthStyle) (*http.Request, error) {
	return s.openDesignRequest(ctx, acct, body, path, method)
}
