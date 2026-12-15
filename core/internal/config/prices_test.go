package config

import "testing"

// Live catalog (2026-12-14, opencode.ai/zen/go and Command Code GOAT): V4 Pro
// is 0.66 / 1.98 with 0.022 cache read, not MiMo's prices.
func TestDefaultPriceDeepSeekV4Pro(t *testing.T) {
	row, ok := DefaultPriceTable()["deepseek-v4-pro"]
	if !ok {
		t.Fatal("deepseek-v4-pro row missing")
	}
	if row.In != 0.66 || row.Out != 1.98 || row.CacheRead != 0.022 {
		t.Fatalf("deepseek-v4-pro = in %v out %v cache %v; want 0.66 / 1.98 / 0.022", row.In, row.Out, row.CacheRead)
	}
}

// deepseek-v4-flash is still listed by Command Code GOAT at 0.15 / 0.60 with
// 0.003 cache read (command_goat.go), so the row stays with those prices.
func TestDefaultPriceDeepSeekV4Flash(t *testing.T) {
	row, ok := DefaultPriceTable()["deepseek-v4-flash"]
	if !ok {
		t.Fatal("deepseek-v4-flash row missing")
	}
	if row.In != 0.15 || row.Out != 0.60 || row.CacheRead != 0.003 {
		t.Fatalf("deepseek-v4-flash = in %v out %v cache %v; want 0.15 / 0.60 / 0.003", row.In, row.Out, row.CacheRead)
	}
}
