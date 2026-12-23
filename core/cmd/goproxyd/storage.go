package main

import (
	"log"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/aging"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/logbuf"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// sessionsFlushNormal is how often the sessions registry is written in normal
// mode. Low-write mode writes it as rarely as the statistics; without any write
// a power cut would lose the names and pause switches of all sessions.
const (
	sessionsFlushNormal   = 30 * time.Second
	sessionsFlushLowWrite = 30 * time.Minute
)

// storage applies the low-write settings to every writer at once. It is the
// one place that decides where data is kept and how often it is written.
type storage struct {
	store    *store.Store
	sessions *sessions.Registry
	aging    *aging.State // may be nil
	proxy    *proxy.Server
	log      *logbuf.Buffer

	mu      sync.Mutex // settings can be saved from two tabs at once
	applied storageApplied
	done    bool
}

// storageApplied is what the last apply set; the same values change nothing.
type storageApplied struct {
	lowWrite bool
	budget   config.LowWriteBudget
	bodies   int64
}

// apply sets the storage mode from the settings. It returns false and does
// nothing when the mode and the budget did not change since the last call.
// settings is read under the lock, so that of two saves at the same moment the
// later one wins.
func (g *storage) apply(settings func() config.Settings) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := settings()
	next := storageApplied{lowWrite: s.LowWriteOn(), budget: s.LowWriteBudget()}
	// The owner's own limit for recorded requests still counts when smaller.
	next.bodies = next.budget.Bodies
	if own := int64(s.ReplayMaxBodiesMB) << 20; own > 0 && own < next.bodies {
		next.bodies = own
	}
	if g.done && g.applied == next {
		return false
	}
	g.done, g.applied = true, next
	low, b := next.lowWrite, next.budget

	if err := g.store.SetMode(store.StorageMode{LowWrite: low, RequestsBytes: b.Requests, BodiesBytes: next.bodies}); err != nil {
		log.Printf("goproxyd: low-write storage: %v", err)
		g.done = false // try again on the next settings change
	}
	every := sessionsFlushNormal
	if low {
		every = sessionsFlushLowWrite
	}
	g.sessions.SetFlushInterval(every)
	g.aging.SetMemoryMode(low, b.ToolResults)
	upstream.SetCatalogLowWrite(low)
	g.log.SetMaxBytes(int(b.Log))
	g.log.SetQuiet(low)
	state := "off"
	if low {
		state = "on"
	}
	log.Printf("goproxyd: low-write mode %s (memory total %d MB)", state, s.LowWriteMemoryMB())
	return true
}
