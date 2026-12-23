package vision

import (
	"context"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// The cache holds what was read from an image, not the image.
func TestCacheDoesNotKeepImages(t *testing.T) {
	c := NewRecordCache()
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	img := func(i int) string { return "data:image/png;base64," + strings.Repeat("A", 1<<20) + strconv.Itoa(i) }
	for i := range 40 {
		c.Put("m", "", "acc", img(i), "q", "text "+strconv.Itoa(i))
	}
	if grown := int64(heap()) - int64(before); grown > 4<<20 {
		t.Errorf("40 cached readings take %d MB", grown>>20)
	}
	if got := c.Get("m", "", "acc", img(7), "q"); got != "text 7" {
		t.Errorf("reading = %q", got)
	}
	for _, other := range []string{c.Get("m2", "", "acc", img(7), "q"), c.Get("m", "high", "acc", img(7), "q"), c.Get("m", "", "b", img(7), "q"), c.Get("m", "", "acc", img(99), "q"), c.Get("m", "", "acc", img(7), "q2")} {
		if other != "" {
			t.Errorf("another key gave %q", other)
		}
	}
}

// Saving the settings while requests with images run is safe, and the chosen
// model counts from then on.
func TestSettingsChangeWhileBridging(t *testing.T) {
	reg := accounts.NewRegistry(upstream.New("http://127.0.0.1:1"), nil)
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "oc", Name: "oc", Key: "sk-test-oc", Enabled: true}}
	reg.ApplyConfig(cfg)
	b := NewBridge(Options{Accounts: reg, VisionCapable: func(m string) bool { return m == "kimi-k3" || m == "gpt-5.6-luna" }})
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA"}}]}]}`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 300 {
				b.MaybeBridge(ctx, "glm-5.3", body)
				b.ResolvedEngines()
				b.PinError()
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for i, busy := 0, true; busy; i++ {
		b.UpdateSettings(i%2 == 0, "", "low", "opencode", "kimi-k3", &LocalVision{})
		select {
		case <-done:
			busy = false
		default:
		}
	}
	b.UpdateSettings(true, "", "", "opencode", "kimi-k3", nil)
	if e := b.ResolvedEngines(); len(e) != 1 || e[0].Model != "kimi-k3" {
		t.Errorf("engines = %+v", e)
	}
}
