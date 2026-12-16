package imageshrink

import (
	"bytes"
	"context"
	"sync"
	"testing"
)

// distinctImages returns n different small screenshots (different sizes, so
// the bytes differ).
func distinctImages(t testing.TB, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = encodePNG(t, screenshot(200+i, 120))
	}
	return out
}

func TestCacheComputesSameImageOnceUnderParallelRequests(t *testing.T) {
	c := NewCache(32<<20, 4)
	in := encodePNG(t, screenshot(1280, 720))
	var wg sync.WaitGroup
	outs := make([][]byte, 16)
	for i := range outs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := c.Shrink(context.Background(), in, "medium")
			if err != nil {
				t.Errorf("shrink: %v", err)
			}
			outs[i] = out
		}(i)
	}
	wg.Wait()
	if n := c.computes.Load(); n != 1 {
		t.Fatalf("computed %d times for 16 parallel requests of one image, want 1", n)
	}
	for i := range outs {
		if !bytes.Equal(outs[i], outs[0]) || outs[0] == nil {
			t.Fatalf("request %d got different bytes", i)
		}
	}
}

func TestCacheRemembersUnchangedAnswers(t *testing.T) {
	c := NewCache(32<<20, 4)
	tiny := encodePNG(t, image8x8())
	for i := 0; i < 3; i++ {
		out, err := c.Shrink(context.Background(), tiny, "medium")
		if err != nil || out != nil {
			t.Fatalf("round %d: out=%d bytes err=%v, want unchanged", i, len(out), err)
		}
	}
	if n := c.computes.Load(); n != 1 {
		t.Fatalf("computed %d times, want 1 (unchanged result cached)", n)
	}
}

func TestCacheDropsLeastRecentlyUsedFirst(t *testing.T) {
	imgs := distinctImages(t, 6)
	// Room for about three results: measure one result first.
	probe := NewCache(32<<20, 4)
	a, _ := probe.Shrink(context.Background(), imgs[0], "small")
	if a == nil {
		t.Skip("probe image did not shrink")
	}
	c := NewCache(int64(len(a))*3+1024, 4)
	ctx := context.Background()
	_, _ = c.Shrink(ctx, imgs[0], "small")
	_, _ = c.Shrink(ctx, imgs[1], "small")
	_, _ = c.Shrink(ctx, imgs[2], "small")
	_, _ = c.Shrink(ctx, imgs[0], "small") // touch 0: now 1 is least recent
	_, _ = c.Shrink(ctx, imgs[3], "small") // evicts 1
	before := c.computes.Load()
	_, _ = c.Shrink(ctx, imgs[0], "small")
	if c.computes.Load() != before {
		t.Fatal("recently used entry 0 was evicted")
	}
	_, _ = c.Shrink(ctx, imgs[1], "small")
	if c.computes.Load() == before {
		t.Fatal("least recently used entry 1 was kept")
	}
}

func TestCacheStaysWithinItsByteLimit(t *testing.T) {
	const limit = 64 << 10
	c := NewCache(limit, 4)
	for _, img := range distinctImages(t, 40) {
		_, _ = c.Shrink(context.Background(), img, "medium")
	}
	if used := c.usedBytes(); used > limit {
		t.Fatalf("cache holds %d bytes, limit %d", used, limit)
	}
}

func TestCacheRecomputesIdenticallyAfterEviction(t *testing.T) {
	c := NewCache(1024, 4) // tiny: almost everything is evicted
	in := encodePNG(t, screenshot(1280, 720))
	first, err := c.Shrink(context.Background(), in, "medium")
	if err != nil || first == nil {
		t.Fatalf("first: out=%d err=%v", len(first), err)
	}
	for _, other := range distinctImages(t, 5) {
		_, _ = c.Shrink(context.Background(), other, "medium")
	}
	again, err := c.Shrink(context.Background(), in, "medium")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, again) {
		t.Fatal("recomputed bytes differ from the first result")
	}
}

func TestCacheKeepsNothingWithoutLimit(t *testing.T) {
	c := NewCache(0, 4)
	in := encodePNG(t, screenshot(1280, 720))
	_, _ = c.Shrink(context.Background(), in, "medium")
	_, _ = c.Shrink(context.Background(), in, "medium")
	if c.usedBytes() != 0 {
		t.Fatalf("cache with a zero limit holds %d bytes", c.usedBytes())
	}
}

func TestCacheBoundsParallelWork(t *testing.T) {
	c := NewCache(32<<20, 4)
	var wg sync.WaitGroup
	for _, img := range distinctImages(t, 24) {
		wg.Add(1)
		go func(img []byte) {
			defer wg.Done()
			if _, err := c.Shrink(context.Background(), img, "medium"); err != nil {
				t.Error(err)
			}
		}(img)
	}
	wg.Wait()
	if peak := c.peakActive.Load(); peak > 4 {
		t.Fatalf("peak parallel work = %d, want at most 4", peak)
	}
}

func TestCacheStopsWhenContextEnds(t *testing.T) {
	c := NewCache(32<<20, 4)
	in := encodePNG(t, screenshot(1280, 720))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err := c.Shrink(ctx, in, "medium")
	if err == nil || out != nil {
		t.Fatalf("cancelled context: out=%d err=%v, want error and no result", len(out), err)
	}
	if c.computes.Load() != 0 {
		t.Fatal("work was started for a cancelled request")
	}
}

func TestCacheWaitingRequestLeavesWhenContextEnds(t *testing.T) {
	c := NewCache(32<<20, 1)
	// Fill the only work slot so a request must wait for it.
	c.sem <- struct{}{}
	defer func() { <-c.sem }()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Shrink(ctx, encodePNG(t, screenshot(1280, 720)), "medium")
		done <- err
	}()
	cancel()
	if err := <-done; err == nil {
		t.Fatal("waiting request returned no error after its context ended")
	}
}

func TestCacheIgnoresUnknownLevel(t *testing.T) {
	c := NewCache(32<<20, 4)
	out, err := c.Shrink(context.Background(), encodePNG(t, screenshot(1280, 720)), "")
	if err != nil || out != nil || c.computes.Load() != 0 {
		t.Fatalf("level off: out=%d err=%v computes=%d", len(out), err, c.computes.Load())
	}
}
