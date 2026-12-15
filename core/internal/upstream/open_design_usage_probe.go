package upstream

import (
	"context"
	"errors"
	"net/url"
	"time"
)

// ProbeUsage (SPIKE) fetches Open-Design's raw billing usage for [from, to)
// with the control key: the per-request usage records, the usage summary,
// the coding-plan usage and the preflight, exactly as the control plane
// returns them. Used to learn the undocumented shapes before building on them.
func (c *OpenDesignControlClient) ProbeUsage(ctx context.Context, controlKey string, from, to time.Time) (map[string]any, error) {
	key := c.keyFor(controlKey)
	if key == "" {
		return nil, errors.New("no control key configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	ws, err := c.readWorkspace(ctx, key)
	if err != nil {
		return nil, errors.New("workspace: " + redactControlError(err))
	}
	base := "/api/v1/workspaces/" + url.PathEscape(ws) + "/billing/"
	window := url.Values{"from": {from.UTC().Format(time.RFC3339)}, "to": {to.UTC().Format(time.RFC3339)}}
	records := url.Values{"from": window["from"], "to": window["to"], "limit": {"100"}, "sortDir": {"desc"}}
	out := map[string]any{"workspaceId": ws, "from": from.UTC(), "to": to.UTC()}
	for _, p := range []struct{ name, path string }{
		{"usage", base + "usage?" + records.Encode()},
		{"usageSummary", base + "usage/summary?" + window.Encode()},
		{"codingPlanUsage", base + "coding-plan-usage"},
		{"preflight", base + "preflight"},
	} {
		body, err := c.getJSON(ctx, c.apiURL(p.path), key)
		if err != nil {
			out[p.name+"Error"] = redactControlError(err)
			continue
		}
		out[p.name] = body
	}
	return out, nil
}
