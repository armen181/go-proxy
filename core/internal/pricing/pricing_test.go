package pricing

import (
	"math"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/store"
)

// Tuesday 2026-12-15: 07:00 UTC is DeepSeek peak, 12:00 UTC is off-peak.
var (
	peakTime    = time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC)
	offPeakTime = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	// 1M input of which 800K cached, 100K output.
	tok = store.Tokens{Input: 1_000_000, Cached: 800_000, Output: 100_000}
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func pricer() Pricer { return Pricer{Prices: config.DefaultPriceTable(), Peak: peak.DeepSeek()} }

// Calibrated on 2026-12-15 against three Open-Design Go windows: used
// credits = GoProxy's list price × 10,000 (±3%), so V4.1 Flash is charged at
// its list price (no 0.5× in effect for these accounts).
func TestV41FlashOnOpenDesignIsChargedAtListPrice(t *testing.T) {
	list, charged, known := pricer().Cost(config.ProviderOpenDesign, "deepseek-v4.1-flash", tok, offPeakTime)
	// fresh 200K × $0.15 + cached 800K × $0.003 + output 100K × $0.60 per 1M
	if !known || !near(list, 0.0924) || !near(charged, 0.0924) {
		t.Fatalf("list %v charged %v known %v; want 0.0924 / 0.0924", list, charged, known)
	}
	if got := Credits(config.ProviderOpenDesign, 0.0924); !near(got, 924) {
		t.Fatalf("credits = %v, want 924 (10,000 per list dollar)", got)
	}
}

func TestPeakHoursDoubleDeepSeekOnOpenCode(t *testing.T) {
	list, charged, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4.1-flash", tok, peakTime)
	// fresh 200K × $0.30 + cached 800K × $0.003 + output 100K × $1.20
	if !near(list, 0.1824) || !near(charged, 0.1824) {
		t.Fatalf("peak list %v charged %v; want 0.1824", list, charged)
	}
	off, _, _ := pricer().Cost(config.ProviderOpenCode, "deepseek-v4.1-flash", tok, offPeakTime)
	if !near(off, 0.0924) {
		t.Fatalf("off-peak list %v; want 0.0924", off)
	}
}

func TestOpenDesignHasNoPeakDoubling(t *testing.T) {
	list, _, _ := pricer().Cost(config.ProviderOpenDesign, "deepseek-v4.1-flash", tok, peakTime)
	if !near(list, 0.0924) {
		t.Fatalf("open-design list at peak %v; want the off-peak 0.0924", list)
	}
}

func TestUnknownModelIsNotGuessed(t *testing.T) {
	list, charged, known := pricer().Cost(config.ProviderOpenCode, "some-new-model", tok, offPeakTime)
	if known || list != 0 || charged != 0 {
		t.Fatalf("unknown model priced: %v / %v / %v", list, charged, known)
	}
}

func TestOpenDesignMultipliers(t *testing.T) {
	for model, want := range map[string]float64{
		"deepseek-v4.1-flash-1214": 1, "deepseek-v4.1-flash": 1, "deepseek-v4-flash": 1, "deepseek-v4-pro": 1,
	} {
		if got := Multiplier(config.ProviderOpenDesign, model); got != want {
			t.Errorf("multiplier(%s) = %v, want %v", model, got, want)
		}
	}
	if got := Multiplier(config.ProviderOpenCode, "deepseek-v4.1-flash"); got != 1 {
		t.Errorf("opencode multiplier = %v, want 1", got)
	}
}
