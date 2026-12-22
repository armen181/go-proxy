package machines

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

func TestMonitorAlertsOfflineDiskAndDSH(t *testing.T) {
	var got []string
	var texts []string
	m := NewMonitor(nil, nil, func() time.Duration { return time.Minute }, func() int { return 90 }, nil,
		func(id, kind, title, msg string) { got, texts = append(got, kind), append(texts, title+": "+msg) })
	pc := func(st Status) View {
		return View{Machine: config.Machine{ID: "00ff00ff", Name: "HP"}, Confirmed: true, Status: st}
	}
	// Offline shorter than the delay: no alert yet, second offline check alerts once.
	m.evaluate(pc(Status{Online: false}))
	if len(got) != 0 {
		t.Fatalf("early offline alert = %v", got)
	}
	m.mu.Lock()
	m.offlineSince["00ff00ff"] = time.Now().Add(-2 * time.Minute)
	m.mu.Unlock()
	m.evaluate(pc(Status{Online: false}))
	m.evaluate(pc(Status{Online: false}))
	if len(got) != 1 || got[0] != "offline" {
		t.Fatalf("offline alerts = %v", got)
	}
	// Online clears it; disk and failed DSH each alert once.
	m.evaluate(pc(Status{Online: true, DiskUsedPercent: 95, DSHVersion: "1.2.3", DSHService: "failed"}))
	m.evaluate(pc(Status{Online: true, DiskUsedPercent: 96, DSHVersion: "1.2.3", DSHService: "failed"}))
	if len(got) != 3 || got[1] != "disk" || got[2] != "dsh" {
		t.Fatalf("alerts = %v", got)
	}
	// Recovery clears disk; a second fill alerts again.
	m.evaluate(pc(Status{Online: true, DiskUsedPercent: 20, DSHVersion: "1.2.3", DSHService: "active"}))
	m.evaluate(pc(Status{Online: true, DiskUsedPercent: 95}))
	if len(got) != 4 || got[3] != "disk" {
		t.Fatalf("re-alert = %v", got)
	}
	// A disk that hovers around the limit is one alert.
	m.evaluate(pc(Status{Online: true, DiskUsedPercent: 89}))
	m.evaluate(pc(Status{Online: true, DiskUsedPercent: 90}))
	if len(got) != 4 {
		t.Fatalf("hovering disk alerts = %v", got)
	}
	for _, s := range texts {
		if !strings.Contains(s, "HP") || strings.Contains(s, "00ff") {
			t.Fatalf("alert %q, want the PC's name and no id", s)
		}
	}
}

// Without a confirmed key GoProxy cannot know whether the PC is on: that is
// "confirm the key", never "offline". The same goes for a changed key.
func TestMonitorUnconfirmedPCIsNotOffline(t *testing.T) {
	var got []string
	m := NewMonitor(nil, nil, func() time.Duration { return time.Nanosecond }, nil, nil,
		func(id, kind, title, msg string) { got = append(got, kind) })
	for _, v := range []View{
		{Machine: config.Machine{ID: "new"}, Status: Status{Error: "host key not confirmed"}},
		{Machine: config.Machine{ID: "changed"}, Confirmed: true, PendingKey: &sshx.HostKeyError{Changed: true}, Status: Status{Error: "host key changed"}},
	} {
		for range 3 {
			m.evaluate(v)
			time.Sleep(time.Millisecond)
		}
	}
	if len(got) != 0 {
		t.Fatalf("alerts = %v, want none", got)
	}
}

// "Off" for the offline alert means none, however long the PC is away.
func TestMonitorOfflineAlertCanBeOff(t *testing.T) {
	var got []string
	m := NewMonitor(nil, nil, func() time.Duration { return 0 }, nil, nil,
		func(id, kind, title, msg string) { got = append(got, kind) })
	for range 3 {
		m.evaluate(View{Machine: config.Machine{ID: "a"}, Confirmed: true, Status: Status{Error: "no answer"}})
		time.Sleep(time.Millisecond)
	}
	if len(got) != 0 {
		t.Fatalf("alerts = %v, want none", got)
	}
}

// Free bytes move on every check of a PC in use, and times always do: neither
// is news for an open PC page.
func TestFactsChangedIgnoresWhatAlwaysMoves(t *testing.T) {
	a := Status{Online: true, DiskFreeBytes: 1 << 30, DiskUsedPercent: 50, Checked: time.Unix(1, 0), LastUsed: time.Unix(1, 0), DSHLastUsed: time.Unix(1, 0)}
	b := a
	b.DiskFreeBytes -= 4096
	b.Checked, b.LastUsed, b.DSHLastUsed = time.Unix(2, 0), time.Unix(2, 0), time.Unix(2, 0)
	if FactsChanged(a, b) {
		t.Fatal("4 KB less free disk counts as a change")
	}
	b.WebUIOn = true
	if !FactsChanged(a, b) {
		t.Fatal("the web UI going on is not a change")
	}
}

// A new interval in Settings counts from the last round at once: the page no
// longer checks on its own, so waiting out an old 15 minutes would show.
func TestMonitorAppliesANewIntervalAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var every atomic.Int64
		every.Store(int64(15 * time.Minute))
		m := NewMonitor(New(Options{Live: config.NewLiveConfig(config.New())}),
			func() time.Duration { return time.Duration(every.Load()) }, nil, nil, nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		go m.Run(ctx)
		start := time.Now()
		time.Sleep(14 * time.Minute)
		if !m.LastCheckedAt().IsZero() {
			t.Fatal("a round ran before the interval passed")
		}
		if got := m.NextCheckAt().Sub(start); got != 15*time.Minute {
			t.Fatalf("next round after %v, want 15m", got)
		}
		every.Store(int64(30 * time.Second))
		time.Sleep(6 * time.Second)
		last := m.LastCheckedAt()
		if last.IsZero() {
			t.Fatal("no round after the interval went to 30 s")
		}
		time.Sleep(time.Minute)
		if n := m.LastCheckedAt(); n.Sub(last) != time.Minute {
			t.Fatalf("last round %v after the first, want 1m (every 30 s)", n.Sub(last))
		}
		every.Store(0)
		time.Sleep(6 * time.Second)
		last = m.LastCheckedAt()
		time.Sleep(time.Hour)
		if !m.LastCheckedAt().Equal(last) || !m.NextCheckAt().IsZero() {
			t.Fatal("the monitor checks although it is off")
		}
		cancel()
	})
}
