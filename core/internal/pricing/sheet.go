package pricing

import (
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
)

// Sheet is a model's list price on one provider, USD per 1M tokens, for a
// request of normal size outside peak hours. PeakIn and PeakOut are 0 when the
// provider charges nothing extra in peak hours.
type Sheet struct {
	In, Out, CacheRead, CacheWrite float64
	PeakIn, PeakOut                float64
}

// A Sunday is never peak; Wednesday 02:00 UTC is in every published schedule.
var (
	sheetOffPeak = time.Date(2026, 1, 4, 12, 0, 0, 0, time.UTC)
	sheetPeak    = time.Date(2026, 1, 7, 2, 0, 0, 0, time.UTC)
)

// SheetFor returns the price a request for the model is billed at (Cost): the
// provider's live or published price, else the row of table.
func SheetFor(provider config.ProviderKind, model string, table config.PriceTable) (Sheet, bool) {
	if provider == config.ProviderOpenDesign {
		p, ok := OpenDesignPrices(table)(model)
		return Sheet{In: p.In, Out: p.Out, CacheRead: p.CacheRead, CacheWrite: p.CacheWrite}, ok
	}
	pricer := Pricer{Prices: table, Peak: peak.DeepSeek()}
	rate := func(at time.Time) (Sheet, bool) {
		if lp, ok := liveFor(provider, model, 0, at); ok {
			f := lp.Factor
			if f == 0 {
				f = pricer.peakFactor(provider, model, at)
			}
			return Sheet{In: lp.Input.Price * f, Out: lp.Output.Price * f, CacheRead: lp.Input.CacheRead, CacheWrite: lp.Input.CacheWrite}, true
		}
		row, ok := table[model]
		f := pricer.peakFactor(provider, model, at)
		return Sheet{In: row.In * f, Out: row.Out * f, CacheRead: row.CacheRead, CacheWrite: row.CacheWrite}, ok
	}
	s, ok := rate(sheetOffPeak)
	if p, _ := rate(sheetPeak); p.In != s.In || p.Out != s.Out {
		s.PeakIn, s.PeakOut = p.In, p.Out
	}
	return s, ok
}
