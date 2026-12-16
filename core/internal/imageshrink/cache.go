package imageshrink

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"sync"
	"sync/atomic"
)

// maxParallel is the most images shrunk at the same time: 4, or the number of
// CPUs when that is lower.
func maxParallel() int {
	return min(4, runtime.NumCPU())
}

// unchangedCost is what a remembered "unchanged" answer counts against the
// cache limit (a key and a list entry; no image bytes).
const unchangedCost = 128

// Cache keeps shrink results in memory, keyed by the SHA-256 of the input
// bytes and the level. It holds at most maxBytes of results and drops the
// least recently used first. "Unchanged" answers are kept too. Identical
// images requested at the same time are computed once, and at most
// maxParallel images are computed at a time.
//
// A Cache with maxBytes 0 keeps nothing. Shrink with an unknown level does
// no work and keeps nothing.
type Cache struct {
	maxBytes int64
	sem      chan struct{}

	mu      sync.Mutex
	used    int64
	order   *list.List // front = most recently used; values are *entry
	items   map[string]*list.Element
	flights map[string]*flight

	computes   atomic.Int64 // images actually computed (tests)
	activeNow  atomic.Int64
	peakActive atomic.Int64 // most images computed at once (tests)
}

type entry struct {
	key  string
	out  []byte // nil: unchanged
	cost int64
}

// flight is one computation in progress; waiters block on done.
type flight struct {
	done chan struct{}
	out  []byte
	err  error
}

// NewCache returns a cache that holds at most maxBytes of results and runs
// at most workers images at a time (capped at maxParallel()).
func NewCache(maxBytes int64, workers int) *Cache {
	if workers < 1 || workers > maxParallel() {
		workers = maxParallel()
	}
	return &Cache{
		maxBytes: maxBytes,
		sem:      make(chan struct{}, workers),
		order:    list.New(),
		items:    map[string]*list.Element{},
		flights:  map[string]*flight{},
	}
}

// Shrink returns the shrunk JPEG for data at level, or nil when the image is
// to be kept as it is. The error is only the context's error: the request
// ended before the image could be computed.
func (c *Cache) Shrink(ctx context.Context, data []byte, level string) ([]byte, error) {
	if !ValidLevel(level) {
		return nil, nil
	}
	sum := sha256.Sum256(data)
	key := level + ":" + hex.EncodeToString(sum[:])
	for {
		c.mu.Lock()
		if el, ok := c.items[key]; ok {
			c.order.MoveToFront(el)
			out := el.Value.(*entry).out
			c.mu.Unlock()
			return out, nil
		}
		if f, ok := c.flights[key]; ok {
			c.mu.Unlock()
			select {
			case <-f.done:
				if f.err == nil {
					return f.out, nil
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				continue // the leader's request ended: try again ourselves
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		f := &flight{done: make(chan struct{})}
		c.flights[key] = f
		c.mu.Unlock()

		out, err := c.compute(ctx, data, level)

		c.mu.Lock()
		delete(c.flights, key)
		if err == nil {
			c.storeLocked(key, out)
		}
		c.mu.Unlock()
		f.out, f.err = out, err
		close(f.done)
		return out, err
	}
}

// compute runs one shrink while holding a work slot. The context is checked
// before the decode and after it: a decode cannot be interrupted.
func (c *Cache) compute(ctx context.Context, data []byte, level string) ([]byte, error) {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.sem }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n := c.activeNow.Add(1)
	defer c.activeNow.Add(-1)
	for {
		p := c.peakActive.Load()
		if n <= p || c.peakActive.CompareAndSwap(p, n) {
			break
		}
	}
	c.computes.Add(1)
	out, ok := Shrink(data, level)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return out, nil
}

// storeLocked adds a result and evicts the least recently used entries until
// the limit holds. A result larger than the whole limit is not kept.
func (c *Cache) storeLocked(key string, out []byte) {
	cost := int64(len(out)) + int64(len(key))
	if out == nil {
		cost = unchangedCost
	}
	if cost > c.maxBytes {
		return
	}
	for c.used+cost > c.maxBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		e := back.Value.(*entry)
		c.order.Remove(back)
		delete(c.items, e.key)
		c.used -= e.cost
	}
	c.items[key] = c.order.PushFront(&entry{key: key, out: out, cost: cost})
	c.used += cost
}

// usedBytes reports the cost of the kept results.
func (c *Cache) usedBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}
