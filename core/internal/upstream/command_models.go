package upstream

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/pricing"
)

// commandCatalogTTL is how long a read of the account's model list is good.
const commandCatalogTTL = 4 * time.Hour

// CommandCatalogEntry is one model an account can use on Command Code: the
// gateway's id from the account's own list, and prices and allowance from the
// published plan table.
type CommandCatalogEntry struct {
	Slug       string  `json:"slug"`
	Name       string  `json:"name"`
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite,omitempty"`
	// Monthly is the USD allowance for this model per month on the GOAT plan.
	Monthly float64 `json:"monthly,omitempty"`
	// PeakInput/PeakOutput are the DeepSeek peak-hour rates (0 = none).
	PeakInput  float64 `json:"peakInput,omitempty"`
	PeakOutput float64 `json:"peakOutput,omitempty"`
	// Free costs nothing; Unpriced has no published price (the prices are 0
	// in both cases).
	Free     bool `json:"free,omitempty"`
	Unpriced bool `json:"unpriced,omitempty"`
	// Vision is true when the model accepts image input.
	Vision bool `json:"vision,omitempty"`
	// ContextWindow is the upstream context window in tokens (0 = unknown).
	ContextWindow int `json:"contextWindow,omitempty"`
	// MaxOutput is the default max_tokens this proxy sends when the caller
	// omits one (the gateway has no default of its own).
	MaxOutput int `json:"maxOutput,omitempty"`
}

// commandList is what the client offers at one moment.
type commandList struct {
	entries []CommandCatalogEntry
	slugs   map[string]string // normalized name -> gateway id
}

// builtinCommandList is used until an account's list has been read: the plan's
// models whose gateway id is known.
var builtinCommandList = func() *commandList {
	l := &commandList{slugs: map[string]string{}}
	for _, m := range goatCatalog {
		if m.NoID || m.Decision {
			continue
		}
		l.slugs[NormalizeModelName(m.Slug)] = m.Slug
		if !m.Gone {
			l.entries = append(l.entries, commandEntryOf(m.Slug, m, true))
		}
	}
	return l
}()

func commandEntryOf(slug string, m goatModel, known bool) CommandCatalogEntry {
	return CommandCatalogEntry{
		Slug: slug, Name: m.Name, Input: m.Input, Output: m.Output,
		CacheRead: m.CacheRead, CacheWrite: m.CacheWrite, Monthly: m.Monthly,
		PeakInput: m.PeakInput, PeakOutput: m.PeakOutput,
		Free: m.Free, Unpriced: !known, Vision: catalogVision(slug),
		ContextWindow: m.Context, MaxOutput: defaultMaxOutputTokens,
	}
}

// liveCommandList joins an account's list with the plan table.
func liveCommandList(cat *Catalog) *commandList {
	l := &commandList{slugs: map[string]string{}}
	for key, slug := range builtinCommandList.slugs {
		l.slugs[key] = slug // for a request that names a model the list lacks
	}
	for _, m := range cat.Models {
		if m.Type != "chat" || factsOfModel(m, "").Unsupported {
			continue
		}
		key := NormalizeModelName(m.ID)
		row, known := goatByName[key]
		if row.Decision {
			continue
		}
		e := commandEntryOf(m.ID, row, known)
		e.Name = cmp.Or(row.Name, m.Name, m.ID[strings.LastIndex(m.ID, "/")+1:])
		e.ContextWindow = cmp.Or(m.Limit.Context, row.Context)
		e.MaxOutput = cmp.Or(m.Limit.Output, e.MaxOutput)
		e.Vision = e.Vision || m.Vision
		l.entries = append(l.entries, e)
		l.slugs[key] = m.ID
	}
	return l
}

func (c *CommandClient) list() *commandList {
	if l := c.models.Load(); l != nil {
		return l
	}
	return builtinCommandList
}

