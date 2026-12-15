package accounts

import (
	"context"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
)

// TestRegistryTestConcurrentWithUpdate_NoRace: Test reads account fields while
// Update rewrites them; run under -race.
func TestRegistryTestConcurrentWithUpdate_NoRace(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "a", Name: "a", Key: "sk-test-a", Enabled: true}}
	reg.ApplyConfig(cfg)

	var wg sync.WaitGroup
	for g := 0; g < 2; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_, _ = reg.Test(context.Background(), "a")
			}
		}()
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				k := "sk-test-" + string(rune('a'+g)) + string(rune('0'+i%10))
				_, _ = reg.Update("a", UpdatePatch{Key: &k})
			}
		}(g)
	}
	wg.Wait()
}

// TestAddConcurrentSetThreshold_NoRace: Add reads the switch threshold while
// SetThreshold writes it; run under -race.
func TestAddConcurrentSetThreshold_NoRace(t *testing.T) {
	reg := NewRegistry(upstream.New(upstreamtest.NewFakeOpenCode(t).URL), nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			reg.SetThreshold(0.5 + float64(i%10)/100)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, _ = reg.Add(context.Background(), "acct", "sk-test-add", true, config.ProviderOpenCode)
		}
	}()
	wg.Wait()
}
