package main

import (
	"log"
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
// mode; low-write mode writes it only when the daemon stops.
const sessionsFlushNormal = 30 * time.Second

// storage applies the low-write settings to every writer at once. It is the
// one place that decides where data is kept and how often it is written.
type storage struct {
	store    *store.Store
	sessions *sessions.Registry
	aging    *aging.State // may be nil
	proxy    *proxy.Server
	log      *logbuf.Buffer

	applied storageApplied
	done    bool
}

// storageApplied is what the last apply set; the same values change nothing.
type storageApplied struct {
	lowWrite bool
	budget   config.LowWriteBudget
}

// apply sets the storage mode from the settings. It returns false and does
// nothing when the mode and the budget did not change since the last call.
func (g *storage) apply(s config.Settings) bool {
	next := storageApplied{lowWrite: s.LowWriteOn(), budget: s.LowWriteBudget()}
	if g.done && g.applied == next {
		return false
	}
	g.done, g.applied = true, next
	low, b := next.lowWrite, next.budget

	if err := g.store.SetMode(store.StorageMode{LowWrite: low, RequestsBytes: b.Requests, BodiesBytes: b.Bodies}); err != nil {
		log.Printf("goproxyd: low-write storage: %v", err)
	}
	every := sessionsFlushNormal
	if low {
		every = 0
	}
	g.sessions.SetFlushInterval(every)
	g.aging.SetMemoryMode(low, b.ToolResults)
	upstream.SetCatalogLowWrite(low)
	if g.proxy != nil {
		var limit int64
		if low {
			limit = b.ResponseCache
		}
		g.proxy.SetResponseCacheLimit(limit)
	}
	g.log.SetMaxBytes(int(b.Log))
	g.log.SetQuiet(low)
	state := "off"
	if low {
		state = "on"
	}
	log.Printf("goproxyd: low-write mode %s (memory total %d MB)", state, s.LowWriteMemoryMB())
	return true
}
