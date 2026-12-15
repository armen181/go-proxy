package proxy

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// Open-Design models validate reasoning_effort strictly and reject values
// outside their accepted set with a 400 whose message enumerates the set:
//
//	[code=invalid_request_error] reasoning effort is unsupported for
//	glm-5.3-flash; use one of low, high, max
//
// Clients speak a different vocabulary (opencode: minimal/low/medium/high/
// xhigh), so the proxy maps the two. The top tier is the well-known mismatch:
// opencode calls it "xhigh", the Open-Design backends call it "max". Values
// with no backend equivalent (medium/minimal) are dropped — the backend then
// applies its default, which still produces reasoning (verified live
// 2026-10-14: glm-5.3-flash accepts low|high|max, and also no field at all).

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
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return nil, "", false
	}
	// Chat shape: top-level reasoning_effort. Responses shape: reasoning.effort.
	holder := doc
	field := "reasoning_effort"
	if r, ok := doc["reasoning"].(map[string]any); ok {
		if _, has := r["effort"]; has {
			holder, field = r, "effort"
		}
	}
	cur, _ := holder[field].(string)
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
		delete(holder, field)
	} else {
		holder[field] = next
	}
	nb, err := json.Marshal(doc)
	if err != nil {
		return nil, "", false
	}
	return nb, action, true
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
