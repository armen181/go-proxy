package pricing

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// The price shown for a model is the price a request is billed at: the live
// catalog first, then the table, never another provider's sheet.
func TestSheetFor(t *testing.T) {
	t.Cleanup(func() { SetLiveCatalog(config.ProviderOpenCode, nil); SetLiveCatalog(config.ProviderCommandCode, nil) })
	SetLiveCatalog(config.ProviderOpenCode, func(model string, contextTokens int, at time.Time) (LivePrice, bool) {
		p := LivePrice{Input: LiveRate{Price: 1, CacheRead: 0.1, CacheWrite: 1.5}, Output: LiveRate{Price: 4}, Factor: 1}
		if contextTokens > 1000 {
			p.Input.Price = 99
		}
		if at.Weekday() != time.Sunday && at.Hour() == 2 {
			p.Factor = 3
		}
		return p, model == "glm-5.2"
	})
	SetLiveCatalog(config.ProviderCommandCode, func(model string, _ int, _ time.Time) (LivePrice, bool) {
		return LivePrice{Input: LiveRate{Price: 0.15}, Output: LiveRate{Price: 0.6}}, model == "deepseek/deepseek-v4-flash"
	})
	table := Table(nil)
	for _, tc := range []struct {
		provider config.ProviderKind
		model    string
		want     Sheet
		ok       bool
	}{
		{config.ProviderOpenCode, "glm-5.2", Sheet{In: 1, Out: 4, CacheRead: 0.1, CacheWrite: 1.5, PeakIn: 3, PeakOut: 12}, true},
		{config.ProviderOpenCode, "glm-5.1", Sheet{In: 1.4, Out: 4.4, CacheRead: 0.26}, true}, // not in the live list: the table
		{config.ProviderOpenCode, "nobody-knows", Sheet{}, false},
		{config.ProviderCommandCode, "deepseek/deepseek-v4-flash", Sheet{In: 0.15, Out: 0.6, PeakIn: 0.3, PeakOut: 1.2}, true},
		{config.ProviderOpenDesign, "deepseek-v4-pro", Sheet{In: 0.66, Out: 1.98, CacheRead: 0.022}, true},
	} {
		got, ok := SheetFor(tc.provider, tc.model, table)
		if ok != tc.ok || (tc.provider != config.ProviderOpenDesign && got != tc.want) {
			t.Errorf("%s on %s = %+v, %v; want %+v, %v", tc.model, tc.provider, got, ok, tc.want, tc.ok)
		}
		if tc.provider == config.ProviderOpenDesign && (got.In == 0 || got.PeakIn != 0) {
			t.Errorf("Open-Design has no peak price: %+v", got)
		}
	}
}
