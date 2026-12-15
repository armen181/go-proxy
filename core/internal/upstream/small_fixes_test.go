package upstream

import (
	"math"
	"testing"
)

// TestCommandWindowClampsNegative: a negative or non-finite usage ratio never
// leaves commandWindow as a negative or NaN percent.
func TestCommandWindowClampsNegative(t *testing.T) {
	cases := []struct {
		name      string
		used, cap float64
		wantPct   float64
	}{
		{"negative used", -5, 10, 0},
		{"non-finite used", math.NaN(), 10, 0},
		{"infinite used", math.Inf(1), 10, 100},
		{"over cap", 20, 10, 100},
	}
	for _, c := range cases {
		w := commandWindow(c.used, c.cap, false, 0)
		if w.Percent < 0 || w.Percent > 100 || math.IsNaN(w.Percent) {
			t.Fatalf("%s: percent = %v out of [0,100]", c.name, w.Percent)
		}
		if w.Percent != c.wantPct {
			t.Fatalf("%s: percent = %v, want %v", c.name, w.Percent, c.wantPct)
		}
	}
}
