package quota

import (
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestPollerSetFetchersConcurrentWithPoll: SetFetchers swaps the fetchers
// while a poll reads them; run under -race.
func TestPollerSetFetchersConcurrentWithPoll(t *testing.T) {
	src := &fakeSource{
		accts: []AccountRef{{
			ID: "a", Name: "a", Key: "sk-test-a", Enabled: true, Provider: config.ProviderOpenCode,
		}},
		usages: map[string]Usage{},
		states: map[string]State{"a": StateUnknown},
	}
	f1, f2 := &fakeFetcher{}, &fakeFetcher{}
	p := NewPoller(src, f1, PollerOptions{CommandFetch: f1, OpenDesignFetch: f1})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if i%2 == 0 {
				p.SetFetchers(f1, f2)
			} else {
				p.SetFetchers(f2, f1)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			p.pollAccount("a", true)
		}
	}()
	wg.Wait()
}
