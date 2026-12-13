package proxy

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
)

func TestEstimateCostKnownModel(t *testing.T) {
	prices := config.PriceTable{
		"mimo-v2.5": {Model: "mimo-v2.5", In: 0.14, Out: 0.28, CacheRead: 0.0028, CacheWrite: 0},
	}
	// 1M input (of which 1M is cache-read) + 1M output on mimo-v2.5: the cached
	// subset is priced at the cache-read rate, the fresh remainder at input.
	cost := estimateCost("mimo-v2.5", store.Tokens{Input: 1_000_000, Output: 1_000_000, Cached: 1_000_000}, prices)
	if want := 0.28 + 0.0028; !closeEq(cost, want) {
		t.Fatalf("estimateCost = %v, want %v", cost, want)
	}

	// Fractional tokens scale linearly.
	cost = estimateCost("mimo-v2.5", store.Tokens{Input: 1000, Output: 500}, prices)
	if want := 1000.0/1_000_000*0.14 + 500.0/1_000_000*0.28; !closeEq(cost, want) {
		t.Fatalf("estimateCost fractional = %v, want %v", cost, want)
	}
}

func TestEstimateCostCacheTokens(t *testing.T) {
	prices := config.PriceTable{
		"qwen3.8-max": {Model: "qwen3.8-max", In: 2.00, Out: 6.00, CacheRead: 0.25, CacheWrite: 2.50},
	}
	// Cached tokens price at the CacheRead rate (subset of input).
	cost := estimateCost("qwen3.8-max", store.Tokens{Cached: 100_000}, prices)
	if want := 100_000.0 / 1_000_000 * 0.25; !closeEq(cost, want) {
		t.Fatalf("estimateCost cache = %v, want %v", cost, want)
	}
	// A cache-write bucket prices at the write rate, not the input rate.
	cost = estimateCost("qwen3.8-max", store.Tokens{Input: 100_000, CacheWrite: 100_000}, prices)
	if want := 100_000.0 / 1_000_000 * 2.50; !closeEq(cost, want) {
		t.Fatalf("estimateCost cache-write = %v, want %v", cost, want)
	}
	// Mixed: 1M input of which 800k cached → fresh 200k at input + 800k at read.
	cost = estimateCost("qwen3.8-max", store.Tokens{Input: 1_000_000, Cached: 800_000}, prices)
	if want := 200_000.0/1_000_000*2.00 + 800_000.0/1_000_000*0.25; !closeEq(cost, want) {
		t.Fatalf("estimateCost mixed = %v, want %v", cost, want)
	}
}

func TestEstimateCostUnknownModelFallback(t *testing.T) {
	cost := estimateCost("brand-new-model", store.Tokens{Input: 1_000_000, Output: 1_000_000}, config.DefaultPriceTable())
	// Conservative flat estimate: (in+out)/1M * 0.5.
	if want := 1.0; !closeEq(cost, want) {
		t.Fatalf("estimateCost unknown = %v, want %v", cost, want)
	}
}

func TestEstimateCostEmptyTokens(t *testing.T) {
	if cost := estimateCost("mimo-v2.5", store.Tokens{}, config.DefaultPriceTable()); cost != 0 {
		t.Fatalf("estimateCost empty tokens = %v, want 0", cost)
	}
	if cost := estimateCost("brand-new-model", store.Tokens{}, config.DefaultPriceTable()); cost != 0 {
		t.Fatalf("estimateCost unknown+empty = %v, want 0", cost)
	}
}

func TestEstimateCostNilPricesFallsBack(t *testing.T) {
	// nil/empty prices → built-in default table (mimo-v2.5 is known there).
	cost := estimateCost("mimo-v2.5", store.Tokens{Input: 1_000_000}, nil)
	if want := 0.14; !closeEq(cost, want) {
		t.Fatalf("estimateCost nil prices = %v, want %v", cost, want)
	}
	cost = estimateCost("mimo-v2.5", store.Tokens{Input: 1_000_000}, config.PriceTable{})
	if want := 0.14; !closeEq(cost, want) {
		t.Fatalf("estimateCost empty prices = %v, want %v", cost, want)
	}
}

func closeEq(a, b float64) bool {
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	return diff < 1e-9
}
