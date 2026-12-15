// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package upstream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// ConvertOpenAIRequest converts a chat.completions request body into the
// gateway envelope (marshaled JSON). It returns the gateway body bytes and
// the stable thread id (for the x-session-id header).
func ConvertOpenAIRequest(body []byte) ([]byte, string, error) {
	out, threadID, _, err := ConvertOpenAIRequestMapped(body)
	return out, threadID, err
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

// decodeModelList decodes an OpenAI-style {"data": [...]} envelope one entry
// at a time. Entries that are not objects, have no id, or repeat an id are
// skipped and counted; only a missing data array is an error. It logs one
// summary line with the decoded and skipped counts (never bodies).
func decodeModelList(r io.Reader, logf func(string, ...any)) ([]Model, int, error) {
	var env struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(r).Decode(&env); err != nil {
		return nil, 0, fmt.Errorf("decode models: %w", err)
	}
	if env.Data == nil {
		return nil, 0, errors.New("decode models: no data array")
	}
	seen := make(map[string]bool, len(env.Data))
	models := make([]Model, 0, len(env.Data))
	skipped := 0
	for _, item := range env.Data {
		var m Model
		if err := json.Unmarshal(item, &m); err != nil || m.ID == "" || seen[m.ID] {
			skipped++
			continue
		}
		seen[m.ID] = true
		models = append(models, m)
	}
	if logf != nil {
		logf("upstream: models decoded=%d skipped=%d", len(models), skipped)
	}
	return models, skipped, nil
}
