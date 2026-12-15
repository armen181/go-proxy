package router

import (
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// TestRebuildConcurrentNeverDropsCooldown: rebuilds that read the registry
// before a cooldown lands must never overwrite the snapshot that carries it.
func TestRebuildConcurrentNeverDropsCooldown(t *testing.T) {
	for i := 0; i < 500; i++ {
		reg := accounts.NewRegistry(upstream.New("http://127.0.0.1:1"), nil)
		cfg := config.New()
		cfg.Accounts = []config.Account{
			{ID: "a", Name: "a", Key: "sk-a", Enabled: true},
			{ID: "b", Name: "b", Key: "sk-b", Enabled: true},
		}
		reg.ApplyConfig(cfg)
		r := New()
		r.Rebuild(reg, nil, config.DefaultSwitchThreshold)
		reg.SetOnChange(func() { r.Rebuild(reg, nil, config.DefaultSwitchThreshold) })

		var wg sync.WaitGroup
		stop := make(chan struct{})
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						r.Rebuild(reg, nil, config.DefaultSwitchThreshold)
					}
				}
			}()
		}
		reg.MarkCooldown("a", time.Now().Add(time.Hour), quota.WindowRolling)
		close(stop)
		wg.Wait()

		// Candidates is the ordered chain; cooldown eligibility is applied by
		// Pick, so the observable check is that Pick never returns a.
		if got := r.Pick("deepseek-v4-flash"); got.AccountID != "b" {
			t.Fatalf("iteration %d: Pick = %q, want b (a is cooled down)", i, got.AccountID)
		}
	}
}
