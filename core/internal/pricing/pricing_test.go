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

// The Coding Plan table covers every Open-Design model the Go plan includes;
// ids match by normalized name (vendor prefix, case, dots and dashes ignored).
func TestOpenDesignPlanTable(t *testing.T) {
	cases := []struct {
		id      string
		mult    float64
		inPlan  bool
		display string
	}{
		{"deepseek-v4.1-flash-1214", 1, true, "DeepSeek V4.1 Flash"},
		{"deepseek-v4.1-flash", 1, true, "DeepSeek V4.1 Flash"},
		{"DeepSeek V4.1 Flash Eco", 0.27, true, "DeepSeek V4.1 Flash Eco"},
		{"open-design/deepseek-v4-flash", 1, true, "DeepSeek V4 Flash"},
		{"deepseek-v4-flash-vision-exp", 1, true, "DeepSeek V4 Flash Vision Exp"},
		{"deepseek-v4-pro", 1, true, "DeepSeek V4 Pro"},
		{"claude-haiku-5.5", 4, true, "Claude Haiku 5.5"},
		{"gpt-6-luna", 4, true, "GPT-6 Luna"},
		{"mimo-v2.6-flash", 4, true, "MiMo V2.6 Flash"},
		{"mimo-v2.6-pro", 4, true, "MiMo V2.6 Pro"},
		{"minimax-m4", 1, true, "MiniMax M4"},
		{"minimax-m3.1-flash", 1, true, "MiniMax M3.1 Flash"},
		{"hunyuan-4-flash", 1, true, "Hunyuan 4 Flash"},
		{"hy4-preview", 1, true, "Hy4 Preview"},
		{"glm-5.3-flash", 1, true, "GLM-5.3 Flash"},
		{"kimi-k2.7-code", 1, true, "Kimi K2.7 Code"},
		{"some-unlisted-model", 1, false, ""},
	}
	for _, c := range cases {
		if got := Multiplier(config.ProviderOpenDesign, c.id); got != c.mult {
			t.Errorf("Multiplier(%s) = %v, want %v", c.id, got, c.mult)
		}
		if got := InOpenDesignPlan(c.id); got != c.inPlan {
			t.Errorf("InOpenDesignPlan(%s) = %v, want %v", c.id, got, c.inPlan)
		}
		if got := OpenDesignDisplayName(c.id); c.inPlan && got != c.display {
			t.Errorf("OpenDesignDisplayName(%s) = %q, want %q", c.id, got, c.display)
		}
	}
	if pub, ok := OpenDesignPublishedMultiplier("deepseek-v4.1-flash"); !ok || pub != 0.5 {
		t.Errorf("published multiplier = %v/%v, want 0.5 (calibrated to 1)", pub, ok)
	}
	if _, ok := OpenDesignPublishedMultiplier("deepseek-v4-pro"); ok {
		t.Errorf("deepseek-v4-pro has no published/calibrated difference")
	}
}
