package config

import "testing"

func TestCompactAtTokensFor(t *testing.T) {
	s := Settings{CompactAtTokens: 500000, CompactAtTokensModels: map[string]int{"big-model": 600000, "opencode-go/scoped": 700000}}
	if got := CompactAtTokensFor(s, nil, "other"); got != 500000 {
		t.Fatalf("global = %d, want 500000", got)
	}
	if got := CompactAtTokensFor(s, nil, "big-model"); got != 600000 {
		t.Fatalf("bare model = %d, want 600000", got)
	}
	if got := CompactAtTokensFor(s, nil, "opencode-go/scoped"); got != 700000 {
		t.Fatalf("scoped model = %d, want 700000", got)
	}
	if got := CompactAtTokensFor(s, &Machine{CompactAtTokens: 800000}, "big-model"); got != 800000 {
		t.Fatalf("PC override = %d, want 800000", got)
	}
	if got := CompactAtTokensFor(Settings{}, nil, "x"); got != 0 {
		t.Fatalf("off = %d, want 0", got)
	}
}
