package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLowWriteAbsentIsOffWith200MB(t *testing.T) {
	var s Settings
	if s.LowWriteOn() {
		t.Fatal("absent lowWrite must be off")
	}
	if got := s.LowWriteMemoryMB(); got != DefaultLowWriteMemoryMB {
		t.Fatalf("resolved memory = %d, want 200", got)
	}
	raw, err := json.Marshal(Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "lowWrite") {
		t.Fatalf("absent lowWrite must not be written (omitempty): %s", raw)
	}
}

func TestLowWriteValidatesMemoryRange(t *testing.T) {
	for _, mb := range []int{1, 31, 201, -5} {
		c := &Config{Settings: DefaultSettings()}
		c.Settings.LowWrite = &LowWriteSettings{Enabled: true, MemoryMB: mb}
		c.Normalize()
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "lowWrite.memoryMB") {
			t.Fatalf("memoryMB %d: err = %v, want a lowWrite.memoryMB message", mb, err)
		}
	}
	for _, mb := range []int{0, 32, 200} {
		c := &Config{Settings: DefaultSettings()}
		c.Settings.LowWrite = &LowWriteSettings{Enabled: true, MemoryMB: mb}
		c.Normalize()
		if err := c.Validate(); err != nil && strings.Contains(err.Error(), "lowWrite") {
			t.Fatalf("memoryMB %d rejected: %v", mb, err)
		}
	}
}

func TestLowWriteBudgetSplitsTheTotal(t *testing.T) {
	s := Settings{LowWrite: &LowWriteSettings{Enabled: true, MemoryMB: 200}}
	b := s.LowWriteBudget()
	const mb = int64(1 << 20)
	if b.Requests != 8*mb || b.Log != 2*mb {
		t.Fatalf("requests/log caps = %d/%d, want 8 MB and 2 MB", b.Requests, b.Log)
	}
	if b.ToolResults != 40*mb || b.ResponseCache != 30*mb {
		t.Fatalf("tool results/cache = %d/%d, want 40 MB and 30 MB", b.ToolResults, b.ResponseCache)
	}
	if sum := b.Requests + b.ToolResults + b.ResponseCache + b.Log + b.Bodies; sum != 200*mb {
		t.Fatalf("budget parts sum to %d, want %d", sum, 200*mb)
	}
	small := Settings{LowWrite: &LowWriteSettings{MemoryMB: 32}}.LowWriteBudget()
	if small.Requests+small.ToolResults+small.ResponseCache+small.Log+small.Bodies != 32*mb {
		t.Fatalf("32 MB budget does not add up: %+v", small)
	}
	if small.Requests > 8*mb || small.Bodies <= 0 {
		t.Fatalf("32 MB budget: %+v", small)
	}
}