// SetCatalogDir keeps the account's model list under dir/catalog, loads the
// kept copy, and makes the list and the plan's prices known to the rest of
// GoProxy. Call once at startup, before first use.
func (c *CommandClient) SetCatalogDir(dir string) {
	config.SetBuiltinFacts(config.ProviderCommandCode, CommandBuiltinFacts())
	pricing.SetLiveCatalog(config.ProviderCommandCode, CommandPrices())
	path := filepath.Join(dir, "catalog", string(config.ProviderCommandCode)+".json")
	c.catalog = NewCatalogStore(config.ProviderCommandCode, commandCatalogTTL, path, func(cat *Catalog) {
		c.models.Store(liveCommandList(cat))
		config.SetLiveFacts(config.ProviderCommandCode, FactsFromCatalog(cat))
		config.SetModelNames(config.ProviderCommandCode, modelNames(cat))
	})
}

// CommandCatalog returns the models Command Code offers.
func (c *CommandClient) CommandCatalog() []CommandCatalogEntry {
	return append([]CommandCatalogEntry(nil), c.list().entries...)
}

// CatalogFresh reports whether the list was read from the account recently.
func (c *CommandClient) CatalogFresh() bool {
	_, fresh := c.catalog.Peek()
	return fresh
}

// CatalogDue reports whether the list should be read again now: it is not
// fresh, and the last failure is long enough ago.
func (c *CommandClient) CatalogDue() bool { return c.catalog.due() }

// MapModelToSlug maps a model id ("deepseek-v4-flash") to the gateway's id for
// it ("deepseek/deepseek-v4-flash"). An unknown model is returned unchanged.
func (c *CommandClient) MapModelToSlug(model string) string {
	slugs := c.list().slugs
	for _, name := range []string{model, config.PlainModelName(model)} { // a dated build: the plain id is what there is
		if slug, ok := slugs[NormalizeModelName(name)]; ok {
			return slug
		}
	}
	return model
}

// RefreshCatalog reads the model list, which costs nothing, with the first of
// the keys that may. On an error the last list stays.
func (c *CommandClient) RefreshCatalog(ctx context.Context, keys []string) error {
	_, err := c.catalog.Refresh(ctx, func(ctx context.Context) ([]byte, error) {
		err := errors.New("no enabled Command Code account")
		for _, key := range keys {
			var body []byte
			if body, err = c.fetchModels(ctx, key); err == nil {
				return body, nil
			}
		}
		return nil, err
	})
	return err
}

// ModelsForce reads the model list with one key.
func (c *CommandClient) ModelsForce(ctx context.Context, key string) ([]Model, error) {
	if err := c.RefreshCatalog(ctx, []string{key}); err != nil {
		return nil, err
	}
	cat, _ := c.catalog.Peek()
	return modelsFromCatalog(cat), nil
}

func (c *CommandClient) fetchModels(ctx context.Context, key string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+commandPlanEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the model list answered HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// keepCatalog takes a list that another request already read.
func (c *CommandClient) keepCatalog(ctx context.Context, body []byte) {
	if cat, err := DecodeCatalog(bytes.NewReader(body), config.ProviderCommandCode, nil); err != nil || len(cat.Models) == 0 {
		return
	}
	_, _ = c.catalog.Refresh(ctx, func(context.Context) ([]byte, error) { return body, nil })
}

// commandPingModels are cheap models of the plan, asked in this order.
var commandPingModels = []string{"deepseek/deepseek-v4-flash", "z-ai/glm-5.3-flash"}

// Ping sends the smallest possible request to see that a key can be used.
func (c *CommandClient) Ping(ctx context.Context, key string) error {
	var err error
	for _, slug := range commandPingModels {
		if err = c.ping(ctx, key, slug); err == nil {
			return nil
		}
	}
	return err
}

func (c *CommandClient) ping(ctx context.Context, key, slug string) error {
	req, err := c.NewGenerateRequest(ctx, fmt.Appendf(nil,
		`{"model":%q,"messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":true}`, slug), key)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return ParseCommandError(resp, body)
	}
	// An error can also come inside a 200 stream: only a finish counts.
	conv := &CommandStreamConverter{}
	_, _ = ScanLines(resp.Body, func(line string) bool {
		conv.FeedLine(line)
		return conv.Finished()
	})
	if !conv.Finished() {
		return errors.New("command code: the test request got no complete answer")
	}
	return nil
}
