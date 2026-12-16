package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/logbuf"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

func newTestStorage(t *testing.T) (*storage, *bytes.Buffer, *logbuf.Buffer) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	out := &bytes.Buffer{}
	lb := logbuf.New(logbuf.DefaultMaxBytes, out)
	return &storage{
		store:    st,
		sessions: sessions.New(filepath.Join(dir, "sessions.json")),
		log:      lb,
	}, out, lb
}

func lowWriteSettings(on bool, mb int) config.Settings {
	return config.Settings{LowWrite: &config.LowWriteSettings{Enabled: on, MemoryMB: mb}}
}

func TestApplyStorageChangesOnlyWhenValuesChange(t *testing.T) {
	g, _, _ := newTestStorage(t)
	if changed := g.apply(fixed(config.Settings{})); !changed {
		t.Fatal("first apply must report a change")
	}
	if changed := g.apply(fixed(config.Settings{})); changed {
		t.Fatal("same settings must change nothing")
	}
	if changed := g.apply(fixed(lowWriteSettings(true, 200))); !changed {
		t.Fatal("switching low-write on must apply")
	}
	if changed := g.apply(fixed(lowWriteSettings(true, 200))); changed {
		t.Fatal("repeating low-write on must change nothing")
	}
	if changed := g.apply(fixed(lowWriteSettings(true, 64))); !changed {
		t.Fatal("a new memory size must apply")
	}
}

func TestApplyStorageQuietsTheLogInLowWriteOnly(t *testing.T) {
	g, out, lb := newTestStorage(t)
	g.apply(fixed(config.Settings{}))
	_, _ = lb.Write([]byte("plain info line\n"))
	if !strings.Contains(out.String(), "plain info line") {
		t.Fatal("normal mode must write every line to stderr")
	}
	g.apply(fixed(lowWriteSettings(true, 200)))
	out.Reset()
	_, _ = lb.Write([]byte("another info line\nthe write failed here\n"))
	if strings.Contains(out.String(), "another info line") {
		t.Fatalf("low-write must keep info lines in memory only, got %q", out.String())
	}
	if !strings.Contains(out.String(), "the write failed here") {
		t.Fatalf("low-write must still print warnings and errors, got %q", out.String())
	}
	if got := lb.Lines(0); len(got) != 3 {
		t.Fatalf("memory keeps every line, got %d", len(got))
	}
}

func fixed(s config.Settings) func() config.Settings { return func() config.Settings { return s } }

// Two saves at the same moment must end with the mode of the stored settings,
// and the owner's own limit for recorded requests still counts.
func TestApplyStorageConcurrentSavesAndOwnLimit(t *testing.T) {
	g, _, _ := newTestStorage(t)
	var mu sync.Mutex
	cur := config.Settings{}
	read := func() config.Settings { mu.Lock(); defer mu.Unlock(); return cur }
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			cur = lowWriteSettings(i%2 == 0, 64+i)
			mu.Unlock()
			g.apply(read)
		}()
	}
	wg.Wait()
	if want := read(); g.applied.lowWrite != want.LowWriteOn() || g.applied.budget != want.LowWriteBudget() {
		t.Errorf("applied %+v, stored settings want %v %+v", g.applied, want.LowWriteOn(), want.LowWriteBudget())
	}
	s := lowWriteSettings(true, 200)
	s.ReplayMaxBodiesMB = 10
	g.apply(fixed(s))
	if g.applied.bodies != 10<<20 {
		t.Errorf("bodies cap = %d, want the owner's 10 MB", g.applied.bodies)
	}
}
