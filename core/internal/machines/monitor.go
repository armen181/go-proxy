package machines

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// Monitor checks every Remote PC from the core process on a timer, even when
// no browser is open. It publishes changes and raises alerts when a PC stays
// offline for the configured delay, its disk is nearly full, or its DeepSeek
// Harness service failed.
type Monitor struct {
	svc        *Service
	interval   func() time.Duration
	alertDelay func() time.Duration
	diskLimit  func() int
	onUpdate   func(id string, before, after Status)
	onAlert    func(id, kind, title, message string)

	mu           sync.Mutex
	next         time.Time
	last         time.Time
	offlineSince map[string]time.Time
	alerts       map[string]map[string]bool
}

// NewMonitor builds a monitor over svc. interval returns 0 to pause periodic
// checks. alertDelay returns 0 to disable offline alerts. onAlert gets the PC's
// id, the kind of alert (offline, disk, dsh), and a title and text that name it.
func NewMonitor(svc *Service, interval, alertDelay func() time.Duration, diskLimit func() int,
	onUpdate func(string, Status, Status), onAlert func(id, kind, title, message string)) *Monitor {
	if interval == nil {
		interval = func() time.Duration { return 60 * time.Second }
	}
	if alertDelay == nil {
		alertDelay = func() time.Duration { return 5 * time.Minute }
	}
	if diskLimit == nil {
		diskLimit = func() int { return 90 }
	}
	return &Monitor{svc: svc, interval: interval, alertDelay: alertDelay, diskLimit: diskLimit,
		onUpdate: onUpdate, onAlert: onAlert,
		offlineSince: map[string]time.Time{}, alerts: map[string]map[string]bool{}}
}

// NextCheckAt is when the next monitor round starts (zero when paused).
func (m *Monitor) NextCheckAt() time.Time {
	if m == nil {
		return time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.next
}

// LastCheckedAt is when the last monitor round finished.
func (m *Monitor) LastCheckedAt() time.Time {
	if m == nil {
		return time.Time{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last
}

// Run checks the PCs until ctx ends, each round one interval after the last.
// It looks at the interval every few seconds, so a new one applies at once.
func (m *Monitor) Run(ctx context.Context) {
	if m == nil || m.svc == nil {
		return
	}
	last := time.Now()
	for {
		wait, next := 5*time.Second, time.Time{}
		if every := m.interval(); every > 0 {
			next = last.Add(every)
			wait = min(wait, time.Until(next))
		}
		m.mu.Lock()
		m.next = next
		m.mu.Unlock()
		if wait <= 0 {
			m.runOnce(ctx)
			last = time.Now()
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (m *Monitor) runOnce(ctx context.Context) {
	m.svc.refreshNewest(ctx)
	for _, before := range m.svc.List() {
		if ctx.Err() != nil {
			return
		}
		if !before.Confirmed {
			continue // GoProxy may not log in yet
		}
		cctx, cancel := context.WithTimeout(ctx, statusTimeout+15*time.Second)
		m.svc.CheckAuto(cctx, before.ID)
		cancel()
		if ctx.Err() != nil {
			return
		}
		// The stored view, not the bare check: it also knows the sign-in.
		after, ok := m.svc.Get(before.ID)
		if !ok {
			continue // removed meanwhile
		}
		m.evaluate(after)
		m.svc.keepDSHPart(ctx, after)
		if FactsChanged(before.Status, after.Status) && m.onUpdate != nil {
			m.onUpdate(after.ID, before.Status, after.Status)
		}
	}
	m.mu.Lock()
	m.last = time.Now()
	m.mu.Unlock()
}

// evaluate raises the alerts of one checked PC, each once until it is over.
func (m *Monitor) evaluate(v View) {
	id, st, now := v.ID, v.Status, time.Now()
	delay := m.alertDelay()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.alerts[id] == nil {
		m.alerts[id] = map[string]bool{}
	}
	alert := m.alerts[id]
	emit := func(kind, title, msg string) {
		if alert[kind] {
			return
		}
		alert[kind] = true
		if m.onAlert != nil {
			m.onAlert(id, kind, title, v.Name+" "+msg)
		}
	}
	clear := func(kind string) { delete(alert, kind) }

	if !st.Online {
		// An unconfirmed or changed key keeps GoProxy out; that says nothing
		// about the PC being on.
		if delay <= 0 || !v.Confirmed || (v.PendingKey != nil && v.PendingKey.Changed) {
			delete(m.offlineSince, id)
			return
		}
		since, ok := m.offlineSince[id]
		if !ok {
			m.offlineSince[id] = now
			return
		}
		if now.Sub(since) >= delay {
			layout := "15:04"
			if since.Format(time.DateOnly) != now.Format(time.DateOnly) {
				layout = "Mon 2 Jan 15:04"
			}
			emit("offline", "Remote PC offline", fmt.Sprintf("has not answered since %s: %s", since.Format(layout), st.Error))
		}
		return
	}
	delete(m.offlineSince, id)
	clear("offline")

	if limit := m.diskLimit(); st.DiskUsedPercent >= limit {
		emit("disk", "Remote PC disk almost full", fmt.Sprintf("has a home disk that is %d%% full", st.DiskUsedPercent))
	} else if st.DiskUsedPercent < limit-2 {
		// Not at the limit itself: a disk that moves between 89 and 90 %
		// would alert again and again.
		clear("disk")
	}
	if st.DSHVersion != "" && st.DSHService == "failed" {
		emit("dsh", "DeepSeek Harness stopped", "has a DeepSeek Harness service that failed to start or crashed")
	} else {
		clear("dsh")
	}
}

// FactsChanged reports whether a status check found something new. The times
// and the free bytes move on almost every check, and an update makes every
// open PC page read the PC again.
func FactsChanged(a, b Status) bool {
	for _, st := range []*Status{&a, &b} {
		st.Checked, st.LastUsed, st.DSHLastUsed = time.Time{}, time.Time{}, time.Time{}
		st.DiskFreeBytes = 0
	}
	return a != b
}
