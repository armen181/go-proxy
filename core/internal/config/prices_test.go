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

// A config saved before the price fix carries the old shipped rows. Normalize
// drops them (they are not operator edits) so the built-in rows apply again,
// and keeps an operator's own row.
func TestNormalizeRefreshesShippedPrices(t *testing.T) {
	c := &Config{Prices: PriceTable{
		"deepseek-v4-pro": {Model: "deepseek-v4-pro", In: 0.435, Out: 0.87, CacheRead: 0.003625, U: 15},
		"my-custom":       {Model: "my-custom", In: 9, Out: 9, U: 1},
	}}
	c.Normalize()
	if _, ok := c.Prices["deepseek-v4-pro"]; ok {
		t.Fatal("old shipped deepseek-v4-pro row survived Normalize")
	}
	if row, ok := c.Prices["my-custom"]; !ok || row.In != 9 {
		t.Fatalf("operator row lost: %+v", row)
	}
	if c.PricesVersion != CurrentPricesVersion {
		t.Fatalf("PricesVersion = %d, want %d", c.PricesVersion, CurrentPricesVersion)
	}
	if got := DefaultPriceTable()["deepseek-v4-pro"]; got.In != 0.66 {
		t.Fatalf("built-in row changed: %+v", got)
	}
}

// An operator-edited copy of a changed row is kept: only rows equal to the old
// shipped values are dropped.
func TestNormalizeKeepsOperatorEditedPriceRow(t *testing.T) {
	c := &Config{Prices: PriceTable{
		"deepseek-v4-pro": {Model: "deepseek-v4-pro", In: 0.5, Out: 2, CacheRead: 0.02, U: 15},
	}}
	c.Normalize()
	if row, ok := c.Prices["deepseek-v4-pro"]; !ok || row.In != 0.5 {
		t.Fatalf("operator edit dropped: %+v (ok=%v)", row, ok)
	}
}

// Once the version is current, Normalize does not touch the table again.
func TestNormalizeCurrentPricesVersionIsNoOp(t *testing.T) {
	c := &Config{PricesVersion: CurrentPricesVersion, Prices: PriceTable{
		"deepseek-v4-pro": {Model: "deepseek-v4-pro", In: 0.435, Out: 0.87, CacheRead: 0.003625, U: 15},
	}}
	c.Normalize()
	if _, ok := c.Prices["deepseek-v4-pro"]; !ok {
		t.Fatal("current-version table was rewritten")
	}
}
