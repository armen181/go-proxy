package machines

import (
	"context"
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
	onAlert    func(id, kind, message string)

	mu           sync.Mutex
	next         time.Time
	last         time.Time
	offlineSince map[string]time.Time
	alerts       map[string]map[string]bool
}

// NewMonitor builds a monitor over svc. interval returns 0 to pause periodic
// checks. alertDelay returns 0 to disable offline alerts.
func NewMonitor(svc *Service, interval, alertDelay func() time.Duration, diskLimit func() int,
	onUpdate func(string, Status, Status), onAlert func(string, string, string)) *Monitor {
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

// Run checks the PCs until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	if m == nil || m.svc == nil {
		return
	}
	for {
		wait := m.interval()
		if wait <= 0 {
			m.mu.Lock()
			m.next = time.Time{}
			m.mu.Unlock()
			wait = 30 * time.Second // re-read the setting soon
		} else {
			m.mu.Lock()
			m.next = time.Now().Add(wait)
			m.mu.Unlock()
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if m.interval() <= 0 {
			continue
		}
		m.runOnce(ctx)
	}
}

func (m *Monitor) runOnce(ctx context.Context) {
	views := m.svc.List()
	for _, v := range views {
		if ctx.Err() != nil {
			return
		}
		before := v.Status
		cctx, cancel := context.WithTimeout(ctx, statusTimeout+15*time.Second)
		after := m.svc.CheckAuto(cctx, v.ID)
		cancel()
		if ctx.Err() != nil {
			return
		}
		m.evaluate(v.ID, after)
		if factsChanged(before, after) && m.onUpdate != nil {
			m.onUpdate(v.ID, before, after)
		}
	}
	m.mu.Lock()
	m.last = time.Now()
	m.mu.Unlock()
}

func (m *Monitor) evaluate(id string, st Status) {
	now := time.Now()
	delay := m.alertDelay()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.alerts[id] == nil {
		m.alerts[id] = map[string]bool{}
	}
	alert := m.alerts[id]
	emit := func(kind, msg string) {
		if alert[kind] {
			return
		}
		alert[kind] = true
		if m.onAlert != nil {
			m.onAlert(id, kind, msg)
		}
	}
	clear := func(kind string) { delete(alert, kind) }

	if !st.Online {
		if delay <= 0 {
			delete(m.offlineSince, id)
			return
		}
		since, ok := m.offlineSince[id]
		if !ok {
			m.offlineSince[id] = now
			return
		}
		if now.Sub(since) >= delay {
			emit("offline", "PC "+id+" has been offline since "+since.UTC().Format(time.RFC3339))
		}
		return
	}
	delete(m.offlineSince, id)
	clear("offline")

	if st.DiskUsedPercent >= m.diskLimit() {
		emit("disk", "PC "+id+" home disk is "+formatInt(st.DiskUsedPercent)+"% full")
	} else {
		clear("disk")
	}
	if st.DSHVersion != "" && st.DSHService == "failed" {
		emit("dsh", "PC "+id+" DeepSeek Harness service failed")
	} else {
		clear("dsh")
	}
}

func formatInt(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func factsChanged(a, b Status) bool {
	a.Checked, b.Checked = time.Time{}, time.Time{}
	a.LastUsed, b.LastUsed = time.Time{}, time.Time{}
	a.DSHLastUsed, b.DSHLastUsed = time.Time{}, time.Time{}
	return a != b
}
